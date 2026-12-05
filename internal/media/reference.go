package media

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// ReferenceValidator consults the media-owned API, never another service's tables.
type ReferenceValidator interface {
	Validate(context.Context, string, string, string, string, Purpose, ...string) error
}

type HTTPReferenceValidator struct {
	base   *url.URL
	client *http.Client
}

func NewHTTPReferenceValidator(base *url.URL, client *http.Client) (*HTTPReferenceValidator, error) {
	if base == nil || base.Host == "" || (base.Scheme != "https" && base.Scheme != "http") || base.User != nil || base.RawQuery != "" || base.Fragment != "" || strings.Trim(base.Path, "/") != "" || client == nil || client.Timeout <= 0 {
		return nil, ErrInvalidRequest
	}
	copyURL := *base
	copyClient := *client
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &HTTPReferenceValidator{base: &copyURL, client: &copyClient}, nil
}

func (validator *HTTPReferenceValidator) Validate(ctx context.Context, tenant, country, owner, id string, purpose Purpose, resources ...string) error {
	if !safeID(tenant) || !validCountry(country) || !safeID(owner) || !safeID(id) || !validPurpose(purpose) {
		return ErrInvalidRequest
	}
	target := *validator.base
	target.Path = "/v1/media/" + id
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return ErrDependency
	}
	request.Header.Set("X-Planext4u-Tenant", tenant)
	request.Header.Set("X-Planext4u-Country", country)
	request.Header.Set("X-Planext4u-Subject", owner)
	response, err := validator.client.Do(request)
	if err != nil {
		return ErrDependency
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	if response.StatusCode != http.StatusOK {
		return ErrDependency
	}
	var asset Asset
	decoder := json.NewDecoder(io.LimitReader(response.Body, 16384))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&asset) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return ErrDependency
	}
	if asset.ID != id || asset.Purpose != purpose || asset.State != StateReady || asset.ReadyAt == nil || (listingImagePurpose(purpose) && asset.ProcessedAt == nil) || (visualPurpose(purpose) && !sealedVisualAssetReference(asset)) || (externalProcessingPurpose(purpose) && !sealedPrivateAssetReference(asset)) || (len(resources) > 0 && asset.ResourceID != resources[0]) {
		return ErrConflict
	}
	return nil
}

// ValidatePrivateReference fails closed when the media authority is unavailable.
func ValidatePrivateReference(ctx context.Context, validator ReferenceValidator, tenant, country, owner, id string, purpose Purpose, resources ...string) error {
	if validator == nil {
		return ErrDependency
	}
	return validator.Validate(ctx, tenant, country, owner, id, purpose, resources...)
}
