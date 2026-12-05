package advertising

import "math/big"

// ReportPerformance describes a single complete provider estimate. CTR is
// rounded to basis points and estimated eCPM to currency millionths.
type ReportPerformance struct {
	ImpressionCTRBasisPoints string `json:"impression_ctr_basis_points"`
	EstimatedECPMMicros      string `json:"estimated_ecpm_micros"`
}

func (batch ReportBatch) withPerformance() ReportBatch {
	batch.Performance = estimatePerformance(batch.ProviderReport)
	return batch
}

func estimatePerformance(report ProviderReport) *ReportPerformance {
	if !report.Complete || len(report.WarningTypes) != 0 || report.Basis != "GOOGLE_REPORTED_ESTIMATE" || report.RecognizedRevenue {
		return nil
	}
	impressions, clicks, earnings := reportTotal(report.Impressions), reportTotal(report.Clicks), reportTotal(report.EstimatedEarningsMicros)
	if impressions == nil || impressions.Sign() <= 0 || clicks == nil || clicks.Sign() < 0 || earnings == nil {
		return nil
	}
	return &ReportPerformance{
		ImpressionCTRBasisPoints: roundedRatio(clicks, impressions, 10_000),
		EstimatedECPMMicros:      roundedRatio(earnings, impressions, 1_000),
	}
}

func reportTotal(value string) *big.Int {
	// At most 31 daily int64 totals fit in 21 digits plus the optional sign.
	if len(value) > 22 || !decimalPattern.MatchString(value) {
		return nil
	}
	total, _ := new(big.Int).SetString(value, 10)
	return total
}

// roundedRatio rounds half away from zero and retains signed adjustments.
func roundedRatio(numerator, denominator *big.Int, factor int64) string {
	scaled := new(big.Int).Mul(numerator, big.NewInt(factor))
	negative := scaled.Sign() < 0
	scaled.Abs(scaled)
	quotient, remainder := new(big.Int).QuoRem(scaled, denominator, new(big.Int))
	if remainder.Lsh(remainder, 1).Cmp(denominator) >= 0 {
		quotient.Add(quotient, big.NewInt(1))
	}
	if negative {
		quotient.Neg(quotient)
	}
	return quotient.String()
}
