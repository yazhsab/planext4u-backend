//go:build integration

package franchisepayout

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
	"github.com/yazhsab/planext4u-backend/internal/adgeography"
	"github.com/yazhsab/planext4u-backend/internal/adreconciliation"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/franchise"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

func TestPostgresAdvertisingPayoutRecoveryAndCorrectedEarningsDebt(t *testing.T) {
	testAdvertisingPayoutRecovery(t, "BANK_DEBIT")
}

func TestPostgresNettedAdvertisingPayoutRecoveryAndCorrectedEarningsDebt(t *testing.T) {
	testAdvertisingPayoutRecovery(t, "NET_DEPOSIT")
}

func TestPostgresZeroCashAdvertisingPayoutRecoveryAndCorrectedEarningsDebt(t *testing.T) {
	testAdvertisingPayoutRecovery(t, "ZERO_CASH")
}

func TestPostgresZeroCashCorrectionDuringUnknownAdvertisingPayout(t *testing.T) {
	testAdvertisingPayoutRecovery(t, "ZERO_CASH_UNKNOWN")
}

func TestPostgresSplitCreditAdvertisingPayoutRecoveryAndCorrectedEarningsDebt(t *testing.T) {
	testAdvertisingPayoutRecovery(t, "SPLIT_CREDITS")
}

func TestPostgresSplitCreditCorrectionDuringUnknownAdvertisingPayout(t *testing.T) {
	testAdvertisingPayoutRecovery(t, "SPLIT_CREDITS_UNKNOWN")
}

func TestPostgresSplitOriginalAdvertisingPayoutRecoveryAndCorrectedEarningsDebt(t *testing.T) {
	testAdvertisingPayoutRecovery(t, "SPLIT_ORIGINAL_NET_DEPOSIT")
}

func TestPostgresSplitOriginalCorrectionDuringUnknownAdvertisingPayout(t *testing.T) {
	testAdvertisingPayoutRecovery(t, "SPLIT_ORIGINAL_ZERO_CASH_UNKNOWN")
}

func TestPostgresSplitOriginalPhysicalDebitRetainsPaidAdvertisingDebt(t *testing.T) {
	testAdvertisingPayoutRecovery(t, "SPLIT_ORIGINAL_BANK_DEBIT")
}

func TestPostgresSplitOriginalPhysicalDebitDuringUnknownAdvertisingPayout(t *testing.T) {
	testAdvertisingPayoutRecovery(t, "SPLIT_ORIGINAL_BANK_DEBIT_UNKNOWN")
}
func TestPostgresFeeTaxReapprovalRetainsPaidAdvertisingDebt(t *testing.T) {
	if value := os.Getenv("FRANCHISE_FEE_PAYOUT_DATABASE_TEST_URL"); value != "" {
		t.Setenv("FRANCHISE_PAYOUT_DATABASE_TEST_URL", value)
	}
	testAdvertisingPayoutRecovery(t, "FEE_TAX")
}
func TestPostgresFeeTaxRevisionDuringUnknownAdvertisingPayout(t *testing.T) {
	if value := os.Getenv("FRANCHISE_FEE_PAYOUT_DATABASE_TEST_URL"); value != "" {
		t.Setenv("FRANCHISE_PAYOUT_DATABASE_TEST_URL", value)
	}
	testAdvertisingPayoutRecovery(t, "FEE_TAX_UNKNOWN")
}

