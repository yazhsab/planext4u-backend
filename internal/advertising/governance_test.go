package advertising

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func examplePolicy() PlacementPolicyInput {
	return PlacementPolicyInput{Platform: "Android", ApplicationScope: "CUSTOMER", Placement: "HOME_BANNER", Enabled: true, PublisherID: exampleReportRequest().PublisherID, AppID: exampleReportRequest().AppID, AdUnitID: "ca-app-pub-1234567890123456/1234567891", Format: "BANNER", Currency: "INR", ReportingTimeZone: "America/Los_Angeles", AdvertisingConsentPolicyVersion: "advertising-v1", AnalyticsConsentPolicyVersion: "analytics-v1", DiagnosticDailyLimit: 100, DiagnosticRetentionDays: 7}
}
func TestPlacementTermsFailClosedForForeignIDsScopesAndUnboundedDiagnostics(t *testing.T) {
	if !policyTermsValid(examplePolicy()) {
		t.Fatal("valid explicit policy rejected")
	}
	for _, change := range []func(*PlacementPolicyInput){func(p *PlacementPolicyInput) { p.AdUnitID = "ca-app-pub-1111111111111111/1234567891" }, func(p *PlacementPolicyInput) { p.ApplicationScope = "VENDOR" }, func(p *PlacementPolicyInput) { p.DiagnosticDailyLimit = 1000001 }, func(p *PlacementPolicyInput) { p.DiagnosticRetentionDays = 31 }, func(p *PlacementPolicyInput) { p.AdvertisingConsentPolicyVersion = "" }, func(p *PlacementPolicyInput) { p.AnalyticsConsentPolicyVersion = "" }, func(p *PlacementPolicyInput) { p.ReportingTimeZone = "not/a/timezone" }} {
		p := examplePolicy()
		change(&p)
		if policyTermsValid(p) {
			t.Fatal("invalid policy accepted", p)
		}
	}
}
func TestGooglePlacementProofBindsApprovedAppExactUnitPlatformAndFormat(t *testing.T) {
	for _, failure := range []string{"", "app-review", "unit-app", "format", "platform", "missing", "redirect", "page-loop"} {
		t.Run(failure, func(t *testing.T) {
			var outside bool
			c, _ := NewGoogleClient(examplePolicy().PublisherID, googleCredentials(), roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "oauth2.googleapis.com" {
					return googleResponse(r, 200, googleTokenBody()), nil
				}
				if r.URL.Host != "admob.googleapis.com" {
					outside = true
					t.Fatal("non-Google origin")
				}
				if r.URL.Path == "/v1/accounts/"+examplePolicy().PublisherID {
					return googleResponse(r, 200, googleAccountBody()), nil
				}
				if strings.HasSuffix(r.URL.Path, "/apps") {
					body := `{"apps":[{"name":"accounts/pub-1234567890123456/apps/1234567890","appId":"ca-app-pub-1234567890123456~1234567890","platform":"ANDROID","appApprovalState":"APPROVED"}]}`
					if failure == "app-review" {
						body = strings.ReplaceAll(body, "APPROVED", "IN_REVIEW")
					}
					if failure == "platform" {
						body = strings.ReplaceAll(body, "ANDROID", "IOS")
					}
					if failure == "missing" {
						body = `{"apps":[]}`
					}
					if failure == "page-loop" {
						body = `{"apps":[],"nextPageToken":"same-page"}`
					}
					if failure == "redirect" {
						out := googleResponse(r, 302, "")
						out.Header.Set("Location", "https://outside.example/secret")
						return out, nil
					}
					return googleResponse(r, 200, body), nil
				}
				body := `{"adUnits":[{"name":"accounts/pub-1234567890123456/adUnits/1234567891","adUnitId":"ca-app-pub-1234567890123456/1234567891","appId":"ca-app-pub-1234567890123456~1234567890","adFormat":"BANNER"}]}`
				if failure == "unit-app" {
					body = strings.ReplaceAll(body, "~1234567890", "~1234567899")
				}
				if failure == "format" {
					body = strings.ReplaceAll(body, "BANNER", "REWARDED")
				}
				return googleResponse(r, 200, body), nil
			}))
			proof, e := c.VerifyPlacement(context.Background(), examplePolicy())
			if failure == "" {
				if e != nil || !proofMatches(examplePolicy(), proof) {
					t.Fatal(proof, e)
				}
			} else if e == nil {
				t.Fatal("unverified placement accepted", proof)
			}
			if outside {
				t.Fatal("credentials escaped fixed origin")
			}
		})
	}
}
