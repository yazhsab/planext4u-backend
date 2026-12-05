package adcashevidence

import "context"

const (
	publisherAdjustmentPath  = "/v1/advertising-cash/publisher-adjustments/lookup"
	bankDebitPath            = "/v1/advertising-cash/bank-debits/lookup"
	publisherAdjustmentFinal = "FINAL_NEGATIVE_ADJUSTMENT"
	bankDebitSettled         = "SETTLED_DEBIT"
)

// PublisherAdjustment records a finalized negative publisher cash adjustment.
// AmountMinor is its positive magnitude.
type PublisherAdjustment struct {
	Remittance
	OriginalRemittanceReference string
}

func (r PublisherAdjustment) ValidFor(lookup Lookup) bool {
	return ValidReference(r.OriginalRemittanceReference) && r.OriginalRemittanceReference != r.Reference &&
		r.Remittance.ValidFor(lookup)
}

// BankDebit records an independently settled debit. RemittanceAuthorityID and
// RemittanceReference identify the publisher adjustment. AmountMinor is the
// positive debit magnitude.
type BankDebit struct {
	BankMovement
	OriginalBankMovementReference string
}

func (r BankDebit) ValidFor(lookup Lookup) bool {
	return ValidReference(r.OriginalBankMovementReference) && r.OriginalBankMovementReference != r.Reference &&
		r.BankMovement.ValidFor(lookup)
}

// AdjustmentReader supplies authenticated evidence from each source. The
// caller correlates the two adjustments with the same original cash receipt.
type AdjustmentReader interface {
	ReadPublisherAdjustment(context.Context, Lookup) (PublisherAdjustment, error)
	ReadBankDebit(context.Context, Lookup) (BankDebit, error)
}

var _ AdjustmentReader = (*Client)(nil)

type publisherAdjustmentClaims struct {
	remittanceClaims
	OriginalRemittanceReference string `json:"original_remittance_reference"`
}

type bankDebitClaims struct {
	bankMovementClaims
	OriginalBankMovementReference string `json:"original_bank_movement_reference"`
}

// Exported aliases retain the original fixed-order wire and digest format.
type PublisherAdjustmentClaims = publisherAdjustmentClaims
type BankDebitClaims = bankDebitClaims

func (r PublisherAdjustment) CanonicalClaims() PublisherAdjustmentClaims {
	return publisherAdjustmentClaims{remittanceClaims: remittanceClaims{commonClaims: commonClaims{Scope: r.Scope, AuthorityID: r.AuthorityID, Reference: r.Reference, Currency: r.Currency, AmountMinor: r.AmountMinor}, FinalizedAt: r.FinalizedAt.UTC()}, OriginalRemittanceReference: r.OriginalRemittanceReference}
}
func (r BankDebit) CanonicalClaims() BankDebitClaims {
	return bankDebitClaims{bankMovementClaims: bankMovementClaims{commonClaims: commonClaims{Scope: r.Scope, AuthorityID: r.AuthorityID, Reference: r.Reference, Currency: r.Currency, AmountMinor: r.AmountMinor}, RemittanceAuthorityID: r.RemittanceAuthorityID, RemittanceReference: r.RemittanceReference, SettledAt: r.SettledAt.UTC()}, OriginalBankMovementReference: r.OriginalBankMovementReference}
}
func PublisherAdjustmentFingerprint(claims PublisherAdjustmentClaims) (string, error) {
	claims.FinalizedAt = claims.FinalizedAt.UTC()
	return evidenceDigest(publisherAdjustmentFinal, claims)
}
func BankDebitFingerprint(claims BankDebitClaims) (string, error) {
	claims.SettledAt = claims.SettledAt.UTC()
	return evidenceDigest(bankDebitSettled, claims)
}

// A copy keeps each request bound to its dedicated path while concurrent
// readers continue using the configured remittance and bank movement paths.
func (e endpoint) withPath(path string) endpoint {
	u := *e.url
	u.Path = path
	e.url = &u
	return e
}

func (c *Client) ReadPublisherAdjustment(ctx context.Context, lookup Lookup) (PublisherAdjustment, error) {
	var reply wireResponse[publisherAdjustmentClaims]
	window, err := c.lookup(ctx, c.remittance.withPath(publisherAdjustmentPath), lookup, &reply)
	if err != nil {
		return PublisherAdjustment{}, err
	}
	claims := reply.Receipt
	claims.FinalizedAt = claims.FinalizedAt.UTC()
	digest, err := evidenceDigest(publisherAdjustmentFinal, claims)
	result := PublisherAdjustment{
		Remittance: Remittance{
			Scope: claims.Scope, AuthorityID: claims.AuthorityID, Reference: claims.Reference,
			Currency: claims.Currency, AmountMinor: claims.AmountMinor, FinalizedAt: claims.FinalizedAt,
			ObservedAt: reply.ObservedAt.UTC(), EvidenceSHA256: digest,
		},
		OriginalRemittanceReference: claims.OriginalRemittanceReference,
	}
	if err != nil || reply.Status != publisherAdjustmentFinal || !window.contains(reply.ObservedAt) ||
		result.AuthorityID != c.remittance.id || !result.ValidFor(lookup) {
		return PublisherAdjustment{}, ErrUnavailable
	}
	return result, nil
}

func (c *Client) ReadBankDebit(ctx context.Context, lookup Lookup) (BankDebit, error) {
	var reply wireResponse[bankDebitClaims]
	window, err := c.lookup(ctx, c.bankMovement.withPath(bankDebitPath), lookup, &reply)
	if err != nil {
		return BankDebit{}, err
	}
	claims := reply.Receipt
	claims.SettledAt = claims.SettledAt.UTC()
	digest, err := evidenceDigest(bankDebitSettled, claims)
	result := BankDebit{
		BankMovement: BankMovement{
			Scope: claims.Scope, AuthorityID: claims.AuthorityID, Reference: claims.Reference,
			RemittanceAuthorityID: claims.RemittanceAuthorityID, RemittanceReference: claims.RemittanceReference,
			Currency: claims.Currency, AmountMinor: claims.AmountMinor, SettledAt: claims.SettledAt,
			ObservedAt: reply.ObservedAt.UTC(), EvidenceSHA256: digest,
		},
		OriginalBankMovementReference: claims.OriginalBankMovementReference,
	}
	if err != nil || reply.Status != bankDebitSettled || !window.contains(reply.ObservedAt) ||
		result.AuthorityID != c.bankMovement.id || result.RemittanceAuthorityID != c.remittance.id ||
		!result.ValidFor(lookup) {
		return BankDebit{}, ErrUnavailable
	}
	return result, nil
}