func testAdvertisingPayoutRecovery(t *testing.T, mode string) {
	feeOnly := strings.HasPrefix(mode, "FEE_TAX")
	netting, zeroCash := !strings.Contains(mode, "BANK_DEBIT") && !feeOnly, strings.Contains(mode, "ZERO_CASH")
	splitCredits := strings.HasPrefix(mode, "SPLIT_CREDITS")
	splitOriginal := strings.HasPrefix(mode, "SPLIT_ORIGINAL")
	dsn := os.Getenv("FRANCHISE_PAYOUT_DATABASE_TEST_URL")
	if dsn == "" {
		t.Skip("FRANCHISE_PAYOUT_DATABASE_TEST_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	root, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	all, err := migrations.Discover(migrationRoot)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := root.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := migrations.NewRunner(conn.Conn())
	err = runner.Up(ctx, all, "all")
	conn.Release()
	if err != nil {
		t.Fatal(err)
	}
	cfg := root.Config()
	cfg.MaxConns = 1
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, `SET ROLE planext4u_admin_runtime`)
		return err
	}
	runtime, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	f := newFixture(t, ctx, root, runtime)
	proof := &advertisingPayoutEvidence{now: time.Now().UTC(), splitOriginal: splitOriginal, realHashes: feeOnly}
	cash := adreconciliation.NewService(runtime, proof)
	guard := func(context.Context, pgx.Tx) error { return nil }
	change := func(label string) string {
		sum := sha256.Sum256([]byte(f.a.TenantID + label))
		return "change-" + hex.EncodeToString(sum[:])
	}
	request := adreconciliation.ApplyRequest{ChangeID: change("credit"), TenantID: f.a.TenantID, CountryCode: "IN", RequestedBy: f.a.RequestedBy, ApprovedBy: f.a.ApprovedBy, Reason: "Independent synthetic advertising cash", Provider: "ADMOB", PublisherID: "payout-publisher", SettlementAccountID: "payout-bank", RemittanceReference: "payout-remittance", BankMovementReference: "payout-bank-credit"}
	var original adreconciliation.Receipt
	var splitSeed adreconciliation.SplitCreditReceipt
	originalID, originalReference := request.ChangeID, request.RemittanceReference
	if splitOriginal {
		splitSeed, err = cash.ApplySplitCredits(ctx, adreconciliation.SplitCreditRequest{ChangeID: request.ChangeID, TenantID: request.TenantID, CountryCode: request.CountryCode, RequestedBy: request.RequestedBy, ApprovedBy: request.ApprovedBy, Reason: request.Reason, Provider: request.Provider, PublisherID: request.PublisherID, SettlementAccountID: request.SettlementAccountID,
			PublisherRemittanceReference: request.RemittanceReference, AccountConfirmationReference: "payout-original-split-confirmation"}, guard, guard)
		if err != nil || splitSeed.CashAmountMinor != 5000000 || splitSeed.GrossAmountMinor != 5000000 || len(splitSeed.Credits) != 2 {
			t.Fatal("original split receipt could not fund franchise earnings", splitSeed, err)
		}
	} else {
		original, err = cash.Apply(ctx, request, guard, guard)
		if err != nil {
			t.Fatal(err)
		}
	}
	proof.claims = adcashevidence.GeographicClaims{Scope: adcashevidence.Scope{TenantID: f.a.TenantID, CountryCode: "IN", Provider: request.Provider, PublisherID: request.PublisherID, SettlementAccountID: request.SettlementAccountID}, AuthorityID: "payout-geography", Reference: "payout-allocation-one", Basis: "VERIFIED_GEOGRAPHIC_REVENUE", BasisReference: "payout-accounting-one", Currency: "INR", Original: adcashevidence.CashSource{RemittanceAuthorityID: original.RemittanceAuthorityID, RemittanceReference: original.RemittanceReference, BankAuthorityID: original.BankAuthorityID, BankMovementReference: original.BankMovementReference, AmountMinor: original.AmountMinor}, NetAmountMinor: 5000000, Lines: []adcashevidence.GeographicLine{{PostalCode: "600001", AmountMinor: 5000000}}, FinalizedAt: proof.now.Add(-time.Minute)}
	if splitOriginal {
		source := payoutSplitSource(splitSeed)
		proof.claims.Original = adcashevidence.CashSource{}
		proof.claims.SplitCreditOriginal = &source
	}
	geography, err := adgeography.NewService(runtime, proof, proof.claims.AuthorityID)
	if err != nil {
		t.Fatal(err)
	}
	allocation := adgeography.Request{TenantID: f.a.TenantID, Country: "IN", ChangeID: change("allocation-one"), OriginalChangeID: originalID, RequestedBy: f.a.RequestedBy, ApprovedBy: f.a.ApprovedBy, Reason: request.Reason, AuthorityID: proof.claims.AuthorityID, Reference: proof.claims.Reference}
	if _, err := geography.Apply(ctx, allocation, guard, guard); err != nil {
		t.Fatal(err)
	}
	var id, micro string
	var registered time.Time
	if err := runtime.QueryRow(ctx, `SELECT s.id::text,s.completed_at,c.id::text FROM configuration.advertising_geographic_revenue_sources s JOIN fulfillment.franchise_centers c ON c.tenant_id=s.tenant_id AND c.country=s.country AND c.tier='MICRO' AND s.postal_code=ANY(c.postal_codes) WHERE s.tenant_id=$1`, f.a.TenantID).Scan(&id, &registered, &micro); err != nil {
		t.Fatal(err)
	}
	f.advance(40 * time.Minute)
	apply := func(action, target string, input any) {
		t.Helper()
		raw, _ := json.Marshal(input)
		if err := f.finance.Apply(ctx, f.auth(), action, target, raw); err != nil {
			t.Fatal(action, err)
		}
	}
	record := franchise.ProfitRecord{SourceKind: franchise.SourceAdvertising, SourceID: id, MicroCenterID: micro, Costs: franchise.Costs{OperatingExpensesMinor: 2500000}, EvidenceReference: "verified-ad-payout-costs"}
	period := franchise.Period{StartsAt: registered.Add(-time.Second), EndsAt: registered.Add(30 * time.Minute), PolicyVersion: financial.Version}
	if netting {
		// The later deposit is a separate period, never silently omitted from this one.
		period.EndsAt = registered.Add(time.Microsecond)
	}
	apply(franchise.RecordProfit, id, record)
	adBatch := uuid.NewString()
	apply(franchise.PostDistribution, adBatch, period)
	if a := f.account(); a.EarnedMinor != 350000 || a.AvailableMinor != 350000 || a.RequiresReconciliation {
		t.Fatal("advertising accrual did not fund the verified holder", a)
	}
	t.Run("source-outage-cannot-return-spendable-advertising", func(t *testing.T) {
		if _, err := root.Exec(ctx, `REVOKE SELECT ON configuration.advertising_geographic_revenue_sources FROM planext4u_admin_runtime`); err != nil {
			t.Fatal(err)
		}
		_, probe := f.service.Workspace(ctx, f.a.TenantID, "IN")
		if _, err := root.Exec(ctx, `GRANT SELECT ON configuration.advertising_geographic_revenue_sources TO planext4u_admin_runtime`); err != nil {
			t.Fatal(err)
		}
		if probe == nil {
			t.Fatal("source authority failure returned a funded payout account")
		}
	})
	var recovery adcashevidence.NettingRecovery
	var zeroRecovery adcashevidence.ZeroCashRecovery
	var splitRecovery adcashevidence.SplitCreditRecovery
	var splitDebit adreconciliation.SplitCreditAdjustmentReceipt
	var feeWitness *adcashevidence.GeographicFeeTax
	correctionApplied := false
	applyCorrection := func() {
		t.Helper()
		if correctionApplied {
			return
		}
		if feeOnly {
			feeWitness = approveFeePayoutEvidence(t, ctx, runtime, proof, request, original)
			correctionApplied = true
			return
		}
		debit := request
		debit.ChangeID, debit.RemittanceReference, debit.BankMovementReference = change("debit"), "payout-adjustment", "payout-bank-debit"
		if splitOriginal && !netting {
			splitDebit, err = cash.ApplySplitCreditAdjustment(ctx, adreconciliation.ApplyAdjustmentRequest{ApplyRequest: debit, OriginalChangeID: originalID}, guard, guard)
			if err != nil || splitDebit.AmountMinor != 1000000 || splitDebit.OriginalChangeID != splitSeed.ChangeID || splitDebit.OriginalTransferReference != splitSeed.Transfers[0].Reference || splitDebit.OriginalBankMovementReference != splitSeed.Credits[0].BankMovementReference {
				t.Fatal("physical correction lost its actual original credit", splitDebit, err)
			}
			var actual, remaining, physical int64
			var ordinary, headers, credits int
			if err := runtime.QueryRow(ctx, `SELECT sum(r.cash_amount_minor),sum(b.remaining_minor),
 (SELECT coalesce(sum(amount_minor),0) FROM configuration.advertising_split_credit_adjustments WHERE tenant_id=$1),
 (SELECT count(*) FROM configuration.advertising_cash_adjustments WHERE tenant_id=$1),
 (SELECT count(*) FROM configuration.advertising_cash_receipts WHERE tenant_id=$1),
 (SELECT count(*) FROM configuration.advertising_split_bank_credits c JOIN configuration.advertising_split_credit_settlements s ON s.change_id=c.settlement_change_id WHERE s.tenant_id=$1)
 FROM configuration.advertising_accounting_receipts r JOIN configuration.advertising_cash_receipt_balances b ON b.original_change_id=r.change_id WHERE r.tenant_id=$1`, f.a.TenantID).Scan(&actual, &remaining, &physical, &ordinary, &headers, &credits); err != nil || actual != 5000000 || remaining != 4000000 || physical != 1000000 || actual-physical != remaining || ordinary != 0 || headers != 0 || credits != 2 {
				t.Fatal("physical debit invented, lost or duplicated bank cash", actual, remaining, physical, ordinary, headers, credits, err)
			}
		} else if splitCredits {
			split, err := cash.ApplySplitCredits(ctx, adreconciliation.SplitCreditRequest{ChangeID: debit.ChangeID, TenantID: request.TenantID, CountryCode: "IN", RequestedBy: request.RequestedBy, ApprovedBy: request.ApprovedBy, Reason: request.Reason, Provider: request.Provider, PublisherID: request.PublisherID, SettlementAccountID: request.SettlementAccountID, PublisherRemittanceReference: "payout-split-settlement", AccountConfirmationReference: "payout-split-confirmation"}, guard, guard)
			if err != nil || split.CashAmountMinor != 2000000 || split.GrossAmountMinor != 3000000 || len(split.Credits) != 2 {
				t.Fatal("split credit correction failed", split, err)
			}
			source := payoutSplitSource(split)
			splitRecovery = adcashevidence.SplitCreditRecovery{Settlement: source, OriginalRemittanceReference: originalReference, Reference: split.Deductions[0].Reference, AmountMinor: split.Deductions[0].AmountMinor, FinalizedAtUS: split.Deductions[0].FinalizedAt.UnixMicro()}
			var actual, remaining int64
			var debits, credits int
			if err := runtime.QueryRow(ctx, `SELECT sum(r.cash_amount_minor),sum(b.remaining_minor),(SELECT count(*) FROM configuration.advertising_cash_adjustments),(SELECT count(*) FROM configuration.advertising_split_bank_credits) FROM configuration.advertising_accounting_receipts r JOIN configuration.advertising_cash_receipt_balances b ON b.original_change_id=r.change_id WHERE tenant_id=$1`, f.a.TenantID).Scan(&actual, &remaining, &debits, &credits); err != nil || actual != 7000000 || remaining != actual || debits != 0 || credits != 2 {
				t.Fatal("split correction invented bank movements", actual, remaining, debits, credits, err)
			}
		} else if zeroCash {
			zero, err := cash.ApplyZeroCash(ctx, adreconciliation.ZeroCashRequest{ChangeID: debit.ChangeID, TenantID: request.TenantID, CountryCode: "IN", RequestedBy: request.RequestedBy, ApprovedBy: request.ApprovedBy, Reason: request.Reason, Provider: request.Provider, PublisherID: request.PublisherID, SettlementAccountID: request.SettlementAccountID, PublisherSettlementReference: "payout-zero-settlement", AccountConfirmationReference: "payout-zero-confirmation"}, guard, guard)
			if err != nil || zero.GrossAmountMinor != 1000000 {
				t.Fatal("zero-cash correction failed", zero, err)
			}
			source := adcashevidence.ZeroCashSource{Kind: "ZERO_CASH_SETTLEMENT", PublisherAuthorityID: zero.PublisherAuthorityID, PublisherSettlementReference: zero.PublisherSettlementReference, AccountAuthorityID: zero.AccountAuthorityID, AccountConfirmationReference: zero.AccountConfirmationReference, PublisherEvidenceSHA256: zero.PublisherEvidenceSHA256, AccountEvidenceSHA256: zero.AccountEvidenceSHA256, GrossAmountMinor: zero.GrossAmountMinor, PublisherFinalizedAtUS: zero.PublisherFinalizedAt.UnixMicro(), AccountFinalizedAtUS: zero.AccountFinalizedAt.UnixMicro()}
			zeroRecovery = adcashevidence.ZeroCashRecovery{Settlement: source, OriginalRemittanceReference: originalReference, Reference: zero.Deductions[0].Reference, AmountMinor: zero.Deductions[0].AmountMinor, FinalizedAtUS: zero.Deductions[0].FinalizedAt.UnixMicro()}
			var actual, remaining int64
			var debits int
			if err := runtime.QueryRow(ctx, `SELECT sum(r.cash_amount_minor),sum(b.remaining_minor),(SELECT count(*) FROM configuration.advertising_cash_adjustments) FROM configuration.advertising_accounting_receipts r JOIN configuration.advertising_cash_receipt_balances b ON b.original_change_id=r.change_id WHERE tenant_id=$1`, f.a.TenantID).Scan(&actual, &remaining, &debits); err != nil || actual != 5000000 || remaining != actual || debits != 0 {
				t.Fatal("non-cash correction changed bank cash", actual, remaining, debits, err)
			}
		} else if netting {
			debit.RemittanceReference, debit.BankMovementReference = "payout-netted-remittance", "payout-netted-credit"
			netted, err := cash.ApplyNettedDeposit(ctx, debit, guard, guard)
			if err != nil || netted.AmountMinor != 2000000 || netted.GrossAmountMinor != 3000000 {
				t.Fatal("later recovery did not preserve actual bank cash", netted, err)
			}
			recovery = adcashevidence.NettingRecovery{Deposit: adcashevidence.CashSource{RemittanceAuthorityID: netted.RemittanceAuthorityID, RemittanceReference: netted.RemittanceReference,
				BankAuthorityID: netted.BankAuthorityID, BankMovementReference: netted.BankMovementReference, AmountMinor: netted.AmountMinor},
				RemittanceEvidenceSHA256: netted.RemittanceEvidenceSHA256, BankEvidenceSHA256: netted.BankEvidenceSHA256,
				OriginalRemittanceReference: originalReference, Reference: netted.Deductions[0].Reference, AmountMinor: netted.Deductions[0].AmountMinor,
				FinalizedAtUS: netted.Deductions[0].FinalizedAt.UnixMicro(), DepositFinalizedAtUS: netted.RemittanceFinalizedAt.UnixMicro(), DepositSettledAtUS: netted.BankSettledAt.UnixMicro()}
			var bankDebits int
			var actualCash, remaining int64
			if err := runtime.QueryRow(ctx, `SELECT count(*) FROM configuration.advertising_cash_adjustments WHERE tenant_id=$1`, f.a.TenantID).Scan(&bankDebits); err != nil || bankDebits != 0 {
				t.Fatal("net recovery invented a settled bank debit", bankDebits, err)
			}
			if err := runtime.QueryRow(ctx, `SELECT sum(r.cash_amount_minor),sum(b.remaining_minor) FROM configuration.advertising_cash_receipt_balances b JOIN configuration.advertising_accounting_receipts r ON r.change_id=b.original_change_id WHERE r.tenant_id=$1`, f.a.TenantID).Scan(&actualCash, &remaining); err != nil || actualCash != 7000000 || remaining != actualCash {
				t.Fatal("cash conservation failed", actualCash, remaining, err)
			}
		} else {
			if _, err := cash.ApplyAdjustment(ctx, adreconciliation.ApplyAdjustmentRequest{ApplyRequest: debit, OriginalChangeID: originalID}, guard, guard); err != nil {
				t.Fatal(err)
			}
		}
		correctionApplied = true
	}
	t.Run("lost-payout-response-recovers-one-transfer", func(t *testing.T) {
		f.provider.drop = true
		f.request(350000)
		if work, err := f.service.RunOnce(ctx); !work || !errors.Is(err, ErrUnavailable) {
			t.Fatal("expected unknown committed transfer", work, err)
		}
		if a := f.account(); a.ReservedMinor != 350000 || a.PaidMinor != 0 || a.AvailableMinor != 0 {
			t.Fatal("unknown advertising transfer released funds", a)
		}
		if strings.HasSuffix(mode, "_UNKNOWN") {
			applyCorrection()
			if a := f.account(); a.ReservedMinor != 350000 || a.PaidMinor != 0 || a.AvailableMinor != 0 || !a.RequiresReconciliation {
				t.Fatal("correction released an unknown committed transfer", a)
			}
		}
		f.advance(2 * time.Minute)
		f.service, _ = NewService(runtime, f.provider, f.now)
		if work, err := f.service.RunOnce(ctx); !work || err != nil {
			t.Fatal("payout recovery", work, err)
		}
		if a := f.account(); a.PaidMinor != 350000 || a.ReservedMinor != 0 || a.AvailableMinor != 0 {
			t.Fatal("verified payout not accounted for", a)
		}
		if submits, effects, _ := f.provider.counts(); submits != 1 || effects != 1 {
			t.Fatal("advertising recovery repeated a transfer", submits, effects)
		}
	})
	t.Run("later-cash-correction-holds-paid-earnings", func(t *testing.T) {
		applyCorrection()
		if a := f.account(); !a.RequiresReconciliation || a.PaidMinor != 350000 || a.AvailableMinor != 0 {
			t.Fatal("later advertising debit left spendable money", a)
		}
		raw, _ := json.Marshal(Request{HolderID: f.holder, BankReference: f.bank, AmountMinor: 1, Currency: "INR"})
		if err := f.service.Apply(ctx, f.auth(), RequestPayout, uuid.NewString(), raw); err == nil {
			t.Fatal("disputed advertising funded another transfer")
		}
	})
	t.Run("replacement-retains-paid-debt-without-bank-clawback", func(t *testing.T) {
		proof.claims.Reference, proof.claims.NetAmountMinor = "payout-allocation-two", 4000000
		proof.claims.Lines[0].AmountMinor = 4000000
		proof.claims.Adjustments = []adcashevidence.CashSource{{RemittanceAuthorityID: original.RemittanceAuthorityID, RemittanceReference: "payout-adjustment", BankAuthorityID: original.BankAuthorityID, BankMovementReference: "payout-bank-debit", AmountMinor: 1000000}}
		if splitOriginal && !netting {
			proof.claims.Adjustments = nil
			proof.claims.SplitCreditDebits = []adcashevidence.SplitCreditDebit{{Debit: adcashevidence.CashSource{RemittanceAuthorityID: splitDebit.RemittanceAuthorityID, RemittanceReference: splitDebit.RemittanceReference, BankAuthorityID: splitDebit.BankAuthorityID, BankMovementReference: splitDebit.BankMovementReference, AmountMinor: splitDebit.AmountMinor}, OriginalTransferReference: splitDebit.OriginalTransferReference, OriginalBankMovementReference: splitDebit.OriginalBankMovementReference, PublisherEvidenceSHA256: splitDebit.RemittanceEvidenceSHA256, BankEvidenceSHA256: splitDebit.BankEvidenceSHA256, PublisherFinalizedAtUS: splitDebit.RemittanceFinalizedAt.UnixMicro(), BankSettledAtUS: splitDebit.BankSettledAt.UnixMicro()}}
		}
		if netting {
			proof.claims.Adjustments = nil
			proof.claims.Netting = &adcashevidence.GeographicNetting{Incoming: []adcashevidence.NettingRecovery{}, Outgoing: []adcashevidence.NettingRecovery{recovery}}
			if zeroCash {
				proof.claims.Netting = nil
				proof.claims.ZeroCashRecoveries = &adcashevidence.GeographicZeroCashRecoveries{Incoming: []adcashevidence.ZeroCashRecovery{}, Outgoing: []adcashevidence.ZeroCashRecovery{zeroRecovery}}
			}
			if splitCredits {
				proof.claims.Netting = nil
				proof.claims.SplitCreditRecoveries = &adcashevidence.GeographicSplitCreditRecoveries{Incoming: []adcashevidence.SplitCreditRecovery{}, Outgoing: []adcashevidence.SplitCreditRecovery{splitRecovery}}
			}
		}
		if feeOnly {
			proof.claims.FeeTax = feeWitness
			proof.claims.Adjustments = nil
			proof.claims.NetAmountMinor, proof.claims.Lines[0].AmountMinor = 5000000, 5000000
			proof.claims.FinalizedAt = feeWitness.ConfirmedAt.Add(10 * time.Nanosecond)
			// Additional independently reviewed business costs are separate from
			// the disclosed source withholding and do not invent a bank debit.
			record.Costs.OperatingExpensesMinor = 3000000
			record.EvidenceReference = "additional-business-costs-excluding-withholding"
		}
		allocation.ChangeID, allocation.Reference, allocation.ExpectedRevision = change("allocation-two"), proof.claims.Reference, 1
		if _, err := geography.Apply(ctx, allocation, guard, guard); err != nil {
			t.Fatal(err)
		}
		apply(franchise.ReverseDistribution, adBatch, map[string]string{"batch_id": adBatch})
		apply(franchise.AmendProfit, id, franchise.CostAmendment{ProfitRecord: record, ExpectedRevision: 1})
		apply(franchise.PostDistribution, uuid.NewString(), period)
		expectedEarned, expectedDebt := int64(280000), int64(70000)
		if feeOnly {
			// Existing purchased profit contributes 175,000. The holder's 7%
			// share of reapproved advertising profit (5,000,000 - 3,000,000)
			// contributes 140,000; the same 350,000 transfer leaves 35,000 debt.
			expectedEarned, expectedDebt = 315000, 35000
		}
		if a := f.account(); a.EarnedMinor != expectedEarned || a.PaidMinor != 350000 || a.DebtMinor != expectedDebt || a.AvailableMinor != 0 || !a.RequiresReconciliation {
			t.Fatal("corrected advertising erased paid debt", a)
		}
		if submits, effects, _ := f.provider.counts(); submits != 1 || effects != 1 {
			t.Fatal("reconciliation invented a bank movement", submits, effects)
		}
	})
	if feeOnly {
		t.Run("fee disclosure preserves incoming bank cash and transfer identity", func(t *testing.T) {
			var amount, remaining int64
			var debits int
			if err := runtime.QueryRow(ctx, `SELECT r.amount_minor,c.unadjusted_minor,(SELECT count(*) FROM configuration.advertising_cash_adjustments WHERE tenant_id=$2) FROM configuration.advertising_cash_receipts r JOIN configuration.advertising_cash_change_claims c USING(change_id) WHERE r.change_id=$1`, originalID, f.a.TenantID).Scan(&amount, &remaining, &debits); err == nil {
				t.Fatal("runtime read private capacity")
			}
			if err := root.QueryRow(ctx, `SELECT r.amount_minor,c.unadjusted_minor,(SELECT count(*) FROM configuration.advertising_cash_adjustments WHERE tenant_id=$2) FROM configuration.advertising_cash_receipts r JOIN configuration.advertising_cash_change_claims c USING(change_id) WHERE r.change_id=$1`, originalID, f.a.TenantID).Scan(&amount, &remaining, &debits); err != nil || amount != 5000000 || remaining != 5000000 || debits != 0 {
				t.Fatal("fee annotation changed bank facts", amount, remaining, debits, err)
			}
			if submits, effects, _ := f.provider.counts(); submits != 1 || effects != 1 {
				t.Fatal("fee review repeated transfer", submits, effects)
			}
		})
	}
}

