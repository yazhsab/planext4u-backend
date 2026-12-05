package adcashevidence

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/financial"
)

type feeTaxVectors struct {
	Statement       FeeTaxStatementClaims    `json:"statement"`
	StatementSHA    string                   `json:"statement_sha256"`
	Confirmation    FeeTaxConfirmationClaims `json:"confirmation"`
	ConfirmationSHA string                   `json:"confirmation_sha256"`
}

func feeTaxVector(t *testing.T) feeTaxVectors {
	t.Helper()
	raw, err := os.ReadFile("testdata/fee_tax_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v feeTaxVectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func feeTaxEvidence(t *testing.T) (FeeTaxBreakdown, Lookup, Lookup) {
	t.Helper()
	v := feeTaxVector(t)
	p, a := Lookup{v.Statement.Scope, v.Statement.Reference}, Lookup{v.Confirmation.Scope, v.Confirmation.Reference}
	return FeeTaxBreakdown{FeeTaxStatement{v.Statement, time.Now(), v.StatementSHA}, FeeTaxConfirmation{v.Confirmation, time.Now(), v.ConfirmationSHA}}, p, a
}

func TestFeeTaxIndependentVectorsPreserveCashTaxTreatmentsAndExactEvidence(t *testing.T) {
	v, p, a := feeTaxEvidence(t)
	if !v.ValidFor(p, a) {
		t.Fatal("independent complete fee/tax evidence refused")
	}
	totals, err := v.Statement.Totals()
	if err != nil || totals != (FeeTaxTotals{GrossAmountMinor: 556360, CashAmountMinor: 500000, RecoveredCorrectionsMinor: 50000, FeeExpenseMinor: 2000, TaxExpenseMinor: 360, TaxReceivableMinor: 4000, NetAfterExpenseMinor: 554000}) {
		t.Fatal("cash, costs, receivable and recovered corrections were conflated", totals, err)
	}
	if totals.GrossAmountMinor != totals.CashAmountMinor+totals.RecoveredCorrectionsMinor+totals.FeeExpenseMinor+totals.TaxExpenseMinor+totals.TaxReceivableMinor {
		t.Fatal("gross settlement does not conserve every paise")
	}
	pHash, err := FeeTaxStatementFingerprint(v.Statement.FeeTaxStatementClaims)
	if err != nil || pHash != v.Statement.EvidenceSHA256 {
		t.Fatal("Python publisher vector disagrees", pHash, err)
	}
	aHash, err := FeeTaxConfirmationFingerprint(v.Confirmation.FeeTaxConfirmationClaims)
	if err != nil || aHash != v.Confirmation.EvidenceSHA256 {
		t.Fatal("Python confirmation vector disagrees", aHash, err)
	}
	copy := v.Statement.CanonicalClaims()
	copy.Charges[0], copy.Charges[2] = copy.Charges[2], copy.Charges[0]
	copy.FinalizedAt = copy.FinalizedAt.In(time.FixedZone("IST", 19800))
	copy.Original.PublisherFinalizedAt = copy.Original.PublisherFinalizedAt.In(time.FixedZone("IST", 19800))
	copy.Original.AccountFinalizedAt = copy.Original.AccountFinalizedAt.In(time.FixedZone("IST", 19800))
	for i := range copy.Charges {
		copy.Charges[i].AssessedAt = copy.Charges[i].AssessedAt.In(time.FixedZone("IST", 19800))
	}
	h, err := FeeTaxStatementFingerprint(copy)
	if err != nil || h != pHash {
		t.Fatal("India timezone or source ordering changed canonical evidence", h, err)
	}
	copy.Charges[0].DocumentReference = "changed-tax-document"
	if v.Statement.Charges[2].DocumentReference == copy.Charges[0].DocumentReference {
		t.Fatal("canonical slice leaked retained evidence")
	}
	h, err = FeeTaxStatementFingerprint(copy)
	if err != nil || h == pHash {
		t.Fatal("changed document did not change complete evidence")
	}
	confirm := v.Confirmation.CanonicalClaims()
	confirm.ConfirmedAt = confirm.ConfirmedAt.In(time.FixedZone("IST", 19800))
	if h, err := FeeTaxConfirmationFingerprint(confirm); err != nil || h != aHash {
		t.Fatal("confirmation timezone changed evidence", h, err)
	}
	confirm.AccountingPolicyReference = "different-approved-accounting-policy"
	if h, err := FeeTaxConfirmationFingerprint(confirm); err != nil || h == aHash {
		t.Fatal("accounting treatment policy lost its signed identity", h, err)
	}
	changed := v.Statement
	changed.GrossAmountMinor++
	if changed.ValidFor(p) {
		t.Fatal("changed claims reused the original signature fingerprint")
	}
}

func TestFeeTaxClaimsRequireCompleteConservedClassifiedEvidence(t *testing.T) {
	base, _, _ := feeTaxEvidence(t)
	tests := map[string]func(*FeeTaxStatementClaims){
		"foreign market":                     func(v *FeeTaxStatementClaims) { v.Scope.CountryCode = "SG" },
		"foreign currency":                   func(v *FeeTaxStatementClaims) { v.Currency = "USD" },
		"wrong issuing authority":            func(v *FeeTaxStatementClaims) { v.AuthorityID = "other-publisher" },
		"unsafe gross":                       func(v *FeeTaxStatementClaims) { v.GrossAmountMinor = financial.MaxSafeMinor + 1 },
		"integer overflow":                   func(v *FeeTaxStatementClaims) { v.GrossAmountMinor = math.MinInt64 },
		"gross below cash basis":             func(v *FeeTaxStatementClaims) { v.GrossAmountMinor = v.Original.AccountingAmountMinor - 1 },
		"omitted complete array":             func(v *FeeTaxStatementClaims) { v.Charges = nil },
		"empty unexplained charges":          func(v *FeeTaxStatementClaims) { v.Charges = []FeeTaxCharge{} },
		"unexplained paise":                  func(v *FeeTaxStatementClaims) { v.Charges[0].AmountMinor-- },
		"too many paise":                     func(v *FeeTaxStatementClaims) { v.Charges[0].AmountMinor++ },
		"zero charge":                        func(v *FeeTaxStatementClaims) { v.Charges[0].AmountMinor = 0 },
		"negative charge":                    func(v *FeeTaxStatementClaims) { v.Charges[0].AmountMinor = -1 },
		"overflow charge":                    func(v *FeeTaxStatementClaims) { v.Charges[0].AmountMinor = math.MaxInt64 },
		"duplicate line":                     func(v *FeeTaxStatementClaims) { v.Charges[1].Reference = v.Charges[0].Reference },
		"unknown cost kind":                  func(v *FeeTaxStatementClaims) { v.Charges[0].Kind = "BANK_DEBIT" },
		"fee cannot be a tax asset":          func(v *FeeTaxStatementClaims) { v.Charges[0].Treatment = "RECOVERABLE_ASSET" },
		"fee cannot assert tax jurisdiction": func(v *FeeTaxStatementClaims) { v.Charges[0].TaxJurisdiction = "IN" },
		"unknown tax treatment":              func(v *FeeTaxStatementClaims) { v.Charges[1].Treatment = "ASSUME_CREDIT" },
		"missing tax jurisdiction":           func(v *FeeTaxStatementClaims) { v.Charges[1].TaxJurisdiction = "" },
		"unresolved tax document":            func(v *FeeTaxStatementClaims) { v.Charges[1].DocumentReference = "" },
		"missing effective date":             func(v *FeeTaxStatementClaims) { v.Charges[1].AssessedAt = time.Time{} },
		"future charge":                      func(v *FeeTaxStatementClaims) { v.Charges[1].AssessedAt = v.FinalizedAt.Add(time.Nanosecond) },
		"pre-epoch charge":                   func(v *FeeTaxStatementClaims) { v.Charges[1].AssessedAt = time.Unix(0, 0) },
		"unfinalized":                        func(v *FeeTaxStatementClaims) { v.FinalizedAt = time.Time{} },
		"statement predates original": func(v *FeeTaxStatementClaims) {
			v.FinalizedAt = v.Original.PublisherFinalizedAt.Add(-time.Nanosecond)
		},
		"unsafe accounting basis": func(v *FeeTaxStatementClaims) { v.Original.AccountingAmountMinor = financial.MaxSafeMinor + 1 },
		"cash exceeds accounting": func(v *FeeTaxStatementClaims) { v.Original.CashAmountMinor = v.Original.AccountingAmountMinor + 1 },
		"source hash missing":     func(v *FeeTaxStatementClaims) { v.Original.AccountEvidenceSHA256 = "" },
		"same source authority":   func(v *FeeTaxStatementClaims) { v.Original.AccountAuthorityID = v.Original.PublisherAuthorityID },
		"missing original time":   func(v *FeeTaxStatementClaims) { v.Original.AccountFinalizedAt = time.Time{} },
		"too many charges":        func(v *FeeTaxStatementClaims) { v.Charges = make([]FeeTaxCharge, feeTaxMaxCharges+1) },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			v := base.Statement.CanonicalClaims()
			mutate(&v)
			if _, err := v.Totals(); !errors.Is(err, ErrInvalid) {
				t.Fatal("invalid fee/tax statement accepted", err)
			}
		})
	}
	for _, mutate := range []func(*FeeTaxStatement){
		func(v *FeeTaxStatement) { v.ObservedAt = time.Time{} },
		func(v *FeeTaxStatement) { v.ObservedAt = v.FinalizedAt.Add(-time.Nanosecond) },
		func(v *FeeTaxStatement) { v.Reference = "other" },
		func(v *FeeTaxStatement) { v.EvidenceSHA256 = strings.Repeat("f", 64) },
		func(v *FeeTaxStatement) { v.Original.AccountFinalizedAt = v.ObservedAt.Add(time.Nanosecond) },
	} {
		v := base.Statement
		mutate(&v)
		if v.ValidFor(Lookup{base.Statement.Scope, base.Statement.Reference}) {
			t.Fatal("unverifiable observation or changed evidence accepted")
		}
	}
}

