//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/mediaerasurejournal"
)

type awsRestoreProof struct {
	namespace media.S3SignatureOriginalConfig
	readerARN string
	seal      []byte
	verifier  *media.S3SignatureOriginalRestoreVerifier
}

var rolePathFormat = regexp.MustCompile(`^[A-Za-z0-9_+=,.@/-]{1,512}$`)

func configureRestoreProvider(value func(string) string, config restoreConfig, pin restorePin) (*awsRestoreProof, error) {
	provider, err := configureRestoreProviderBinding(value, pin)
	if err != nil || provider == nil {
		return provider, err
	}
	provider.seal, err = readSeal(value("PROVIDER_BARRIER_SEAL_FILE"), config)
	if err != nil {
		return nil, err
	}
	return provider, nil
}

func configureRestoreProviderBinding(value func(string) string, pin restorePin) (*awsRestoreProof, error) {
	switch value("PROVIDER_ENABLED") {
	case "", "false":
		return nil, nil
	case "true":
	default:
		return nil, errRestoreBlocked
	}
	tenant, tenantErr := uuid.Parse(pin.Scope.TenantID)
	namespace, namespaceErr := uuid.Parse(pin.Scope.NamespaceID)
	if tenantErr != nil || namespaceErr != nil {
		return nil, errRestoreBlocked
	}
	binding := media.SignatureOriginalBinding{
		GenerationID: namespace, TenantID: tenant, Country: pin.Scope.Country,
		Partition: value("PROVIDER_AWS_PARTITION"), AccountID: value("PROVIDER_AWS_ACCOUNT_ID"),
		Region: value("PROVIDER_AWS_REGION"), Bucket: value("PROVIDER_BUCKET"),
		KeyPrefix: "tenants/" + tenant.String() + "/owners/",
	}
	fingerprint, err := binding.Fingerprint()
	if err != nil || fingerprint != pin.Scope.NamespaceSHA256 {
		return nil, errRestoreBlocked
	}
	upload, worker, reader := value("PROVIDER_UPLOAD_ROLE_ARN"), value("PROVIDER_WORKER_ROLE_ARN"), value("PROVIDER_READ_ROLE_ARN")
	recovery := value("PROVIDER_RECOVERY_ROLE_ARN")
	var recoveryWritersFenced bool
	switch value("PROVIDER_RECOVERY_WRITERS_FENCED") {
	case "", "false":
	case "true":
		if recovery == "" {
			return nil, errRestoreBlocked
		}
		recoveryWritersFenced = true
	default:
		return nil, errRestoreBlocked
	}
	rolePrefix := "arn:" + binding.Partition + ":iam::" + binding.AccountID + ":role/"
	if upload == worker || upload == reader || worker == reader {
		return nil, errRestoreBlocked
	}
	roles := []string{upload, worker, reader}
	if recovery != "" {
		if recovery == upload || recovery == worker || recovery == reader {
			return nil, errRestoreBlocked
		}
		roles = append(roles, recovery)
	}
	for _, role := range roles {
		path, matches := strings.CutPrefix(role, rolePrefix)
		if !matches || !rolePathFormat.MatchString(path) {
			return nil, errRestoreBlocked
		}
	}
	return &awsRestoreProof{
		namespace: media.S3SignatureOriginalConfig{Binding: binding, UploadRoleARN: upload, WorkerRoleARN: worker,
			RecoveryRoleARN: recovery, RecoveryWritersFenced: recoveryWritersFenced},
		readerARN: reader,
	}, nil
}

func readSeal(path string, config restoreConfig) ([]byte, error) {
	if !absolutePath(path) {
		return nil, errRestoreBlocked
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, errRestoreBlocked
	}
	for _, root := range []string{config.journalDir, config.storeDir} {
		directory, err := filepath.EvalSymlinks(root)
		if err != nil || withinPath(directory, resolved) {
			return nil, errRestoreBlocked
		}
	}
	seal, err := readPrivateFile(path, 64)
	if err != nil || len(seal) < 32 || bytes.Equal(seal, make([]byte, len(seal))) {
		clear(seal)
		return nil, errRestoreBlocked
	}
	sealInfo, err := os.Lstat(path)
	if err != nil {
		clear(seal)
		return nil, errRestoreBlocked
	}
	verifier, err := readPrivateFile(config.verifierFile, ed25519.PublicKeySize)
	if err != nil || len(verifier) != ed25519.PublicKeySize || checkpointSeedMatches(seal, verifier) {
		clear(seal)
		return nil, errRestoreBlocked
	}
	for _, other := range []string{config.journalKeyFile, config.verifierFile, config.pinFile} {
		otherInfo, err := os.Lstat(other)
		if err != nil || os.SameFile(sealInfo, otherInfo) {
			clear(seal)
			return nil, errRestoreBlocked
		}
		if otherInfo.Size() == int64(len(seal)) {
			data, err := readPrivateFile(other, 64)
			reused := bytes.Equal(data, seal)
			clear(data)
			if err != nil || reused {
				clear(seal)
				return nil, errRestoreBlocked
			}
		}
	}
	return seal, nil
}

// Signing authority must not enter a storage process through a copied secret.
func checkpointSeedMatches(value, verifier []byte) bool {
	if len(value) < ed25519.SeedSize || len(verifier) != ed25519.PublicKeySize {
		return false
	}
	key := ed25519.NewKeyFromSeed(value[:ed25519.SeedSize])
	defer clear(key)
	return bytes.Equal(key[ed25519.SeedSize:], verifier)
}

func (p *awsRestoreProof) close() { clear(p.seal) }

func (p *awsRestoreProof) VerifySignatureOriginalRestore(ctx context.Context, status mediaerasurejournal.Status) (string, time.Time, error) {
	// The caller first commits the owner quarantine. Config validation above
	// is offline. AssumeRole, configuration and provider reads begin here.
	if status.Verified == nil {
		return "", time.Time{}, errRestoreBlocked
	}
	if err := p.openVerifier(ctx); err != nil {
		return "", time.Time{}, err
	}
	return p.verifier.VerifySignatureOriginalRestore(ctx, status)
}

func (p *awsRestoreProof) VerifyPendingSignatureOriginalRestore(ctx context.Context, pending mediaerasurejournal.PendingReceipt) (mediaerasurejournal.Verified, error) {
	if err := p.openVerifier(ctx); err != nil {
		return mediaerasurejournal.Verified{}, err
	}
	return p.verifier.VerifyPendingSignatureOriginalRestore(ctx, pending)
}

func (p *awsRestoreProof) openVerifier(ctx context.Context) error {
	if p.verifier == nil {
		startup, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		base, err := p.loadAWSConfig(startup)
		if err != nil {
			return errRestoreBlocked
		}
		verifier, err := media.NewS3SignatureOriginalRestoreVerifier(startup, base, p.namespace, p.readerARN, p.seal, time.Now)
		if err != nil {
			return errRestoreBlocked
		}
		p.verifier = verifier
	}
	return nil
}

func (p *awsRestoreProof) loadAWSConfig(ctx context.Context) (aws.Config, error) {
	client := &http.Client{
		Timeout:       8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(p.namespace.Binding.Region), awsconfig.WithHTTPClient(client))
}
