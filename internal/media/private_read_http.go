package media

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"time"
)

// PrivateReadResolver is called by the authenticated domain authority, not by a
// client claiming another user's upload. The grant remains server-to-server.
type PrivateReadResolver interface {
	ResolvePrivateRead(context.Context, PrivateReadClaims) (PrivatePresentation, error)
}
type HTTPPrivateReadResolver struct {
	base   *url.URL
	client *http.Client
	signer *PrivateReadSigner
}

func NewHTTPPrivateReadResolver(base *url.URL, client *http.Client, signer *PrivateReadSigner) (*HTTPPrivateReadResolver, error) {
	if base == nil || base.Host == "" || (base.Scheme != "https" && base.Scheme != "http") || base.User != nil || base.RawQuery != "" || base.Fragment != "" || (base.Path != "" && base.Path != "/") || client == nil || (client.Timeout <= 0 || client.Timeout > 30*time.Second) || signer == nil {
		return nil, ErrInvalidRequest
	}
	endpoint := *base
	copyClient := *client
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &HTTPPrivateReadResolver{base: &endpoint, client: &copyClient, signer: signer}, nil
}
func (resolver *HTTPPrivateReadResolver) ResolvePrivateRead(ctx context.Context, claims PrivateReadClaims) (PrivatePresentation, error) {
	if claims.Purpose == "" {
		claims.Purpose = PurposeSocialVoice
	}
	token, err := resolver.signer.Issue(claims)
	if err != nil {
		return PrivatePresentation{}, ErrInvalidRequest
	}
	body, _ := json.Marshal(map[string]string{"grant": token})
	endpoint := *resolver.base
	endpoint.Path = "/v1/media/private:resolve"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return PrivatePresentation{}, ErrDependency
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Planext4u-Tenant", claims.TenantID)
	request.Header.Set("X-Planext4u-Country", claims.Country)
	request.Header.Set("X-Planext4u-Subject", claims.RequesterID)
	response, err := resolver.client.Do(request)
	if err != nil {
		return PrivatePresentation{}, ErrDependency
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return PrivatePresentation{}, ErrNotFound
	}
	if response.StatusCode != http.StatusOK {
		return PrivatePresentation{}, ErrDependency
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, 8192))
	decoder.DisallowUnknownFields()
	var value PrivatePresentation
	if decoder.Decode(&value) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return PrivatePresentation{}, ErrDependency
	}
	parsed, err := url.Parse(value.URL)
	remaining := value.ExpiresAt.Sub(resolver.signer.clock().UTC())
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" || value.AssetID != claims.AssetID || (claims.ExpiresAt > 0 && value.ExpiresAt.Unix() > claims.ExpiresAt) || remaining < time.Second || remaining > time.Minute || !validMetadata(ObjectMetadata{ContentType: value.ContentType, SizeBytes: 1, SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, claims.Purpose) {
		return PrivatePresentation{}, ErrDependency
	}
	if visualPurpose(claims.Purpose) && (value.Width < 1 || value.Width > 4096 || value.Height < 1 || value.Height > 4096 || int64(value.Width)*int64(value.Height) > 20000000 || claims.Purpose == PurposeSocialVideo && (value.ContentType != "video/mp4" || value.DurationMS <= 0 || value.DurationMS > 120000) || claims.Purpose != PurposeSocialVideo && value.DurationMS != 0) {
		return PrivatePresentation{}, ErrDependency
	}
	return value, nil
}