func TestFeeTaxSourceKindsAndExplicitZeroCostsStayDistinct(t *testing.T) {
	base, _, _ := feeTaxEvidence(t)
	for _, kind := range []string{"CASH_RECEIPT", "NETTED_DEPOSIT", "ZERO_CASH_SETTLEMENT", "SPLIT_CREDIT_SETTLEMENT"} {
		t.Run(kind, func(t *testing.T) {
			v := base.Statement.CanonicalClaims()
			v.Original.Kind = kind
			switch kind {
			case "CASH_RECEIPT":
				v.Original.AccountingAmountMinor = v.Original.CashAmountMinor
			case "ZERO_CASH_SETTLEMENT":
				v.Original.CashAmountMinor = 0
				v.Original.CreditCount = 0
			case "SPLIT_CREDIT_SETTLEMENT":
				v.Original.CreditCount = 2
			}
			v.GrossAmountMinor = v.Original.AccountingAmountMinor + 6360
			if _, err := v.Totals(); err != nil {
				t.Fatal("complete supported original refused", kind, err)
			}
			v.Charges = []FeeTaxCharge{}
			v.GrossAmountMinor = v.Original.AccountingAmountMinor
			if totals, err := v.Totals(); err != nil || totals.FeeExpenseMinor != 0 || totals.TaxExpenseMinor != 0 || totals.TaxReceivableMinor != 0 || totals.CashAmountMinor != v.Original.CashAmountMinor {
				t.Fatal("explicit complete zero-cost statement changed cash", totals, err)
			}
			v.Charges = nil
			if _, err := v.Totals(); !errors.Is(err, ErrInvalid) {
				t.Fatal("absent costs were treated as verified zero")
			}
		})
	}
	for name, mutate := range map[string]func(*FeeTaxSource){
		"unknown source": func(v *FeeTaxSource) { v.Kind = "ESTIMATE" },
		"cash has multiple credits": func(v *FeeTaxSource) {
			v.Kind = "CASH_RECEIPT"
			v.AccountingAmountMinor = v.CashAmountMinor
			v.CreditCount = 2
		},
		"netted without recovery":       func(v *FeeTaxSource) { v.AccountingAmountMinor = v.CashAmountMinor },
		"zero invents cash":             func(v *FeeTaxSource) { v.Kind = "ZERO_CASH_SETTLEMENT"; v.CreditCount = 0 },
		"split lacks inventory":         func(v *FeeTaxSource) { v.Kind = "SPLIT_CREDIT_SETTLEMENT"; v.CreditCount = 1 },
		"split exceeds inventory bound": func(v *FeeTaxSource) { v.Kind = "SPLIT_CREDIT_SETTLEMENT"; v.CreditCount = 51 },
	} {
		t.Run(name, func(t *testing.T) {
			v := base.Statement.Original
			mutate(&v)
			if v.valid() {
				t.Fatal("unsupported original shape accepted")
			}
		})
	}
}

