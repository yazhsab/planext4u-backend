//go:build linux || darwin

package mediaerasurejournal

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
)

const (
	protectionHost   = "media-erasure-authority"
	protectionPath   = "/v1/protect-receipt"
	protectionHeader = "X-P4U-Media-Journal-Authorization"
	protectionLimit  = 4096
	protectionWindow = 30 * time.Second
)

type protectionRequest struct {
	Target   protectionTarget `json:"target"`
	Nonce    string           `json:"nonce"`
	IssuedAt time.Time        `json:"issued_at"`
}

type protectionResponse struct {
	RequestSHA256 string        `json:"request_sha256"`
	Checkpoint    CheckpointRef `json:"checkpoint"`
	Signature     string        `json:"signature"`
}

func requestMAC(key, body []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = io.WriteString(mac, "p4u-media-erasure-protection-request-v1\n")
	_, _ = mac.Write(body)
	return mac.Sum(nil)
}

func acknowledgementBytes(response protectionResponse) []byte {
	response.Signature = ""
	encoded, _ := json.Marshal(response)
	return append([]byte("p4u-media-erasure-protection-ack-v1\n"), encoded...)
}

func canonicalJSON(body []byte, target any) bool {
	if json.Unmarshal(body, target) != nil {
		return false
	}
	canonical, err := json.Marshal(target)
	return err == nil && bytes.Equal(body, canonical)
}

func boundedBody(body io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, protectionLimit+1))
	if err != nil || len(data) == 0 || len(data) > protectionLimit {
		return nil, ErrUnavailable
	}
	return data, nil
}

// NewProtectionHandler creates the authentication boundary for a separately
// operated Unix-socket service. Keep the signing key and checkpoint store
// accessible only to that authority process. The worker gets a dedicated
// request key and the public verification key.
func NewProtectionHandler(authority *ProtectionAuthority, requestKey []byte) (http.Handler, error) {
	if authority == nil || len(requestKey) != 32 {
		return nil, ErrInvalid
	}
	requestKey = bytes.Clone(requestKey)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Host != protectionHost || r.URL.RequestURI() != protectionPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Content-Type") != "application/json" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body, err := boundedBody(r.Body)
		provided := r.Header.Values(protectionHeader)
		if err != nil || len(provided) != 1 || len(provided[0]) != 2*sha256.Size {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mac, err := hex.DecodeString(provided[0])
		if err != nil || !hmac.Equal(mac, requestMAC(requestKey, body)) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var request protectionRequest
		if !canonicalJSON(body, &request) || !canonicalUUID(request.Nonce) || !request.Target.valid() {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		now := time.Now()
		if !validTime(request.IssuedAt) || request.IssuedAt != request.IssuedAt.UTC() ||
			request.IssuedAt.Before(now.Add(-protectionWindow)) || request.IssuedAt.After(now.Add(time.Second)) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		ref, err := authority.protect(r.Context(), request.Target)
		if err != nil {
			if errors.Is(err, ErrConflict) || errors.Is(err, ErrCheckpointMismatch) {
				w.WriteHeader(http.StatusConflict)
			} else {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			return
		}
		response := protectionResponse{RequestSHA256: digest(body), Checkpoint: ref}
		response.Signature = hex.EncodeToString(ed25519.Sign(authority.key, acknowledgementBytes(response)))
		data, err := json.Marshal(response)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(data)
	}), nil
}

// ProtectionClient sends only exact local receipt requests. It has no signer
// private key and cannot open or mutate the protected checkpoint store.
type ProtectionClient struct {
	client   *http.Client
	key      []byte
	verifier ed25519.PublicKey
}

var _ ReceiptProtector = (*ProtectionClient)(nil)

// NewProtectionClient accepts an exact Unix socket. A mode-0660 socket
// permits an isolated authority and worker to share only a socket group.
func NewProtectionClient(socketPath string, requestKey []byte, verificationKey ed25519.PublicKey) (*ProtectionClient, error) {
	if !filepath.IsAbs(socketPath) || filepath.Clean(socketPath) != socketPath ||
		len(requestKey) != 32 || len(verificationKey) != ed25519.PublicKeySize {
		return nil, ErrInvalid
	}
	dialer := &net.Dialer{}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			info, err := os.Lstat(socketPath)
			if err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0o600 && info.Mode().Perm() != 0o660 {
				return nil, ErrUnavailable
			}
			return dialer.DialContext(ctx, "unix", socketPath)
		},
		MaxIdleConns: 2, MaxIdleConnsPerHost: 2, IdleConnTimeout: 30 * time.Second,
		MaxResponseHeaderBytes: protectionLimit,
	}
	return &ProtectionClient{
		client: &http.Client{
			Transport: transport, Timeout: storeBudget,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		key: bytes.Clone(requestKey), verifier: bytes.Clone(verificationKey),
	}, nil
}

func (c *ProtectionClient) CloseIdleConnections() { c.client.CloseIdleConnections() }

func (c *ProtectionClient) ProtectReceipt(ctx context.Context, journalID, journalDescriptor string, lookup Lookup, pendingSHA, verifiedSHA string) error {
	target := protectionTarget{
		JournalID: journalID, JournalDescriptor: journalDescriptor, Lookup: lookup,
		PendingSHA256: pendingSHA, VerifiedSHA256: verifiedSHA,
	}
	if ctx == nil || !target.valid() {
		return ErrInvalid
	}
	body, err := json.Marshal(protectionRequest{Target: target, Nonce: uuid.NewString(), IssuedAt: time.Now().UTC()})
	if err != nil {
		return ErrInvalid
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+protectionHost+protectionPath, bytes.NewReader(body))
	if err != nil {
		return ErrUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(protectionHeader, hex.EncodeToString(requestMAC(c.key, body)))
	response, err := c.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusConflict {
		return ErrConflict
	}
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "application/json" {
		return ErrUnavailable
	}
	data, err := boundedBody(response.Body)
	if err != nil {
		return err
	}
	var ack protectionResponse
	if !canonicalJSON(data, &ack) || ack.RequestSHA256 != digest(body) || !ack.Checkpoint.valid() ||
		len(ack.Signature) != 2*ed25519.SignatureSize {
		return ErrIntegrity
	}
	sig, err := hex.DecodeString(ack.Signature)
	if err != nil || ack.Signature != hex.EncodeToString(sig) || !ed25519.Verify(c.verifier, acknowledgementBytes(ack), sig) {
		return ErrIntegrity
	}
	return nil
}