func payoutSplitSource(split adreconciliation.SplitCreditReceipt) adcashevidence.SplitCreditSource {
	return adcashevidence.SplitCreditSource{Kind: "SPLIT_CREDIT_SETTLEMENT", PublisherAuthorityID: split.PublisherAuthorityID, PublisherRemittanceReference: split.PublisherRemittanceReference, AccountAuthorityID: split.AccountAuthorityID, AccountConfirmationReference: split.AccountConfirmationReference, PublisherEvidenceSHA256: split.PublisherEvidenceSHA256, AccountEvidenceSHA256: split.AccountEvidenceSHA256, CashAmountMinor: split.CashAmountMinor, GrossAmountMinor: split.GrossAmountMinor, CreditCount: int64(len(split.Credits)), PublisherFinalizedAtUS: split.PublisherFinalizedAt.UnixMicro(), AccountFinalizedAtUS: split.AccountFinalizedAt.UnixMicro()}
}

type advertisingPayoutEvidence struct {
	now           time.Time
	claims        adcashevidence.GeographicClaims
	splitOriginal bool
	realHashes    bool
}

func (r *advertisingPayoutEvidence) ReadRemittance(_ context.Context, l adcashevidence.Lookup) (adcashevidence.Remittance, error) {
	v := adcashevidence.Remittance{Scope: l.Scope, AuthorityID: "payout-remittance-source", Reference: l.Reference, Currency: "INR", AmountMinor: 5000000, FinalizedAt: r.now.Add(-time.Hour), ObservedAt: time.Now(), EvidenceSHA256: strings.Repeat("a", 64)}
	if r.realHashes {
		h, err := adcashevidence.RemittanceFingerprint(v)
		v.EvidenceSHA256 = h
		return v, err
	}
	return v, nil
}
func (r *advertisingPayoutEvidence) ReadBankMovement(_ context.Context, l adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
	amount, reference, settled := int64(5000000), "payout-remittance", r.now.Add(-30*time.Minute)
	if l.Reference == "payout-netted-credit" {
		amount, reference, settled = 2000000, "payout-netted-remittance", r.now.Add(-5*time.Minute)
	}
	v := adcashevidence.BankMovement{Scope: l.Scope, AuthorityID: "payout-bank-source", Reference: l.Reference, RemittanceAuthorityID: "payout-remittance-source", RemittanceReference: reference, Currency: "INR", AmountMinor: amount, SettledAt: settled, ObservedAt: time.Now(), EvidenceSHA256: strings.Repeat("b", 64)}
	if r.realHashes {
		h, err := adcashevidence.BankMovementFingerprint(v)
		v.EvidenceSHA256 = h
		return v, err
	}
	return v, nil
}

