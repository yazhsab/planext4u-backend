package franchisepayout

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type HTTPProviderConfig struct {
	BaseURL     *url.URL
	Token       string
	HMACSecret  []byte
	Timeout     time.Duration
	Development bool
}

type HTTPProvider struct {
	base   url.URL
	token  string
	secret []byte
	client *http.Client
	random func([]byte) (int, error)
}

func NewHTTPProvider(config HTTPProviderConfig) (*HTTPProvider, error) {
	b := config.BaseURL
	loopback := b != nil && (strings.EqualFold(b.Hostname(), "localhost") || net.ParseIP(b.Hostname()) != nil && net.ParseIP(b.Hostname()).IsLoopback())
	if b == nil || b.Host == "" || b.User != nil || b.RawQuery != "" || b.Fragment != "" || strings.Trim(b.Path, "/") != "" || b.Scheme != "https" && !(config.Development && b.Scheme == "http" && loopback) || len(config.Token) < 16 || len(config.Token) > 4096 || strings.TrimSpace(config.Token) != config.Token || strings.ContainsAny(config.Token, "\r\n") || len(config.HMACSecret) < 32 || len(config.HMACSecret) > 4096 || config.Timeout <= 0 || config.Timeout > 15*time.Second {
		return nil, ErrInvalid
	}
	return &HTTPProvider{base: *b, token: config.Token, secret: append([]byte(nil), config.HMACSecret...), random: rand.Read, client: &http.Client{Timeout: config.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// ReceiptSignature documents the bridge response authentication protocol. Bind
// each response to the unpredictable request nonce, HTTP method/path/status and
// exact body bytes. A valid signature captured for another request cannot replay.
func ReceiptSignature(secret []byte, nonce, method, path string, status int, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(nonce + "\n" + method + "\n" + path + "\n" + strconv.Itoa(status) + "\n"))
	_, _ = mac.Write(body)
	return "v1=" + hex.EncodeToString(mac.Sum(nil))
}

func (p *HTTPProvider) VerifyDestination(ctx context.Context, d Destination) (DestinationProof, error) {
	var result DestinationProof
	if !validDestination(d) {
		return result, ErrInvalid
	}
	err := p.call(ctx, http.MethodPost, "/v1/franchise-payout-destinations/verify", d, "", &result)
	if err == nil && (result.Destination != d || !result.Verified || !result.NameMatched) {
		return result, ErrUnverified
	}
	return result, err
}

func (p *HTTPProvider) Submit(ctx context.Context, t Transfer) (Receipt, error) {
	var result Receipt
	if !validTransfer(t) {
		return result, ErrInvalid
	}
	err := p.call(ctx, http.MethodPost, "/v1/franchise-payouts", t, "franchise-payout:"+t.PayoutID, &result)
	if err == nil {
		err = validateReceipt(t, result)
		if result.Status == "NOT_FOUND" {
			err = ErrUnverified
		}
	}
	return result, err
}

func (p *HTTPProvider) Status(ctx context.Context, t Transfer) (Receipt, error) {
	var result Receipt
	if !validTransfer(t) {
		return result, ErrInvalid
	}
	err := p.call(ctx, http.MethodPost, "/v1/franchise-payouts/lookup", t, "", &result)
	if err == nil {
		err = validateReceipt(t, result)
	}
	return result, err
}

func (p *HTTPProvider) call(ctx context.Context, method, path string, input any, key string, output any) error {
	var nonceBytes [32]byte
	if n, err := p.random(nonceBytes[:]); err != nil || n != len(nonceBytes) {
		return ErrUnavailable
	}
	nonce := hex.EncodeToString(nonceBytes[:])
	body, err := json.Marshal(input)
	if err != nil {
		return ErrInvalid
	}
	target := p.base
	target.Path = path
	request, err := http.NewRequestWithContext(ctx, method, target.String(), bytes.NewReader(body))
	if err != nil {
		return ErrUnavailable
	}
	request.Header.Set("Authorization", "Bearer "+p.token)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("X-P4U-Request-Nonce", nonce)
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	response, err := p.client.Do(request)
	if err != nil {
		return ErrUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusCreated {
		return ErrUnavailable
	}
	if strings.TrimSpace(strings.Split(response.Header.Get("Content-Type"), ";")[0]) != "application/json" {
		return ErrUnverified
	}
	const maxBody = 64 * 1024
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return ErrUnverified
	}
	values := response.Header.Values("X-P4U-Receipt-Signature")
	if len(values) != 1 || !hmac.Equal([]byte(values[0]), []byte(ReceiptSignature(p.secret, nonce, method, path, response.StatusCode, raw))) {
		return ErrUnverified
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(output) != nil || decoder.Decode(new(any)) != io.EOF {
		return ErrUnverified
	}
	return nil
}

// SettlementCall reuses the authenticated, nonce-bound receipt transport for
// vendor/rider transfers. Domain-specific correlation and bank-role validation
// remain the settlement adapter's responsibility; arbitrary routes are rejected.
func (p *HTTPProvider) SettlementCall(ctx context.Context, path string, input any, key string, output any) error {
	switch path {
	case "/v1/settlement-payout-destinations/verify", "/v1/settlement-payouts", "/v1/settlement-payouts/lookup":
		return p.call(ctx, http.MethodPost, path, input, key, output)
	default:
		return ErrInvalid
	}
}
