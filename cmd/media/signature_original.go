package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

func signatureOriginalConfig(lookup func(string) (string, bool), legacyBucket string) (media.S3SignatureOriginalConfig, *url.URL, error) {
	var cfg media.S3SignatureOriginalConfig
	value := func(name string) string { return requiredValue(lookup, "MEDIA_SIGNATURE_ORIGINAL_"+name) }
	switch value("STORAGE_ENABLED") {
	case "", "false":
		return cfg, nil, nil
	case "true":
	default:
		return cfg, nil, errors.New("signature original storage requires an explicit boolean")
	}
	tenant, tenantErr := uuid.Parse(value("TENANT_ID"))
	namespace, namespaceErr := uuid.Parse(value("NAMESPACE_ID"))
	if tenantErr != nil || namespaceErr != nil || tenant.String() != value("TENANT_ID") || namespace.String() != value("NAMESPACE_ID") {
		return cfg, nil, media.ErrInvalidRequest
	}
	cfg.Binding = media.SignatureOriginalBinding{
		GenerationID: namespace, TenantID: tenant, Country: value("COUNTRY"), Partition: value("AWS_PARTITION"),
		AccountID: value("AWS_ACCOUNT_ID"), Region: value("AWS_REGION"), Bucket: value("BUCKET"), KeyPrefix: "tenants/" + tenant.String() + "/owners/",
	}
	cfg.UploadRoleARN, cfg.WorkerRoleARN = value("UPLOAD_ROLE_ARN"), value("WORKER_ROLE_ARN")
	endpoint, err := parseEndpoint(value("SCANNER_URL"))
	if err != nil || endpoint.Scheme != "https" || cfg.Binding.Bucket == legacyBucket {
		return media.S3SignatureOriginalConfig{}, nil, media.ErrInvalidRequest
	}
	if _, err := cfg.Binding.Fingerprint(); err != nil {
		return media.S3SignatureOriginalConfig{}, nil, err
	}
	return cfg, endpoint, nil
}

func configureSignatureOriginalStorage(ctx context.Context, lookup func(string) (string, bool), runtime runtimeConfig, repository *media.PostgresRepository, service *media.Service, legacyScannerToken string, restoreAdmission signatureRestoreAdmission) (*media.S3SignatureOriginalStorage, error) {
	cfg, endpoint, err := signatureOriginalConfig(lookup, runtime.bucket)
	if err != nil || endpoint == nil {
		return nil, err
	}
	if !restoreAdmission.allows(cfg.Binding) {
		return nil, media.ErrDependency
	}
	if err := repository.SignatureOriginalReady(ctx, cfg.Binding); err != nil {
		return nil, err
	}
	tokenFile := requiredValue(lookup, "MEDIA_SIGNATURE_ORIGINAL_SCANNER_TOKEN_FILE")
	if !filepath.IsAbs(tokenFile) {
		return nil, media.ErrInvalidRequest
	}
	token, err := readRegularFile(tokenFile, 4096)
	if err != nil || strings.TrimSpace(string(token)) == strings.TrimSpace(legacyScannerToken) {
		return nil, media.ErrInvalidRequest
	}
	scanner, err := media.NewHTTPMalwareScanner(endpoint, &http.Client{Timeout: runtime.scannerTimeout}, string(token))
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 6 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	provider, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(cfg.Binding.Region), awsconfig.WithHTTPClient(client))
	if err != nil {
		return nil, err
	}
	tokens := sts.NewFromConfig(provider)
	if options := tokens.Options(); options.BaseEndpoint != nil || options.EndpointResolver != nil {
		return nil, media.ErrPrivateUploadWriteFenceRequired
	}
	provider.Credentials = aws.NewCredentialsCache(stscreds.NewAssumeRoleProvider(tokens, cfg.UploadRoleARN, func(options *stscreds.AssumeRoleOptions) {
		options.RoleSessionName = "planext4u-media-signature-upload"
	}))
	storage, err := media.NewS3SignatureOriginalStorage(ctx, s3.NewFromConfig(provider), cfg, time.Now)
	if err != nil {
		return nil, err
	}
	if err := service.SetSignatureOriginalStorage(storage, scanner); err != nil {
		return nil, err
	}
	return storage, nil
}