func (r *advertisingPayoutEvidence) ReadNettedRemittance(_ context.Context, l adcashevidence.Lookup) (adcashevidence.NettedRemittance, error) {
	claims := adcashevidence.NettedRemittanceClaims{Scope: l.Scope, AuthorityID: "payout-remittance-source", Reference: l.Reference, Currency: "INR",
		AmountMinor: 2000000, GrossAmountMinor: 3000000, FinalizedAt: r.now.Add(-10 * time.Minute),
		Deductions: []adcashevidence.NettingDeduction{{OriginalRemittanceReference: "payout-remittance", Reference: "payout-netted-correction", AmountMinor: 1000000, FinalizedAt: r.now.Add(-15 * time.Minute)}}}
	digest, err := adcashevidence.NettedRemittanceFingerprint(claims)
	return adcashevidence.NettedRemittance{NettedRemittanceClaims: claims, ObservedAt: time.Now(), EvidenceSHA256: digest}, err
}

func (r *advertisingPayoutEvidence) ReadSplitRemittance(_ context.Context, l adcashevidence.Lookup) (adcashevidence.SplitRemittance, error) {
	amount, gross, at := int64(2000000), int64(3000000), r.now.Add(-10*time.Minute)
	if l.Reference == "payout-remittance" {
		amount, gross, at = 5000000, 5000000, r.now.Add(-time.Hour)
	}
	v := adcashevidence.SplitRemittanceClaims{Scope: l.Scope, AuthorityID: "payout-remittance-source", Reference: l.Reference, Currency: "INR", AmountMinor: amount, GrossAmountMinor: gross, FinalizedAt: at,
		Transfers:  []adcashevidence.SplitTransfer{{Reference: l.Reference + ":transfer-a", AmountMinor: amount * 3 / 5, IssuedAt: at.Add(-time.Minute)}, {Reference: l.Reference + ":transfer-b", AmountMinor: amount - amount*3/5, IssuedAt: at.Add(-time.Minute)}},
		Deductions: []adcashevidence.NettingDeduction{{OriginalRemittanceReference: "payout-remittance", Reference: "payout-split-correction", AmountMinor: 1000000, FinalizedAt: r.now.Add(-15 * time.Minute)}}}
	if gross == amount {
		v.Deductions = []adcashevidence.NettingDeduction{}
	}
	h, e := adcashevidence.SplitRemittanceFingerprint(v)
	return adcashevidence.SplitRemittance{SplitRemittanceClaims: v, ObservedAt: time.Now(), EvidenceSHA256: h}, e
}
func (r *advertisingPayoutEvidence) ReadSplitCreditConfirmation(ctx context.Context, l adcashevidence.Lookup) (adcashevidence.SplitCreditConfirmation, error) {
	ref, at := "payout-split-settlement", r.now.Add(-5*time.Minute)
	if l.Reference == "payout-original-split-confirmation" {
		ref, at = "payout-remittance", r.now.Add(-30*time.Minute)
	}
	p, _ := r.ReadSplitRemittance(ctx, adcashevidence.Lookup{Scope: l.Scope, Reference: ref})
	v := adcashevidence.SplitCreditConfirmationClaims{Scope: l.Scope, AuthorityID: "payout-bank-source", Reference: l.Reference, PublisherAuthorityID: p.AuthorityID, PublisherRemittanceReference: p.Reference, PublisherEvidenceSHA256: p.EvidenceSHA256, Currency: "INR", AmountMinor: p.AmountMinor, FinalizedAt: at,
		Credits: []adcashevidence.SplitCredit{{TransferReference: p.Transfers[0].Reference, BankMovementReference: ref + ":credit-a", AmountMinor: p.Transfers[0].AmountMinor, SettledAt: at.Add(-time.Minute)}, {TransferReference: p.Transfers[1].Reference, BankMovementReference: ref + ":credit-b", AmountMinor: p.Transfers[1].AmountMinor, SettledAt: at.Add(-time.Minute)}}}
	h, e := adcashevidence.SplitCreditConfirmationFingerprint(v)
	return adcashevidence.SplitCreditConfirmation{SplitCreditConfirmationClaims: v, ObservedAt: time.Now(), EvidenceSHA256: h}, e
}

