package advertising

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"strings"
)

// VerifyPlacement uses only authenticated fixed-origin readonly Google APIs.
// https://developers.google.com/admob/api/reference/rest/v1/accounts.apps/list
// https://developers.google.com/admob/api/reference/rest/v1/accounts.adUnits/list
func (c *GoogleClient) VerifyPlacement(ctx context.Context, p PlacementPolicyInput) (PlacementVerification, error) {
	out := PlacementVerification{}
	if !policyTermsValid(p) || p.PublisherID != c.publisher {
		return out, ErrInvalid
	}
	token, e := c.accessToken(ctx)
	if e != nil {
		return out, e
	}
	evidence := sha256.New()
	get := func(path string, query url.Values, target any) error {
		rawURL := "https://admob.googleapis.com/v1/accounts/" + c.publisher + path
		if len(query) > 0 {
			rawURL += "?" + query.Encode()
		}
		r, e := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if e != nil {
			return ErrProviderUnavailable
		}
		r.Header.Set("Authorization", "Bearer "+token)
		b, e := c.send(r, maxReportBytes)
		if e != nil {
			return e
		}
		evidence.Write(b)
		evidence.Write([]byte{0})
		return decodeJSON(b, target, false)
	}
	var account struct {
		Name      string `json:"name"`
		Publisher string `json:"publisherId"`
		Currency  string `json:"currencyCode"`
		Zone      string `json:"reportingTimeZone"`
	}
	if e = get("", nil, &account); e != nil {
		return out, e
	}
	if account.Name != "accounts/"+p.PublisherID || account.Publisher != p.PublisherID || account.Currency != p.Currency || account.Zone != p.ReportingTimeZone {
		return out, ErrProviderUnavailable
	}
	var appFound, unitFound bool
	seen := map[string]bool{}
	page := ""
	for i := 0; i < 10; i++ {
		var result struct {
			Apps []struct {
				Name     string `json:"name"`
				ID       string `json:"appId"`
				Platform string `json:"platform"`
				State    string `json:"appApprovalState"`
			} `json:"apps"`
			Next string `json:"nextPageToken"`
		}
		query := url.Values{"pageSize": {"500"}}
		if page != "" {
			query.Set("pageToken", page)
		}
		if e = get("/apps", query, &result); e != nil {
			return out, e
		}
		if len(result.Apps) > 500 {
			return out, ErrProviderUnavailable
		}
		for _, a := range result.Apps {
			if a.ID == p.AppID {
				if a.Name != "accounts/"+p.PublisherID+"/apps/"+strings.Split(p.AppID, "~")[1] || a.Platform != map[string]string{"Android": "ANDROID", "iOS": "IOS"}[p.Platform] || a.State != "APPROVED" {
					return out, ErrProviderUnavailable
				}
				appFound = true
			}
		}
		if appFound || result.Next == "" {
			break
		}
		if len(result.Next) > 2048 || seen[result.Next] {
			return out, ErrProviderUnavailable
		}
		seen[result.Next] = true
		page = result.Next
	}
	if !appFound {
		return out, ErrProviderUnavailable
	}
	seen = map[string]bool{}
	page = ""
	for i := 0; i < 10; i++ {
		var result struct {
			Units []struct {
				Name   string `json:"name"`
				ID     string `json:"adUnitId"`
				App    string `json:"appId"`
				Format string `json:"adFormat"`
			} `json:"adUnits"`
			Next string `json:"nextPageToken"`
		}
		query := url.Values{"pageSize": {"500"}}
		if page != "" {
			query.Set("pageToken", page)
		}
		if e = get("/adUnits", query, &result); e != nil {
			return out, e
		}
		if len(result.Units) > 500 {
			return out, ErrProviderUnavailable
		}
		for _, u := range result.Units {
			if u.ID == p.AdUnitID {
				if u.Name != "accounts/"+p.PublisherID+"/adUnits/"+strings.Split(p.AdUnitID, "/")[1] || u.App != p.AppID || u.Format != p.Format {
					return out, ErrProviderUnavailable
				}
				unitFound = true
			}
		}
		if unitFound || result.Next == "" {
			break
		}
		if len(result.Next) > 2048 || seen[result.Next] {
			return out, ErrProviderUnavailable
		}
		seen[result.Next] = true
		page = result.Next
	}
	if !unitFound {
		return out, ErrProviderUnavailable
	}
	return PlacementVerification{PublisherID: p.PublisherID, AppID: p.AppID, AdUnitID: p.AdUnitID, Platform: p.Platform, Format: p.Format, Currency: p.Currency, ReportingTimeZone: p.ReportingTimeZone, EvidenceSHA256: hex.EncodeToString(evidence.Sum(nil))}, nil
}
