package adcashevidence

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/yazhsab/planext4u-backend/internal/sessionauthority"
)

const (
	remittancePath   = "/v1/advertising-cash/remittances/lookup"
	bankMovementPath = "/v1/advertising-cash/bank-movements/lookup"
	signatureHeader  = "X-P4U-Ad-Cash-Proof"
	requestPurpose   = "p4u-advertising-cash-request-v1"
	responsePurpose  = "p4u-advertising-cash-response-v1"
	remittanceFinal  = "FINAL"
	bankCredit       = "SETTLED_CREDIT"
	lifetime         = 4 * time.Second
	allowedClockSkew = time.Second
	maxBody          = 4 << 10
)

type AuthorityConfig struct {
	BaseURL string
	ID      string
	Key     []byte
}

type endpoint struct {
	url *url.URL
	id  string
	key []byte
}

type Client struct {
	remittance   endpoint
	bankMovement endpoint
	http         *http.Client
}

var _ Reader = (*Client)(nil)

// NewClient configures two independent read authorities without contacting
// either. Keys must be different and dedicated to the respective authorities.
func NewClient(remittance, bank AuthorityConfig, development bool) (*Client, error) {
	r, err := newEndpoint(remittance, remittancePath, development)
	if err != nil {
		return nil, err
	}
	b, err := newEndpoint(bank, bankMovementPath, development)
	if err != nil {
		return nil, err
	}
	// SHA-256 HMAC zero-pads keys up to one block before use.
	if r.id == b.id || hmac.Equal(bytes.TrimRight(r.key, "\x00"), bytes.TrimRight(b.key, "\x00")) {
		return nil, ErrInvalid
	}
	if !development && normalizedHost(r.url) == normalizedHost(b.url) {
		return nil, ErrInvalid
	}
	return &Client{remittance: r, bankMovement: b, http: newHTTPClient()}, nil
}

func newHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	transport.ResponseHeaderTimeout = lifetime
	transport.MaxResponseHeaderBytes = maxBody
	transport.MaxConnsPerHost = 16
	transport.MaxIdleConnsPerHost = 4
	transport.DisableCompression = true
	return &http.Client{
		Transport: transport,
		Timeout:   lifetime,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func newEndpoint(config AuthorityConfig, path string, development bool) (endpoint, error) {
	u, err := sessionauthority.ValidateURL(config.BaseURL, development)
	if err != nil || normalizedHost(u) == "" || u.ForceQuery || strings.Contains(config.BaseURL, "#") ||
		!ValidReference(config.ID) || len(config.Key) < 32 || len(config.Key) > 64 ||
		strings.IndexFunc(u.Hostname(), func(r rune) bool { return r > unicode.MaxASCII }) >= 0 {
		return endpoint{}, ErrInvalid
	}
	if u.Scheme == "http" && !strings.EqualFold(u.Hostname(), "localhost") && !net.ParseIP(u.Hostname()).IsLoopback() {
		return endpoint{}, ErrInvalid
	}
	u.Path = path
	return endpoint{url: u, id: config.ID, key: bytes.Clone(config.Key)}, nil
}

func normalizedHost(u *url.URL) string {
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.WithZone("").Unmap().String()
	}
	return host
}

func (c *Client) CloseIdleConnections() { c.http.CloseIdleConnections() }

type wireRequest struct {
	Lookup
	AuthorityID string `json:"authority_id"`
	Nonce       string `json:"nonce"`
	Issued      int64  `json:"issued_at_ms"`
	Deadline    int64  `json:"deadline_ms"`
}

type commonClaims struct {
	Scope       Scope  `json:"scope"`
	AuthorityID string `json:"authority_id"`
	Reference   string `json:"reference"`
	Currency    string `json:"currency"`
	AmountMinor int64  `json:"amount_minor"`
}

type remittanceClaims struct {
	commonClaims
	FinalizedAt time.Time `json:"finalized_at"`
}

type bankMovementClaims struct {
	commonClaims
	RemittanceAuthorityID string    `json:"remittance_authority_id"`
	RemittanceReference   string    `json:"remittance_reference"`
	SettledAt             time.Time `json:"settled_at"`
}

type wireResponse[T any] struct {
	Status     string    `json:"status"`
	ObservedAt time.Time `json:"observed_at"`
	Receipt    T         `json:"receipt"`
}

type observationWindow struct{ issued, received time.Time }

func (w observationWindow) contains(observed time.Time) bool {
	return !observed.Before(w.issued.Add(-allowedClockSkew)) &&
		!observed.After(w.received.Add(allowedClockSkew))
}

func (c *Client) ReadRemittance(ctx context.Context, lookup Lookup) (Remittance, error) {
	var reply wireResponse[remittanceClaims]
	window, err := c.lookup(ctx, c.remittance, lookup, &reply)
	if err != nil {
		return Remittance{}, err
	}
	claims := reply.Receipt
	claims.FinalizedAt = claims.FinalizedAt.UTC()
	digest, err := evidenceDigest(remittanceFinal, claims)
	result := Remittance{
		Scope: claims.Scope, AuthorityID: claims.AuthorityID, Reference: claims.Reference,
		Currency: claims.Currency, AmountMinor: claims.AmountMinor, FinalizedAt: claims.FinalizedAt,
		ObservedAt: reply.ObservedAt.UTC(), EvidenceSHA256: digest,
	}
	if err != nil || reply.Status != remittanceFinal || !window.contains(reply.ObservedAt) ||
		result.AuthorityID != c.remittance.id || !result.ValidFor(lookup) {
		return Remittance{}, ErrUnavailable
	}
	return result, nil
}

