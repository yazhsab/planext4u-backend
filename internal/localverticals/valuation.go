package localverticals

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

var ErrValuationUnavailable = errors.New("home market valuation unavailable")

type ValuationRequest struct {
	TenantID     string   `json:"tenant_id"`
	Country      string   `json:"country"`
	ListingID    string   `json:"listing_id"`
	FactsDigest  string   `json:"facts_digest"`
	Currency     string   `json:"currency"`
	PropertyType string   `json:"property_type"`
	Purpose      string   `json:"purpose"`
	Locality     string   `json:"locality"`
	Latitude     float64  `json:"latitude"`
	Longitude    float64  `json:"longitude"`
	AreaSqFt     int      `json:"area_sq_ft"`
	Bedrooms     int      `json:"bedrooms"`
	Amenities    []string `json:"amenities"`
}
type ValuationResult struct {
	TenantID         string    `json:"tenant_id"`
	Country          string    `json:"country"`
	ListingID        string    `json:"listing_id"`
	FactsDigest      string    `json:"facts_digest"`
	Currency         string    `json:"currency"`
	ModelVersion     string    `json:"model_version"`
	AsOf             time.Time `json:"as_of"`
	ExpiresAt        time.Time `json:"expires_at"`
	SampleCount      int       `json:"sample_count"`
	Confidence       string    `json:"confidence"`
	PointAmountMinor int64     `json:"point_amount_minor"`
	LowerAmountMinor int64     `json:"lower_amount_minor"`
	UpperAmountMinor int64     `json:"upper_amount_minor"`
}
type ValuationProvider interface {
	Estimate(context.Context, ValuationRequest) (ValuationResult, error)
}
type HTTPValuationProvider struct {
	base   *url.URL
	client *http.Client
	token  string
}

func NewHTTPValuationProvider(base *url.URL, client *http.Client, token string) (ValuationProvider, error) {
	if base == nil || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" || (base.Scheme != "https" && (base.Scheme != "http" || (base.Hostname() != "127.0.0.1" && base.Hostname() != "localhost"))) || client == nil || client.Timeout <= 0 || len(token) < 16 || len(token) > 4096 || strings.ContainsAny(token, "\r\n") {
		return nil, ErrInvalidRequest
	}
	endpoint := *base
	copyClient := *client
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &HTTPValuationProvider{base: &endpoint, client: &copyClient, token: token}, nil
}
func (provider *HTTPValuationProvider) Estimate(ctx context.Context, input ValuationRequest) (ValuationResult, error) {
	payload, err := json.Marshal(input)
	if err != nil {
		return ValuationResult{}, ErrInvalidRequest
	}
	target := *provider.base
	target.Path = strings.TrimRight(target.Path, "/") + "/v1/home-valuations"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(payload))
	if err != nil {
		return ValuationResult{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+provider.token)
	request.Header.Set("Idempotency-Key", input.FactsDigest)
	response, err := provider.client.Do(request)
	if err != nil {
		return ValuationResult{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return ValuationResult{}, errors.New("valuation provider unavailable")
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, 32768))
	decoder.DisallowUnknownFields()
	var result ValuationResult
	if decoder.Decode(&result) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return ValuationResult{}, errors.New("valuation response invalid")
	}
	return result, nil
}
func (service *PostgresService) SetValuationProvider(provider ValuationProvider) {
	service.valuationProvider = provider
}
func valuationFacts(value HomeListing) ValuationRequest {
	amenities := append([]string{}, value.Amenities...)
	sort.Strings(amenities)
	request := ValuationRequest{TenantID: value.tenantID, Country: value.country, ListingID: value.ID, Currency: value.Price.Currency, PropertyType: value.PropertyType, Purpose: value.Purpose, Locality: value.Locality, Latitude: value.Latitude, Longitude: value.Longitude, AreaSqFt: value.AreaSqFt, Bedrooms: value.Bedrooms, Amenities: amenities}
	request.FactsDigest = digest(request)
	return request
}
func unavailableMarketEstimate(reason string, now time.Time) HomeEstimate {
	return HomeEstimate{Availability: "UNAVAILABLE", Source: "MARKET_PROVIDER", UnavailableReason: reason, Factors: map[string]string{}, GeneratedAt: now}
}
func validateMarketEstimate(request ValuationRequest, result ValuationResult, now time.Time) (HomeEstimate, error) {
	if result.TenantID != request.TenantID || result.Country != request.Country || result.ListingID != request.ListingID || result.FactsDigest != request.FactsDigest || result.Currency != request.Currency || !safeID(result.ModelVersion) || result.SampleCount < 5 || result.SampleCount > 10000000 || !hasAction([]string{"LOW", "MEDIUM", "HIGH"}, result.Confidence) || result.AsOf.IsZero() || result.AsOf.After(now.Add(time.Minute)) || result.AsOf.Before(now.Add(-24*time.Hour)) || !result.ExpiresAt.After(now) || result.ExpiresAt.After(result.AsOf.Add(24*time.Hour)) || result.LowerAmountMinor < 1 || result.PointAmountMinor < result.LowerAmountMinor || result.UpperAmountMinor < result.PointAmountMinor || result.UpperAmountMinor > 1000000000000000 || request.AreaSqFt < 1 {
		return HomeEstimate{}, ErrInvalidRequest
	}
	amount, lower, upper := Money{result.PointAmountMinor, result.Currency}, Money{result.LowerAmountMinor, result.Currency}, Money{result.UpperAmountMinor, result.Currency}
	var perArea *Money
	if result.PointAmountMinor/int64(request.AreaSqFt) > 0 {
		perArea = &Money{result.PointAmountMinor / int64(request.AreaSqFt), result.Currency}
	}
	return HomeEstimate{Availability: "AVAILABLE", Source: "MARKET_PROVIDER", Version: result.ModelVersion, Amount: &amount, PricePerArea: perArea, LowerBound: &lower, UpperBound: &upper, AsOf: &result.AsOf, ExpiresAt: &result.ExpiresAt, SampleCount: result.SampleCount, Confidence: result.Confidence, Factors: map[string]string{"method": "MARKET_COMPARABLES"}, GeneratedAt: now}, nil
}

