package adcashevidence

import (
	"bytes"
	"context"
	"crypto/hmac"
	"net/http"
	"regexp"
	"sort"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/financial"
)

const (
	geographyPath    = "/v1/advertising-cash/geographic-allocations/lookup"
	geographyFinal   = "FINAL_GEOGRAPHIC_REVENUE_ALLOCATION"
	geographyBasis   = "VERIFIED_GEOGRAPHIC_REVENUE"
	geographyMaxBody = 16 << 20
)

var geographyPostal = regexp.MustCompile(`^[0-9]{4,10}$`)

// CashSource identifies a canonical pair of independent cash facts. Amounts
// are positive magnitudes. Adjustments describe settled debits, not estimates,
// receivables or deductions from a future payment.
type CashSource struct {
	RemittanceAuthorityID string `json:"remittance_authority_id"`
	RemittanceReference   string `json:"remittance_reference"`
	BankAuthorityID       string `json:"bank_authority_id"`
	BankMovementReference string `json:"bank_movement_reference"`
	AmountMinor           int64  `json:"amount_minor"`
}

type GeographicLine struct {
	PostalCode  string `json:"postal_code"`
	AmountMinor int64  `json:"amount_minor"`
}

type GeographicClaims struct {
	Scope                 Scope                            `json:"scope"`
	AuthorityID           string                           `json:"authority_id"`
	Reference             string                           `json:"reference"`
	Basis                 string                           `json:"basis"`
	BasisReference        string                           `json:"basis_reference"`
	Currency              string                           `json:"currency"`
	Original              CashSource                       `json:"original"`
	Adjustments           []CashSource                     `json:"adjustments"`
	NetAmountMinor        int64                            `json:"net_amount_minor"`
	Lines                 []GeographicLine                 `json:"lines"`
	FinalizedAt           time.Time                        `json:"finalized_at"`
	Netting               *GeographicNetting               `json:"netting,omitempty"`
	ZeroCashOriginal      *ZeroCashSource                  `json:"zero_cash_original,omitempty"`
	ZeroCashRecoveries    *GeographicZeroCashRecoveries    `json:"zero_cash_recoveries,omitempty"`
	SplitCreditOriginal   *SplitCreditSource               `json:"split_credit_original,omitempty"`
	SplitCreditRecoveries *GeographicSplitCreditRecoveries `json:"split_credit_recoveries,omitempty"`
	SplitCreditDebits     []SplitCreditDebit               `json:"split_credit_debits,omitempty"`
	FeeTax                *GeographicFeeTax                `json:"fee_tax,omitempty"`
}

type GeographicAllocation struct {
	GeographicClaims
	ObservedAt     time.Time
	EvidenceSHA256 string
}

type GeographyReader interface {
	ReadGeographicAllocation(context.Context, Lookup) (GeographicAllocation, error)
}

func (s CashSource) valid() bool {
	return ValidReference(s.RemittanceAuthorityID) && ValidReference(s.RemittanceReference) &&
		ValidReference(s.BankAuthorityID) && ValidReference(s.BankMovementReference) &&
		s.RemittanceAuthorityID != s.BankAuthorityID && s.AmountMinor > 0 && s.AmountMinor <= financial.MaxSafeMinor
}

func (a GeographicAllocation) ValidFor(lookup Lookup) bool {
	publisher, reference, account, accountReference := a.originalIdentifiers()
	if !a.boundedRecoveries() {
		return false
	}
	if !lookup.Valid() || a.Scope != lookup.Scope || a.Reference != lookup.Reference ||
		!ValidReference(a.AuthorityID) || a.Basis != geographyBasis || !ValidReference(a.BasisReference) ||
		!currencyPattern.MatchString(a.Currency) || !a.originalValid() ||
		a.AuthorityID == publisher || a.AuthorityID == account ||
		a.FinalizedAt.IsZero() || a.ObservedAt.IsZero() || a.FinalizedAt.After(a.ObservedAt) ||
		!digestPattern.MatchString(a.EvidenceSHA256) || a.NetAmountMinor < 0 ||
		len(a.Adjustments) > 50 || len(a.Lines) == 0 || len(a.Lines) > 100000 {
		return false
	}
	used := map[[2]string]bool{
		{publisher, reference}:      true,
		{account, accountReference}: true,
	}
	remaining := a.Original.AmountMinor
	if a.SplitCreditOriginal != nil {
		remaining = a.SplitCreditOriginal.CashAmountMinor
	}
	var ok bool
	remaining, ok = a.nettingIncoming(remaining, used)
	if !ok {
		return false
	}
	remaining, ok = a.zeroCashIncoming(remaining, used)
	if !ok || a.ZeroCashOriginal != nil && len(a.Adjustments) != 0 {
		return false
	}
	remaining, ok = a.splitCreditIncoming(remaining, used)
	if !ok {
		return false
	}
	if !a.feeTaxValid(remaining) {
		return false
	}
	if a.SplitCreditOriginal != nil && len(a.Adjustments) != 0 {
		return false
	}
	remaining, ok = a.splitCreditDebits(remaining, used)
	if !ok {
		return false
	}
	for _, debit := range a.Adjustments {
		if !debit.valid() || debit.RemittanceAuthorityID != publisher ||
			debit.BankAuthorityID != account || debit.AmountMinor > remaining {
			return false
		}
		for _, key := range [][2]string{{debit.RemittanceAuthorityID, debit.RemittanceReference}, {debit.BankAuthorityID, debit.BankMovementReference}} {
			if used[key] {
				return false
			}
			used[key] = true
		}
		remaining -= debit.AmountMinor
	}
	remaining, ok = a.nettingOutgoing(remaining, used)
	if !ok {
		return false
	}
	remaining, ok = a.zeroCashOutgoing(remaining, used)
	if !ok {
		return false
	}
	remaining, ok = a.splitCreditOutgoing(remaining, used)
	if !ok {
		return false
	}
	if remaining != a.NetAmountMinor {
		return false
	}
	postals := map[string]bool{}
	for _, line := range a.Lines {
		if !geographyPostal.MatchString(line.PostalCode) || postals[line.PostalCode] ||
			line.AmountMinor < 0 || line.AmountMinor > remaining {
			return false
		}
		postals[line.PostalCode] = true
		remaining -= line.AmountMinor
	}
	return remaining == 0
}

