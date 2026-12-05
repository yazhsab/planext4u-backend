//go:build integration

package adminshell

import (
	"strings"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
)

func splitDebitHTTPPublisher(f *cashEvidenceFixture, l adcashevidence.Lookup) (adcashevidence.PublisherAdjustment, error) {
	amount, original := int64(10000), "remit:split-original"
	if l.Reference == "adjust:split-overdraw" {
		amount = 40001
	}
	if l.Reference == "adjust:split-wrong-original" {
		original = "remit:other"
	}
	v := adcashevidence.PublisherAdjustment{Remittance: adcashevidence.Remittance{Scope: l.Scope, AuthorityID: "remittance-reader", Reference: l.Reference, Currency: "INR", AmountMinor: amount, FinalizedAt: f.now.Add(-10 * time.Minute), ObservedAt: f.now}, OriginalRemittanceReference: original}
	h, err := adcashevidence.PublisherAdjustmentFingerprint(v.CanonicalClaims())
	v.EvidenceSHA256 = h
	return v, err
}

func splitDebitHTTPBank(f *cashEvidenceFixture, l adcashevidence.Lookup) (adcashevidence.BankDebit, error) {
	if f.unavailable.Load() {
		return adcashevidence.BankDebit{}, adcashevidence.ErrUnavailable
	}
	ref := "adjust:" + strings.TrimPrefix(l.Reference, "debit:")
	p, err := splitDebitHTTPPublisher(f, adcashevidence.Lookup{Scope: l.Scope, Reference: ref})
	if err != nil {
		return adcashevidence.BankDebit{}, err
	}
	original := "bank:split-original:credit-a"
	if l.Reference == "debit:split-second" {
		original = "bank:split-original:credit-b"
	}
	if l.Reference == "debit:split-bundle" {
		original = "bank:split-original"
	}
	if l.Reference == "debit:split-foreign" {
		original = "bank:other:credit-a"
	}
	v := adcashevidence.BankDebit{BankMovement: adcashevidence.BankMovement{Scope: l.Scope, AuthorityID: "bank-reader", Reference: l.Reference, RemittanceAuthorityID: p.AuthorityID, RemittanceReference: p.Reference, Currency: "INR", AmountMinor: p.AmountMinor, SettledAt: f.now.Add(-5 * time.Minute), ObservedAt: f.now}, OriginalBankMovementReference: original}
	if l.Reference == "debit:split-mismatch" {
		v.AmountMinor--
	}
	h, err := adcashevidence.BankDebitFingerprint(v.CanonicalClaims())
	v.EvidenceSHA256 = h
	return v, err
}