func TestFeeTaxSafeBoundaryAndChangedTreatmentCannotCreateCashOrReuseApproval(t *testing.T) {
	v, p, a := feeTaxEvidence(t)
	changed := v.Statement.CanonicalClaims()
	changed.Charges[2].Treatment = "EXPENSE"
	totals, err := changed.Totals()
	if err != nil || totals.CashAmountMinor != 500000 || totals.TaxReceivableMinor != 0 || totals.NetAfterExpenseMinor != 550000 {
		t.Fatal("tax reclassification changed bank cash or failed to change accounting components", totals, err)
	}
	v.Statement.FeeTaxStatementClaims = changed
	v.Statement.EvidenceSHA256, _ = FeeTaxStatementFingerprint(changed)
	if v.ValidFor(p, a) {
		t.Fatal("same gross and cash reused approval for a different tax treatment")
	}
	boundary := changed
	boundary.Original.Kind = "CASH_RECEIPT"
	boundary.Original.CashAmountMinor = financial.MaxSafeMinor - 6360
	boundary.Original.AccountingAmountMinor = boundary.Original.CashAmountMinor
	boundary.GrossAmountMinor = financial.MaxSafeMinor
	if totals, err := boundary.Totals(); err != nil || totals.GrossAmountMinor != financial.MaxSafeMinor || totals.NetAfterExpenseMinor != boundary.Original.CashAmountMinor {
		t.Fatal("exact integer accounting boundary lost precision", totals, err)
	}
	boundary.GrossAmountMinor++
	if _, err := boundary.Totals(); !errors.Is(err, ErrInvalid) {
		t.Fatal("unsafe additional paise accepted", err)
	}
}