type valuationEnvelope struct {
	Estimate    HomeEstimate `json:"estimate"`
	FactsDigest string       `json:"facts_digest"`
}

func (service *PostgresService) currentMarketEstimate(value HomeListing) HomeEstimate {
	now := service.Now()
	estimate := value.Estimate
	if service.valuationProvider == nil {
		return unavailableMarketEstimate("NOT_CONFIGURED", now)
	}
	if value.valuationFactsDigest != valuationFacts(value).FactsDigest || estimate.Availability != "AVAILABLE" || estimate.Source != "MARKET_PROVIDER" || estimate.Amount == nil || estimate.ExpiresAt == nil || !estimate.ExpiresAt.After(now) || estimate.AsOf == nil || estimate.AsOf.Before(now.Add(-24*time.Hour)) || estimate.SampleCount < 5 {
		return unavailableMarketEstimate("NO_CURRENT_VERIFIED_ESTIMATE", now)
	}
	return estimate
}
func (service *PostgresService) marketEstimate(actor Actor, id string) (HomeEstimate, error) {
	value, err := service.Home(actor, id)
	if err != nil {
		return HomeEstimate{}, err
	}
	now := service.Now()
	if service.valuationProvider == nil {
		return unavailableMarketEstimate("NOT_CONFIGURED", now), nil
	}
	if current := service.currentMarketEstimate(value); current.Availability == "AVAILABLE" {
		return current, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), localVerticalOperationTimeout)
	defer cancel()
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return HomeEstimate{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var locked bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1,0))`, actor.TenantID+":"+actor.Country+":market-valuation:"+id).Scan(&locked); err != nil {
		return HomeEstimate{}, err
	}
	if !locked {
		return unavailableMarketEstimate("LOOKUP_PENDING", now), nil
	}
	value, err = loadHome(ctx, tx, actor.TenantID, actor.Country, id, true)
	if err != nil {
		return HomeEstimate{}, err
	}
	if err := service.guardHomeOwner(ctx, tx, actor.TenantID, actor.Country, value.OwnerID); err != nil {
		return HomeEstimate{}, err
	}
	if value.OwnerID != actor.Subject {
		var verified bool
		if value.Status != "ACTIVE" {
			return HomeEstimate{}, ErrNotFound
		}
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM local_verticals.owner_verifications WHERE tenant_id=$1 AND country=$2 AND owner_identity_id=$3 AND status='VERIFIED' AND valid_until>$4)`, actor.TenantID, actor.Country, value.OwnerID, now).Scan(&verified); err != nil {
			return HomeEstimate{}, err
		}
		if !verified {
			return HomeEstimate{}, ErrNotFound
		}
	}
	if current := service.currentMarketEstimate(value); current.Availability == "AVAILABLE" {
		return current, nil
	}
	facts := valuationFacts(value)
	result, err := service.valuationProvider.Estimate(ctx, facts)
	if privacyErr := service.guardHomeOwner(ctx, tx, actor.TenantID, actor.Country, value.OwnerID); privacyErr != nil {
		return HomeEstimate{}, privacyErr
	}

	if err != nil {
		return unavailableMarketEstimate("PROVIDER_UNAVAILABLE", now), nil
	}
	estimate, err := validateMarketEstimate(facts, result, now)
	if err != nil {
		return unavailableMarketEstimate("INSUFFICIENT_VERIFIED_DATA", now), nil
	}
	encoded, err := json.Marshal(valuationEnvelope{Estimate: estimate, FactsDigest: facts.FactsDigest})
	if err != nil {
		return HomeEstimate{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE local_verticals.home_listings SET estimate=$2 WHERE id=$1`, id, encoded); err != nil {
		return HomeEstimate{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return HomeEstimate{}, mapLocalError(err)
	}
	return estimate, nil
}
