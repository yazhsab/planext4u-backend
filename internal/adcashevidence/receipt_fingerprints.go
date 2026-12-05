package adcashevidence

// RemittanceFingerprint rebuilds the existing FINAL wire fingerprint from its
// complete claims. It does not authenticate a receipt. Callers comparing an
// accepted receipt must retain its original digest and full source timestamp.
func RemittanceFingerprint(r Remittance) (string, error) {
	return evidenceDigest(remittanceFinal, remittanceClaims{
		commonClaims: commonClaims{Scope: r.Scope, AuthorityID: r.AuthorityID, Reference: r.Reference, Currency: r.Currency, AmountMinor: r.AmountMinor},
		FinalizedAt:  r.FinalizedAt.UTC(),
	})
}

// BankMovementFingerprint preserves the SETTLED_CREDIT namespace and original
// claim order. Observation time and transport nonces are not source claims.
func BankMovementFingerprint(r BankMovement) (string, error) {
	return evidenceDigest(bankCredit, bankMovementClaims{
		commonClaims:          commonClaims{Scope: r.Scope, AuthorityID: r.AuthorityID, Reference: r.Reference, Currency: r.Currency, AmountMinor: r.AmountMinor},
		RemittanceAuthorityID: r.RemittanceAuthorityID,
		RemittanceReference:   r.RemittanceReference,
		SettledAt:             r.SettledAt.UTC(),
	})
}
