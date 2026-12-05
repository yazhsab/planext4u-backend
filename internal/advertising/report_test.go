package advertising

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func exampleReportRequest() ReportRequest {
	return ReportRequest{PublisherID: "pub-1234567890123456", AppID: "ca-app-pub-1234567890123456~1234567890", Platform: "Android", Country: "IN", Currency: "INR", StartDate: "2026-10-01", EndDate: "2026-10-02"}
}

func exampleReport() []byte {
	return []byte(`[
	 {"header":{"dateRange":{"startDate":{"year":2026,"month":10,"day":1},"endDate":{"year":2026,"month":10,"day":2}},"localizationSettings":{"currencyCode":"INR","languageCode":"en-US"},"reportingTimeZone":"America/Los_Angeles"}},
	 {"row":{"dimensionValues":{"DATE":{"value":"20261001"},"APP":{"value":"ca-app-pub-1234567890123456~1234567890"},"PLATFORM":{"value":"Android"},"COUNTRY":{"value":"IN"}},"metricValues":{"IMPRESSIONS":{"integerValue":"500000"},"CLICKS":{"integerValue":"10000"},"ESTIMATED_EARNINGS":{"microsValue":"100000000000"}}}},
	 {"row":{"dimensionValues":{"DATE":{"value":"20261002"},"APP":{"value":"ca-app-pub-1234567890123456~1234567890"},"PLATFORM":{"value":"Android"},"COUNTRY":{"value":"IN"}},"metricValues":{"IMPRESSIONS":{"integerValue":"10"},"CLICKS":{"integerValue":"0"},"ESTIMATED_EARNINGS":{"microsValue":"-1000000"}}}},
	 {"footer":{"matchingRowCount":"2"}}
	]`)
}

func TestGoogleReportBindsScopePreservesSignedEstimatesAndEvidence(t *testing.T) {
	report, err := ParseNetworkReport(exampleReport(), exampleReportRequest(), "America/Los_Angeles")
	if err != nil || !report.Complete || report.RecognizedRevenue || report.Basis != "GOOGLE_REPORTED_ESTIMATE" || report.Impressions != "500010" || report.Clicks != "10000" || report.EstimatedEarningsMicros != "99999000000" || len(report.Rows) != 2 || len(report.EvidenceSHA256) != 64 {
		t.Fatalf("report mismatch: %+v, %v", report, err)
	}
	// Provider earnings already include monetization. Never add a CPC projection.
	if report.EstimatedEarningsMicros == "149999000000" {
		t.Fatal("projection was added to provider earnings")
	}
}

func TestGoogleReportRejectsTruncatedMixedLossyAndDuplicateRows(t *testing.T) {
	valid := string(exampleReport())
	for name, body := range map[string]string{
		"truncated":                 valid[:len(valid)-20],
		"trailing JSON":             valid + `{}`,
		"foreign country":           strings.Replace(valid, `"value":"IN"`, `"value":"US"`, 1),
		"foreign app":               strings.Replace(valid, `~1234567890`, `~1234567891`, 1),
		"wrong platform":            strings.Replace(valid, `"value":"Android"`, `"value":"iOS"`, 1),
		"wrong currency":            strings.Replace(valid, `"currencyCode":"INR"`, `"currencyCode":"USD"`, 1),
		"wrong timezone":            strings.Replace(valid, `America/Los_Angeles`, `Asia/Kolkata`, 1),
		"out of range date":         strings.Replace(valid, `20261001`, `20261003`, 1),
		"duplicate date":            strings.Replace(valid, `20261002`, `20261001`, 1),
		"double metric":             strings.Replace(valid, `"integerValue":"500000"`, `"doubleValue":500000`, 1),
		"ambiguous metric":          strings.Replace(valid, `"integerValue":"500000"`, `"integerValue":"500000","microsValue":"500000"`, 1),
		"numeric instead of string": strings.Replace(valid, `"integerValue":"500000"`, `"integerValue":500000`, 1),
		"negative impressions":      strings.Replace(valid, `"integerValue":"500000"`, `"integerValue":"-1"`, 1),
		"overflow impressions":      strings.Replace(valid, `"integerValue":"500000"`, `"integerValue":"9223372036854775808"`, 1),
		"noncanonical decimal":      strings.Replace(valid, `"integerValue":"500000"`, `"integerValue":"0500000"`, 1),
		"unknown field":             strings.Replace(valid, `"matchingRowCount":"2"`, `"matchingRowCount":"2","ignored":true`, 1),
		"mixed envelope":            strings.Replace(valid, `{"footer":{"matchingRowCount":"2"}}`, `{"footer":{"matchingRowCount":"2"},"row":{}}`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseNetworkReport([]byte(body), exampleReportRequest(), "America/Los_Angeles"); !errors.Is(err, ErrInvalid) {
				t.Fatalf("accepted invalid report: %v", err)
			}
		})
	}
	if _, err := ParseNetworkReport(make([]byte, maxReportBytes+1), exampleReportRequest(), "America/Los_Angeles"); err == nil {
		t.Fatal("oversized body accepted")
	}
}

func TestGoogleReportPreservesWarningsWithoutClaimingComplete(t *testing.T) {
	body := strings.Replace(string(exampleReport()), `"matchingRowCount":"2"`, `"matchingRowCount":"3","warnings":[{"type":"DATA_DELAYED","description":"provider detail"},{"type":"NEW_WARNING","description":"future warning"}]`, 1)
	report, err := ParseNetworkReport([]byte(body), exampleReportRequest(), "America/Los_Angeles")
	if err != nil || report.Complete || len(report.WarningTypes) != 3 || report.WarningTypes[0] != "DATA_DELAYED" || report.WarningTypes[1] != "OTHER" || report.WarningTypes[2] != "ROW_COUNT_DIFFERENCE" {
		t.Fatalf("warnings lost: %+v, %v", report, err)
	}
	encoded, _ := json.Marshal(report)
	if strings.Contains(string(encoded), "provider detail") {
		t.Fatal("unneeded provider free text leaked into report")
	}
}

func TestGoogleReportRequestValidation(t *testing.T) {
	for _, mutate := range []func(*ReportRequest){
		func(r *ReportRequest) { r.PublisherID = "pub-1111111111111111" },
		func(r *ReportRequest) { r.AppID = "x" },
		func(r *ReportRequest) { r.StartDate = "2026-10-03" },
		func(r *ReportRequest) { r.StartDate = "2026-08-01" },
		func(r *ReportRequest) { r.EndDate = "2026-02-30" },
		func(r *ReportRequest) { r.Platform = "web" },
		func(r *ReportRequest) { r.Country = "in" },
	} {
		r := exampleReportRequest()
		mutate(&r)
		if _, _, err := r.dates(); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid request accepted: %+v", r)
		}
	}
}
