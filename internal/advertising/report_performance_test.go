package advertising

import (
	"strings"
	"testing"
)

func TestReportPerformanceUsesExactScopedEstimateTotals(t *testing.T) {
	for _, test := range []struct {
		name, impressions, clicks, earnings string
		want                                ReportPerformance
	}{
		{"period totals", "500010", "10000", "99999000000", ReportPerformance{"200", "199994000"}},
		{"exact CTR half point", "20000", "1", "0", ReportPerformance{"1", "0"}},
		{"signed eCPM half millionth", "2000", "1", "-1", ReportPerformance{"5", "-1"}},
		{"large exact totals", "1", "285924533142498050017", "285924533142498050017",
			ReportPerformance{"2859245331424980500170000", "285924533142498050017000"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			batch := ReportBatch{ProviderReport: ProviderReport{
				Basis: "GOOGLE_REPORTED_ESTIMATE", Complete: true, Impressions: test.impressions,
				Clicks: test.clicks, EstimatedEarningsMicros: test.earnings,
			}}
			got := batch.withPerformance()
			if got.Performance == nil || *got.Performance != test.want || got.RecognizedRevenue {
				t.Fatalf("performance %+v, wanted %+v", got.Performance, test.want)
			}
		})
	}
}

func TestReportPerformanceRequiresCompleteProviderEvidenceAndImpressions(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*ProviderReport)
	}{
		{"no impressions", func(r *ProviderReport) { r.Impressions = "0" }},
		{"warning", func(r *ProviderReport) { r.WarningTypes = []string{"DATA_DELAYED"} }},
		{"incomplete", func(r *ProviderReport) { r.Complete = false }},
		{"other basis", func(r *ProviderReport) { r.Basis = "UNVERIFIED_SDK_DIAGNOSTIC" }},
		{"recognized money", func(r *ProviderReport) { r.RecognizedRevenue = true }},
		{"negative clicks", func(r *ProviderReport) { r.Clicks = "-1" }},
		{"invalid amount", func(r *ProviderReport) { r.EstimatedEarningsMicros = "1e5" }},
		{"unbounded count", func(r *ProviderReport) { r.Clicks = strings.Repeat("9", 1000) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := ProviderReport{Basis: "GOOGLE_REPORTED_ESTIMATE", Complete: true,
				Impressions: "100", Clicks: "1", EstimatedEarningsMicros: "200000"}
			test.change(&r)
			batch := ReportBatch{ProviderReport: r, Performance: &ReportPerformance{"999", "999"}}
			if derived := batch.withPerformance().Performance; derived != nil {
				t.Fatalf("invalid evidence produced performance: %+v", derived)
			}
		})
	}
}
