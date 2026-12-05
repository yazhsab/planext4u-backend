package qcommercedispatch

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
)

// HTTPNotificationClient implements durable notification handoff and actual
// configured-channel readiness. It never sends the delivery code itself.
type HTTPNotificationClient struct {
	base   *url.URL
	secret []byte
	client *http.Client
}

func NewHTTPNotificationClient(baseURL *url.URL, secret []byte, client *http.Client) (*HTTPNotificationClient, error) {
	if baseURL == nil || !baseURL.IsAbs() || baseURL.Host == "" || baseURL.User != nil || baseURL.RawQuery != "" || baseURL.Fragment != "" || len(secret) < 32 || len(secret) > 4096 {
		return nil, ErrInvalid
	}
	ip := net.ParseIP(baseURL.Hostname())
	if baseURL.Scheme != "https" && !(baseURL.Scheme == "http" && (baseURL.Hostname() == "localhost" || ip != nil && ip.IsLoopback())) {
		return nil, ErrInvalid
	}
	if client == nil {
		client = &http.Client{}
	}
	copyClient := *client
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if copyClient.Timeout == 0 || copyClient.Timeout > 10*time.Second {
		copyClient.Timeout = 10 * time.Second
	}
	base := *baseURL
	return &HTTPNotificationClient{&base, append([]byte(nil), secret...), &copyClient}, nil
}
func (c *HTTPNotificationClient) send(ctx context.Context, path string, value any) error {
	b, e := json.Marshal(value)
	if e != nil || len(b) > 16*1024 {
		return ErrInvalid
	}
	u := c.base.ResolveReference(&url.URL{Path: path})
	request, e := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(b))
	if e != nil {
		return e
	}
	mac := hmac.New(sha256.New, c.secret)
	mac.Write([]byte(http.MethodPost + "\n" + path + "\n"))
	mac.Write(b)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Planext4u-Internal-Signature", hex.EncodeToString(mac.Sum(nil)))
	response, e := c.client.Do(request)
	if e != nil {
		return ErrUnavailable
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 16*1024))
	if response.StatusCode != http.StatusNoContent {
		return ErrUnavailable
	}
	return nil
}
func (c *HTTPNotificationClient) SendQCommerceOffer(ctx context.Context, n fulfillment.QCommerceOfferNotification) error {
	return c.send(ctx, "/internal/v1/qcommerce/rider-offers", n)
}
func (c *HTTPNotificationClient) SendCustomerDeliveryOTP(ctx context.Context, n CustomerOTPNotification) error {
	return c.send(ctx, "/internal/v1/qcommerce/customer-code-ready", n)
}
func (c *HTTPNotificationClient) QCommerceChannelAvailable(ctx context.Context, tenant, country string) error {
	if !scope(tenant, country) {
		return ErrInvalid
	}
	return c.send(ctx, "/internal/v1/qcommerce/channel-readiness", struct {
		TenantID string `json:"tenant_id"`
		Country  string `json:"country"`
	}{tenant, country})
}