func (r *advertisingPayoutEvidence) ReadZeroCashSettlement(_ context.Context, l adcashevidence.Lookup) (adcashevidence.ZeroCashSettlement, error) {
	v := adcashevidence.ZeroCashClaims{Scope: l.Scope, AuthorityID: "payout-remittance-source", Reference: l.Reference, Currency: "INR", AmountMinor: 0, GrossAmountMinor: 1000000, FinalizedAt: r.now.Add(-10 * time.Minute), Deductions: []adcashevidence.NettingDeduction{{OriginalRemittanceReference: "payout-remittance", Reference: "payout-zero-correction", AmountMinor: 1000000, FinalizedAt: r.now.Add(-15 * time.Minute)}}}
	digest, err := adcashevidence.ZeroCashFingerprint(v)
	return adcashevidence.ZeroCashSettlement{ZeroCashClaims: v, ObservedAt: time.Now(), EvidenceSHA256: digest}, err
}
func (r *advertisingPayoutEvidence) ReadNonCashConfirmation(ctx context.Context, l adcashevidence.Lookup) (adcashevidence.NonCashConfirmation, error) {
	p, _ := r.ReadZeroCashSettlement(ctx, adcashevidence.Lookup{Scope: l.Scope, Reference: "payout-zero-settlement"})
	v := adcashevidence.NonCashConfirmationClaims{Scope: l.Scope, AuthorityID: "payout-bank-source", Reference: l.Reference, Basis: "FULLY_OFFSET_NO_TRANSFER", PublisherAuthorityID: p.AuthorityID, PublisherSettlementReference: p.Reference, PublisherEvidenceSHA256: p.EvidenceSHA256, Currency: "INR", CashAmountMinor: 0, FinalizedAt: r.now.Add(-5 * time.Minute)}
	digest, err := adcashevidence.NonCashConfirmationFingerprint(v)
	return adcashevidence.NonCashConfirmation{NonCashConfirmationClaims: v, ObservedAt: time.Now(), EvidenceSHA256: digest}, err
}
func (r *advertisingPayoutEvidence) ReadPublisherAdjustment(ctx context.Context, l adcashevidence.Lookup) (adcashevidence.PublisherAdjustment, error) {
	v, _ := r.ReadRemittance(ctx, l)
	v.AmountMinor, v.FinalizedAt = 1000000, r.now.Add(-10*time.Minute)
	result := adcashevidence.PublisherAdjustment{Remittance: v, OriginalRemittanceReference: "payout-remittance"}
	digest, err := adcashevidence.PublisherAdjustmentFingerprint(result.CanonicalClaims())
	result.EvidenceSHA256 = digest
	return result, err
}
func (r *advertisingPayoutEvidence) ReadBankDebit(ctx context.Context, l adcashevidence.Lookup) (adcashevidence.BankDebit, error) {
	v, _ := r.ReadBankMovement(ctx, l)
	v.AmountMinor, v.RemittanceReference, v.SettledAt = 1000000, "payout-adjustment", r.now.Add(-10*time.Minute)
	result := adcashevidence.BankDebit{BankMovement: v, OriginalBankMovementReference: "payout-bank-credit"}
	if r.splitOriginal {
		result.OriginalBankMovementReference = "payout-remittance:credit-a"
	}
	digest, err := adcashevidence.BankDebitFingerprint(result.CanonicalClaims())
	result.EvidenceSHA256 = digest
	return result, err
}
func (r *advertisingPayoutEvidence) ReadGeographicAllocation(_ context.Context, _ adcashevidence.Lookup) (adcashevidence.GeographicAllocation, error) {
	digest, err := adcashevidence.GeographicFingerprint(r.claims)
	return adcashevidence.GeographicAllocation{GeographicClaims: r.claims, ObservedAt: time.Now(), EvidenceSHA256: digest}, err
}