func (c *Client) ReadBankMovement(ctx context.Context, lookup Lookup) (BankMovement, error) {
	var reply wireResponse[bankMovementClaims]
	window, err := c.lookup(ctx, c.bankMovement, lookup, &reply)
	if err != nil {
		return BankMovement{}, err
	}
	claims := reply.Receipt
	claims.SettledAt = claims.SettledAt.UTC()
	digest, err := evidenceDigest(bankCredit, claims)
	result := BankMovement{
		Scope: claims.Scope, AuthorityID: claims.AuthorityID, Reference: claims.Reference,
		RemittanceAuthorityID: claims.RemittanceAuthorityID, RemittanceReference: claims.RemittanceReference,
		Currency: claims.Currency, AmountMinor: claims.AmountMinor, SettledAt: claims.SettledAt,
		ObservedAt: reply.ObservedAt.UTC(), EvidenceSHA256: digest,
	}
	if err != nil || reply.Status != bankCredit || !window.contains(reply.ObservedAt) ||
		result.AuthorityID != c.bankMovement.id || result.RemittanceAuthorityID != c.remittance.id ||
		!result.ValidFor(lookup) {
		return BankMovement{}, ErrUnavailable
	}
	return result, nil
}

func evidenceDigest(status string, claims any) (string, error) {
	body, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(append([]byte("p4u-advertising-cash-evidence-v1\n"+status+"\n"), body...))
	return hex.EncodeToString(digest[:]), nil
}

func signature(key []byte, purpose, binding string, body []byte) string {
	digest := sha256.Sum256(body)
	mac := hmac.New(sha256.New, key)
	_, _ = io.WriteString(mac, purpose+"\n"+binding+"\n"+hex.EncodeToString(digest[:]))
	return hex.EncodeToString(mac.Sum(nil))
}

func requestProof(authority endpoint, body []byte) string {
	return signature(authority.key, requestPurpose, "POST\n"+authority.url.Path+"\n"+authority.id, body)
}

func responseProof(key []byte, request string, status int, body []byte) string {
	return signature(key, responsePurpose, request+"\n"+strconv.Itoa(status), body)
}

func (c *Client) lookup(ctx context.Context, authority endpoint, lookup Lookup, output any) (observationWindow, error) {
	return lookupAt(ctx, c.http, authority, lookup, output, maxBody)
}

func lookupAt(ctx context.Context, client *http.Client, authority endpoint, lookup Lookup, output any, bodyLimit int64) (observationWindow, error) {
	if ctx == nil || !lookup.Valid() {
		return observationWindow{}, ErrInvalid
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return observationWindow{}, ErrUnavailable
	}
	issued := time.Now()
	deadline := issued.Add(lifetime)
	data, err := json.Marshal(wireRequest{
		Lookup: lookup, AuthorityID: authority.id, Nonce: hex.EncodeToString(nonce[:]),
		Issued: issued.UnixMilli(), Deadline: deadline.UnixMilli(),
	})
	if err != nil {
		return observationWindow{}, ErrInvalid
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, authority.url.String(), bytes.NewReader(data))
	if err != nil {
		return observationWindow{}, ErrUnavailable
	}
	proof := requestProof(authority, data)
	request.Header.Set(signatureHeader, proof)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Cache-Control", "no-store")
	reply, err := client.Do(request)
	if err != nil {
		return observationWindow{}, ErrUnavailable
	}
	defer reply.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(reply.Body, bodyLimit+1))
	received := time.Now()
	values := reply.Header.Values(signatureHeader)
	if err != nil || int64(len(raw)) > bodyLimit || !received.Before(deadline) || ctx.Err() != nil ||
		len(values) != 1 || !hmac.Equal([]byte(values[0]), []byte(responseProof(authority.key, proof, reply.StatusCode, raw))) {
		return observationWindow{}, ErrUnavailable
	}
	switch reply.StatusCode {
	case http.StatusForbidden:
		if len(raw) == 0 {
			return observationWindow{}, ErrDenied
		}
	case http.StatusNotFound:
		if len(raw) == 0 {
			return observationWindow{}, ErrNotFound
		}
	case http.StatusOK:
		mediaType, _, err := mime.ParseMediaType(reply.Header.Get("Content-Type"))
		if err == nil && len(reply.Header.Values("Content-Type")) == 1 && mediaType == "application/json" && decode(raw, output) {
			return observationWindow{issued: issued, received: received}, nil
		}
	}
	return observationWindow{}, ErrUnavailable
}

func decode(data []byte, output any) bool {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(output) == nil && errors.Is(decoder.Decode(new(any)), io.EOF)
}
