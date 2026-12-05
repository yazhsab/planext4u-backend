// Package advertising keeps advertising scenarios, client diagnostics and
// provider-reported estimates separate from collected platform revenue.
package advertising

import (
	"errors"
	"math/big"
	"regexp"
)

var ErrInvalid = errors.New("invalid advertising request")

var currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)

// ScenarioInput describes two independent CPM and CPC scenarios. AdEvents is
// reported for context; the CTR denominator is always Impressions.
type ScenarioInput struct {
	Impressions    int64  `json:"impressions"`
	AdEvents       int64  `json:"ad_events"`
	CTRBasisPoints int64  `json:"ctr_basis_points"`
	ECPMMicros     int64  `json:"ecpm_micros"`
	CPCMicros      int64  `json:"cpc_micros"`
	Currency       string `json:"currency"`
}

type Scenario struct {
	ProjectedClicks            int64  `json:"projected_clicks"`
	ImpressionProjectionMicros string `json:"impression_projection_micros"`
	ClickProjectionMicros      string `json:"click_projection_micros"`
	CombinedProjectionMicros   string `json:"combined_projection_micros"`
	Currency                   string `json:"currency"`
	Basis                      string `json:"basis"`
	RecognizedRevenue          bool   `json:"recognized_revenue"`
}

// Project implements PRD TC-ADS-001 without binary floating point or int64
// multiplication overflow. Monetary results are decimal strings in millionths
// of the currency unit. They never authorize wallet credit or a payout.
func Project(in ScenarioInput) (Scenario, error) {
	if in.Impressions < 0 || in.AdEvents < 0 || in.CTRBasisPoints < 0 || in.CTRBasisPoints > 10_000 || in.ECPMMicros < 0 || in.CPCMicros < 0 || !currencyPattern.MatchString(in.Currency) {
		return Scenario{}, ErrInvalid
	}
	clicks := new(big.Int).Mul(big.NewInt(in.Impressions), big.NewInt(in.CTRBasisPoints))
	clicks.Quo(clicks, big.NewInt(10_000))
	impressions := new(big.Int).Mul(big.NewInt(in.Impressions), big.NewInt(in.ECPMMicros))
	// Nonnegative micros round to nearest, with exact halves rounded up.
	impressions.Add(impressions, big.NewInt(500)).Quo(impressions, big.NewInt(1_000))
	clickValue := new(big.Int).Mul(clicks, big.NewInt(in.CPCMicros))
	combined := new(big.Int).Add(impressions, clickValue)
	return Scenario{
		ProjectedClicks: clicks.Int64(), ImpressionProjectionMicros: impressions.String(),
		ClickProjectionMicros: clickValue.String(), CombinedProjectionMicros: combined.String(),
		Currency: in.Currency, Basis: "INDEPENDENT_CPM_AND_CPC_SCENARIO", RecognizedRevenue: false,
	}, nil
}