func TestFeeTaxConfirmationBindsCompleteStatementAndExplicitPolicy(t *testing.T) {
	base, p, a := feeTaxEvidence(t)
	for name, mutate := range map[string]func(*FeeTaxBreakdown){
		"missing policy":                  func(v *FeeTaxBreakdown) { v.Confirmation.AccountingPolicyReference = "" },
		"unsupported recognition basis":   func(v *FeeTaxBreakdown) { v.Confirmation.RecognitionBasis = "ACCRUAL_WITHOUT_CASH" },
		"foreign tenant":                  func(v *FeeTaxBreakdown) { v.Confirmation.Scope.TenantID = "other" },
		"different statement":             func(v *FeeTaxBreakdown) { v.Confirmation.StatementReference = "other" },
		"changed classification hash":     func(v *FeeTaxBreakdown) { v.Confirmation.StatementEvidenceSHA256 = strings.Repeat("f", 64) },
		"not independent":                 func(v *FeeTaxBreakdown) { v.Confirmation.AuthorityID = v.Statement.AuthorityID },
		"different account authority":     func(v *FeeTaxBreakdown) { v.Confirmation.AuthorityID = "other-account" },
		"foreign currency":                func(v *FeeTaxBreakdown) { v.Confirmation.Currency = "USD" },
		"unconfirmed":                     func(v *FeeTaxBreakdown) { v.Confirmation.ConfirmedAt = time.Time{} },
		"one nanosecond before statement": func(v *FeeTaxBreakdown) { v.Confirmation.ConfirmedAt = v.Statement.FinalizedAt.Add(-time.Nanosecond) },
		"bank facts not yet final": func(v *FeeTaxBreakdown) {
			v.Statement.Original.AccountFinalizedAt = v.Confirmation.ConfirmedAt.Add(time.Nanosecond)
		},
	} {
		t.Run(name, func(t *testing.T) {
			v := base
			v.Statement.FeeTaxStatementClaims = base.Statement.CanonicalClaims()
			mutate(&v)
			v.Statement.EvidenceSHA256, _ = FeeTaxStatementFingerprint(v.Statement.FeeTaxStatementClaims)
			if name == "bank facts not yet final" {
				v.Confirmation.StatementEvidenceSHA256 = v.Statement.EvidenceSHA256
			}
			v.Confirmation.EvidenceSHA256, _ = FeeTaxConfirmationFingerprint(v.Confirmation.FeeTaxConfirmationClaims)
			if v.ValidFor(p, a) {
				t.Fatal("unrelated or unapproved accounting evidence accepted")
			}
		})
	}
	changed := base.Confirmation
	changed.EvidenceSHA256 = strings.Repeat("f", 64)
	if changed.ValidFor(a) {
		t.Fatal("unsigned confirmation substitution accepted")
	}
}