type GeographyClient struct {
	endpoint             endpoint
	client               *http.Client
	remittanceID, bankID string
	slots                chan struct{}
}

// NewGeographyClient validates three independently operated authorities without
// making requests. Only the geographic authority's key is retained by this client.
func NewGeographyClient(geography, remittance, bank AuthorityConfig, development bool) (*GeographyClient, error) {
	configs := []AuthorityConfig{geography, remittance, bank}
	paths := []string{geographyPath, remittancePath, bankMovementPath}
	endpoints := make([]endpoint, 0, 3)
	for i, config := range configs {
		e, err := newEndpoint(config, paths[i], development)
		if err != nil {
			return nil, err
		}
		for _, previous := range endpoints {
			if e.id == previous.id || hmac.Equal(bytes.TrimRight(e.key, "\x00"), bytes.TrimRight(previous.key, "\x00")) ||
				!development && normalizedHost(e.url) == normalizedHost(previous.url) {
				return nil, ErrInvalid
			}
		}
		endpoints = append(endpoints, e)
	}
	return &GeographyClient{endpoint: endpoints[0], client: newHTTPClient(), remittanceID: endpoints[1].id, bankID: endpoints[2].id, slots: make(chan struct{}, 2)}, nil
}

func (c *GeographyClient) CloseIdleConnections() { c.client.CloseIdleConnections() }

func canonicalGeographicClaims(v GeographicClaims) GeographicClaims {
	v.FinalizedAt = v.FinalizedAt.UTC()
	v.Lines = append([]GeographicLine(nil), v.Lines...)
	v.Adjustments = append([]CashSource{}, v.Adjustments...)
	v.Netting = canonicalGeographicNetting(v.Netting)
	v.SplitCreditDebits = canonicalSplitCreditDebits(v.SplitCreditDebits)
	v.FeeTax = canonicalGeographicFeeTax(v.FeeTax)
	if v.ZeroCashOriginal != nil {
		copy := *v.ZeroCashOriginal
		v.ZeroCashOriginal = &copy
	}
	v.ZeroCashRecoveries = canonicalZeroCashRecoveries(v.ZeroCashRecoveries)
	if v.SplitCreditOriginal != nil {
		copy := *v.SplitCreditOriginal
		v.SplitCreditOriginal = &copy
	}
	v.SplitCreditRecoveries = canonicalSplitCreditRecoveries(v.SplitCreditRecoveries)
	sort.Slice(v.Lines, func(i, j int) bool { return v.Lines[i].PostalCode < v.Lines[j].PostalCode })
	sort.Slice(v.Adjustments, func(i, j int) bool {
		return v.Adjustments[i].RemittanceReference < v.Adjustments[j].RemittanceReference
	})
	return v
}

func GeographicFingerprint(claims GeographicClaims) (string, error) {
	return evidenceDigest(geographyFinal, canonicalGeographicClaims(claims))
}

func (a GeographicAllocation) CanonicalClaims() GeographicClaims {
	return canonicalGeographicClaims(a.GeographicClaims)
}

func (c *GeographyClient) ReadGeographicAllocation(ctx context.Context, lookup Lookup) (GeographicAllocation, error) {
	if ctx == nil {
		return GeographicAllocation{}, ErrInvalid
	}
	if c == nil || c.client == nil {
		return GeographicAllocation{}, ErrUnavailable
	}
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-ctx.Done():
		return GeographicAllocation{}, ErrUnavailable
	}
	var reply wireResponse[GeographicClaims]
	window, err := lookupAt(ctx, c.client, c.endpoint, lookup, &reply, geographyMaxBody)
	if err != nil {
		return GeographicAllocation{}, err
	}
	claims := canonicalGeographicClaims(reply.Receipt)
	digest, err := evidenceDigest(geographyFinal, claims)
	result := GeographicAllocation{GeographicClaims: claims, ObservedAt: reply.ObservedAt.UTC(), EvidenceSHA256: digest}
	publisher, _, account, _ := result.originalIdentifiers()
	if err != nil || reply.Status != geographyFinal || claims.AuthorityID != c.endpoint.id ||
		publisher != c.remittanceID || account != c.bankID ||
		!window.contains(reply.ObservedAt) || !result.ValidFor(lookup) {
		return GeographicAllocation{}, ErrUnavailable
	}
	return result, nil
}
