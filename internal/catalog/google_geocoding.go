package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var (
	ErrGeocodingUnavailable = errors.New("geocoding provider unavailable")
	googleMapsKeyPattern    = regexp.MustCompile(`^AIza[A-Za-z0-9_-]{20,100}$`)
	indiaPostalCodePattern  = regexp.MustCompile(`^[1-9][0-9]{5}$`)
)

type Geocoder interface {
	Search(context.Context, string) ([]GeocodeCandidate, error)
}

type GoogleGeocoder struct {
	key    string
	client *http.Client
}

func NewGoogleGeocoder(key string) (*GoogleGeocoder, error) {
	if !googleMapsKeyPattern.MatchString(key) {
		return nil, ErrInvalidRequest
	}
	return &GoogleGeocoder{key: key, client: &http.Client{
		Timeout: 8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}, nil
}

func (provider *GoogleGeocoder) Search(ctx context.Context, query string) ([]GeocodeCandidate, error) {
	query = strings.TrimSpace(query)
	if len(query) < 2 || len(query) > 100 || strings.ContainsAny(query, "\r\n\x00") {
		return nil, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	endpoint := url.URL{Scheme: "https", Host: "maps.googleapis.com", Path: "/maps/api/geocode/json"}
	parameters := url.Values{"address": {query}, "components": {"country:IN"}, "language": {"en"}, "key": {provider.key}}
	endpoint.RawQuery = parameters.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, ErrGeocodingUnavailable
	}
	request.Header.Set("Accept", "application/json")
	response, err := provider.client.Do(request)
	if err != nil {
		// Network errors can contain the URL and its credential. Return only a
		// stable code to the gateway and service logs.
		return nil, ErrGeocodingUnavailable
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 256*1024+1))
	if err != nil || len(body) > 256*1024 || response.StatusCode != http.StatusOK {
		return nil, ErrGeocodingUnavailable
	}
	var payload struct {
		Status  string                `json:"status"`
		Results []googleGeocodeResult `json:"results"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return nil, ErrGeocodingUnavailable
	}
	if payload.Status == "ZERO_RESULTS" {
		return []GeocodeCandidate{}, nil
	}
	if payload.Status != "OK" {
		return nil, ErrGeocodingUnavailable
	}
	results := make([]GeocodeCandidate, 0, 10)
	seen := make(map[string]bool)
	for _, result := range payload.Results {
		candidate, ok := result.candidate()
		if !ok || seen[candidate.ID] {
			continue
		}
		seen[candidate.ID] = true
		results = append(results, candidate)
		if len(results) == 10 {
			break
		}
	}
	return results, nil
}

type googleGeocodeResult struct {
	PlaceID          string `json:"place_id"`
	FormattedAddress string `json:"formatted_address"`
	Components       []struct {
		LongName  string   `json:"long_name"`
		ShortName string   `json:"short_name"`
		Types     []string `json:"types"`
	} `json:"address_components"`
	Geometry struct {
		Location struct {
			Latitude  *float64 `json:"lat"`
			Longitude *float64 `json:"lng"`
		} `json:"location"`
	} `json:"geometry"`
}

func (result googleGeocodeResult) candidate() (GeocodeCandidate, bool) {
	lat, lng := result.Geometry.Location.Latitude, result.Geometry.Location.Longitude
	if lat == nil || lng == nil || math.IsNaN(*lat) || math.IsNaN(*lng) ||
		*lat < -90 || *lat > 90 || *lng < -180 || *lng > 180 ||
		result.PlaceID == "" || len(result.PlaceID) > 256 ||
		strings.ContainsAny(result.PlaceID, "\r\n\x00") ||
		strings.TrimSpace(result.FormattedAddress) == "" || len(result.FormattedAddress) > 500 ||
		strings.ContainsAny(result.FormattedAddress, "\r\n\x00") {
		return GeocodeCandidate{}, false
	}
	country, locality, district, postalCode := "", "", "", ""
	for _, component := range result.Components {
		for _, kind := range component.Types {
			switch kind {
			case "country":
				country = component.ShortName
			case "locality":
				locality = component.LongName
			case "administrative_area_level_2":
				district = component.LongName
			case "postal_code":
				postalCode = component.LongName
			}
		}
	}
	if country != "IN" || !indiaPostalCodePattern.MatchString(postalCode) {
		return GeocodeCandidate{}, false
	}
	if locality == "" {
		locality = district
	}
	if locality == "" {
		locality = result.FormattedAddress
	}
	if len(locality) > 500 || strings.ContainsAny(locality, "\r\n\x00") {
		return GeocodeCandidate{}, false
	}
	return GeocodeCandidate{ID: result.PlaceID, Label: result.FormattedAddress, Locality: locality,
		PostalCode: postalCode, Latitude: *lat, Longitude: *lng, Source: "GOOGLE_MAPS"}, true
}