func TestFeeTaxSignedReadersPreserveIndependentEvidenceAndCanonicalOrder(t *testing.T) {
	vectors := feeTaxVector(t)
	var pubCalls, accountCalls atomic.Int32
	publisher := checkedHandler(t, testRemittance, feeTaxStatementPath, func(w http.ResponseWriter, _ *http.Request, r wireRequest, proof string) {
		v := vectors.Statement
		v.Charges = append([]FeeTaxCharge{}, v.Charges...)
		if r.Reference != v.Reference {
			t.Error("unexpected statement reference")
		}
		if pubCalls.Add(1) == 2 {
			v.Charges[0], v.Charges[2] = v.Charges[2], v.Charges[0]
			v.FinalizedAt = v.FinalizedAt.In(time.FixedZone("IST", 19800))
			for i := range v.Charges {
				v.Charges[i].AssessedAt = v.Charges[i].AssessedAt.In(time.FixedZone("IST", 19800))
			}
		}
		signedReply(w, testRemittance.Key, proof, 200, marshal(wireResponse[FeeTaxStatementClaims]{feeTaxStatementFinal, time.Now(), v}))
	})
	account := checkedHandler(t, testBank, feeTaxConfirmationPath, func(w http.ResponseWriter, _ *http.Request, r wireRequest, proof string) {
		v := vectors.Confirmation
		if r.Reference != v.Reference {
			t.Error("unexpected confirmation reference")
		}
		if accountCalls.Add(1) == 2 {
			v.ConfirmedAt = v.ConfirmedAt.In(time.FixedZone("IST", 19800))
		}
		signedReply(w, testBank.Key, proof, 200, marshal(wireResponse[FeeTaxConfirmationClaims]{feeTaxConfirmationFinal, time.Now(), v}))
	})
	c := newTestClient(t, publisher, account)
	p, a := Lookup{testScope, vectors.Statement.Reference}, Lookup{testScope, vectors.Confirmation.Reference}
	if pubCalls.Load() != 0 || accountCalls.Load() != 0 {
		t.Fatal("construction contacted financial sources")
	}
	for i := 0; i < 2; i++ {
		v, err := c.ReadFeeTaxBreakdown(t.Context(), p, a)
		if err != nil || !v.ValidFor(p, a) || v.Statement.EvidenceSHA256 != vectors.StatementSHA || v.Confirmation.EvidenceSHA256 != vectors.ConfirmationSHA {
			t.Fatal("signed fee/tax evidence changed or failed independent binding", v, err)
		}
	}
	if pubCalls.Load() != 2 || accountCalls.Load() != 2 {
		t.Fatal("unexpected source lookup count")
	}
	var none *Client
	if _, err := none.ReadFeeTaxBreakdown(t.Context(), p, a); !errors.Is(err, ErrUnavailable) {
		t.Fatal("nil client accepted evidence", err)
	}
	if _, err := c.ReadFeeTaxBreakdown(nil, p, a); !errors.Is(err, ErrInvalid) {
		t.Fatal("nil context accepted")
	}
	foreign := p
	foreign.Scope.CountryCode = "SG"
	if _, err := c.ReadFeeTaxBreakdown(t.Context(), foreign, a); !errors.Is(err, ErrInvalid) {
		t.Fatal("foreign lookup reached sources")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.ReadFeeTaxStatement(ctx, p); !errors.Is(err, ErrUnavailable) {
		t.Fatal("cancelled source lookup continued", err)
	}
}

func TestFeeTaxTransportRejectsUnverifiableOrUnsupportedReplies(t *testing.T) {
	for _, side := range []string{"publisher", "account"} {
		for _, kind := range []string{"wrong signature", "duplicate proof", "unknown field", "oversized body", "wrong status", "stale observation", "foreign scope"} {
			t.Run(side+"/"+kind, func(t *testing.T) {
				v := feeTaxVector(t)
				handler := func(authority AuthorityConfig, path string, isPublisher bool) http.Handler {
					return checkedHandler(t, authority, path, func(w http.ResponseWriter, _ *http.Request, _ wireRequest, proof string) {
						bad := (side == "publisher") == isPublisher
						status := feeTaxConfirmationFinal
						var receipt any = v.Confirmation
						if isPublisher {
							status = feeTaxStatementFinal
							receipt = v.Statement
						}
						observed := time.Now()
						if bad && kind == "wrong status" {
							status = bankCredit
						}
						if bad && kind == "stale observation" {
							observed = observed.Add(-time.Minute)
						}
						if bad && kind == "foreign scope" {
							if isPublisher {
								x := v.Statement
								x.Scope.PublisherID = "other"
								receipt = x
							} else {
								x := v.Confirmation
								x.Scope.SettlementAccountID = "other"
								receipt = x
							}
						}
						raw := marshal(map[string]any{"status": status, "observed_at": observed, "receipt": receipt})
						if bad && kind == "unknown field" {
							raw = []byte(strings.Replace(string(raw), `"receipt":{`, `"receipt":{"amount_minor":500000,`, 1))
						}
						if bad && kind == "oversized body" {
							raw = append(raw, []byte(strings.Repeat(" ", feeTaxMaxBody))...)
						}
						if bad && (kind == "wrong signature" || kind == "duplicate proof") {
							w.Header().Set("Content-Type", "application/json")
							signature := responseProof(authority.Key, proof, 200, raw)
							if kind == "wrong signature" {
								signature = strings.Repeat("0", 64)
							}
							w.Header().Add(signatureHeader, signature)
							if kind == "duplicate proof" {
								w.Header().Add(signatureHeader, signature)
							}
							w.WriteHeader(200)
							_, _ = w.Write(raw)
							return
						}
						signedReply(w, authority.Key, proof, 200, raw)
					})
				}
				c := newTestClient(t, handler(testRemittance, feeTaxStatementPath, true), handler(testBank, feeTaxConfirmationPath, false))
				if _, err := c.ReadFeeTaxBreakdown(t.Context(), Lookup{testScope, v.Statement.Reference}, Lookup{testScope, v.Confirmation.Reference}); !errors.Is(err, ErrUnavailable) {
					t.Fatal("unverifiable fee/tax evidence accepted", err)
				}
			})
		}
	}
}
