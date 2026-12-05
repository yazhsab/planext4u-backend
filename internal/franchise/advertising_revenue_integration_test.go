//go:build integration

package franchise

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
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

func TestPostgresFranchiseAdvertisingRecognitionAndPayoutAuthority(t *testing.T) {
	testFranchiseAdvertisingRecognition(t, "BANK_DEBIT")
}

func TestPostgresFranchiseNettedAdvertisingRecognitionAndPayoutAuthority(t *testing.T) {
	testFranchiseAdvertisingRecognition(t, "NET_DEPOSIT")
}

func TestPostgresFranchiseZeroCashAdvertisingRecognitionAndPayoutAuthority(t *testing.T) {
	testFranchiseAdvertisingRecognition(t, "ZERO_CASH")
}

func TestPostgresFranchiseSplitCreditAdvertisingRecognitionAndPayoutAuthority(t *testing.T) {
	testFranchiseAdvertisingRecognition(t, "SPLIT_CREDITS")
}

func TestPostgresFranchiseSplitOriginalPhysicalDebitReapprovesExactINRPools(t *testing.T) {
	testFranchiseAdvertisingRecognition(t, "SPLIT_ORIGINAL_BANK_DEBIT")
}
func TestPostgresFranchiseFeeTaxRevisionsRequireCurrentCostApproval(t *testing.T) {
	if value := os.Getenv("FRANCHISE_FEE_TAX_DATABASE_TEST_URL"); value != "" {
		t.Setenv("FRANCHISE_REVENUE_DATABASE_TEST_URL", value)
	}
	testFranchiseAdvertisingRecognition(t, "FEE_TAX")
}

func testFranchiseAdvertisingRecognition(t *testing.T, mode string) {
	feeOnly := mode == "FEE_TAX"
	netting, zeroCash := !strings.Contains(mode, "BANK_DEBIT") && !feeOnly, mode == "ZERO_CASH"
	splitCredits := mode == "SPLIT_CREDITS"
	splitOriginal := mode == "SPLIT_ORIGINAL_BANK_DEBIT"
	f := newRevenueFixture(t)
	// All consumer reads must use their held transaction, including reconciliation.
	cfg := f.restricted.Config()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(f.ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(one.Close)
	f.restricted, f.service.pool = one, one
	f.now = time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	f.service.clock = func() time.Time { return f.now }
	f.network()
	root := "../../migrations"
	if value := os.Getenv("P4U_MIGRATIONS_TEST_ROOT"); value != "" {
		root = value
	}
	all, err := migrations.Discover(root)
	if err != nil {
		t.Fatal(err)
	}
	var consumer migrations.Migration
	var geographicNetting migrations.Migration
	for _, m := range all {
		if m.Service == "fulfillment" && m.Version == 39 {
			consumer = m
		}
		if m.Service == "configuration" && m.Version == 28 {
			geographicNetting = m
		}
		if zeroCash && m.Service == "configuration" && m.Version == 30 {
			geographicNetting = m
		}
		if splitCredits && m.Service == "configuration" && m.Version == 32 {
			geographicNetting = m
		}
	}
	if consumer.Name != "franchise_advertising_revenue" {
		t.Fatal("advertising consumer migration missing")
	}
	t.Run("unused-paired-migrations-and-legacy-reader", func(t *testing.T) {
		tx, err := f.pool.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(f.ctx)
		if _, err := tx.Exec(f.ctx, consumer.Down); err != nil {
			t.Fatal(err)
		}
		query, err := franchiseRevenueSourcesSQL(f.ctx, tx)
		if err != nil || query != revenueSourcesSQL {
			t.Fatal("legacy source behavior changed", err)
		}
		if _, err := tx.Exec(f.ctx, consumer.Up); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
		if err := f.service.Ready(f.ctx); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("missing-consumer-or-owner-grants-fail-readiness", func(t *testing.T) {
		for _, sql := range []string{
			`REVOKE SELECT ON fulfillment.franchise_advertising_contract FROM planext4u_admin_runtime`,
			`REVOKE SELECT ON configuration.advertising_geographic_revenue_sources FROM planext4u_admin_runtime`,
		} {
			f.exec(sql)
			probe := f.service.Ready(f.ctx)
			f.exec(strings.Replace(strings.Replace(sql, "REVOKE SELECT", "GRANT SELECT", 1), " FROM ", " TO ", 1))
			if probe == nil {
				t.Fatal("missing advertising authority silently omitted from readiness")
			}
		}
	})
	proof := &franchiseAdvertisingEvidence{now: time.Now().UTC(), splitOriginal: splitOriginal, realHashes: feeOnly}
	cash := adreconciliation.NewService(one, proof)
	guard := func(context.Context, pgx.Tx) error { return nil }
	req := adreconciliation.ApplyRequest{ChangeID: advertisingChange(f.a.TenantID + "credit"), TenantID: f.a.TenantID, CountryCode: "IN", RequestedBy: f.a.RequestedBy, ApprovedBy: f.a.ApprovedBy, Reason: "Verified synthetic accounting source", Provider: "ADMOB", PublisherID: "publisher-franchise", SettlementAccountID: "bank-franchise", RemittanceReference: "remittance-original", BankMovementReference: "bank-credit-original"}
	var original adreconciliation.Receipt
	var splitSeed adreconciliation.SplitCreditReceipt
	originalID := req.ChangeID
	if splitOriginal {
		splitSeed, err = cash.ApplySplitCredits(f.ctx, adreconciliation.SplitCreditRequest{ChangeID: req.ChangeID, TenantID: req.TenantID, CountryCode: req.CountryCode, RequestedBy: req.RequestedBy, ApprovedBy: req.ApprovedBy, Reason: req.Reason, Provider: req.Provider, PublisherID: req.PublisherID, SettlementAccountID: req.SettlementAccountID, PublisherRemittanceReference: req.RemittanceReference, AccountConfirmationReference: "franchise-original-split-confirmation"}, guard, guard)
		if err != nil || splitSeed.CashAmountMinor != 20000000 || splitSeed.GrossAmountMinor != 20000000 || len(splitSeed.Credits) != 2 {
			t.Fatal("original split receipt lost its complete cash inventory", splitSeed, err)
		}
	} else {
		original, err = cash.Apply(f.ctx, req, guard, guard)
		if err != nil {
			t.Fatal(err)
		}
	}
	var registered time.Time
	if err := one.QueryRow(f.ctx, `SELECT completed_at FROM configuration.advertising_geographic_revenue_sources WHERE tenant_id=$1`, f.a.TenantID).Scan(&registered); err != nil {
		t.Fatal(err)
	}
	period := Period{StartsAt: registered.Add(-time.Second), EndsAt: registered.Add(30 * time.Minute), PolicyVersion: financial.Version}
	if netting {
		period.EndsAt = registered.Add(time.Microsecond)
	}
	t.Run("unattributed-cash-cannot-close-or-create-costs", func(t *testing.T) {
		f.rejected(PostDistribution, uuid.NewString(), period)
		var id string
		if err := one.QueryRow(f.ctx, `SELECT id::text FROM configuration.advertising_geographic_revenue_sources WHERE tenant_id=$1`, f.a.TenantID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		f.rejected(RecordProfit, id, ProfitRecord{SourceKind: SourceAdvertising, SourceID: id, MicroCenterID: f.micro, EvidenceReference: "unattributed-cash-costs"})
	})
	proof.claims = adcashevidence.GeographicClaims{Scope: adcashevidence.Scope{TenantID: f.a.TenantID, CountryCode: "IN", Provider: req.Provider, PublisherID: req.PublisherID, SettlementAccountID: req.SettlementAccountID}, AuthorityID: "postal-accounting", Reference: "allocation-one", Basis: "VERIFIED_GEOGRAPHIC_REVENUE", BasisReference: "accounting-source-one", Currency: "INR", Original: adcashevidence.CashSource{RemittanceAuthorityID: original.RemittanceAuthorityID, RemittanceReference: original.RemittanceReference, BankAuthorityID: original.BankAuthorityID, BankMovementReference: original.BankMovementReference, AmountMinor: original.AmountMinor}, NetAmountMinor: 20000000, Lines: []adcashevidence.GeographicLine{{PostalCode: "600001", AmountMinor: 12000000}, {PostalCode: "600002", AmountMinor: 8000000}}, FinalizedAt: proof.now.Add(-time.Minute)}
	if splitOriginal {
		source := franchiseSplitCreditSource(splitSeed)
		proof.claims.Original = adcashevidence.CashSource{}
		proof.claims.SplitCreditOriginal = &source
	}
	geography, err := adgeography.NewService(one, proof, "postal-accounting")
	if err != nil {
		t.Fatal(err)
	}
	allocation := adgeography.Request{TenantID: f.a.TenantID, Country: "IN", ChangeID: advertisingChange(f.a.TenantID + "allocation-one"), OriginalChangeID: originalID, RequestedBy: f.a.RequestedBy, ApprovedBy: f.a.ApprovedBy, Reason: req.Reason, AuthorityID: "postal-accounting", Reference: proof.claims.Reference}
	if _, err := geography.Apply(f.ctx, allocation, guard, guard); err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	micros := []string{}
	for _, postal := range []string{"600001", "600002"} {
		var id, micro string
		if err := one.QueryRow(f.ctx, `SELECT s.id::text,c.id::text FROM configuration.advertising_geographic_revenue_sources s JOIN fulfillment.franchise_centers c ON c.tenant_id=s.tenant_id AND c.country=s.country AND c.tier='MICRO' AND s.postal_code=ANY(c.postal_codes) WHERE s.tenant_id=$1 AND s.postal_code=$2`, f.a.TenantID, postal).Scan(&id, &micro); err != nil {
			t.Fatal(err)
		}
		ids, micros = append(ids, id), append(micros, micro)
	}
	record := func(index int, cost int64) ProfitRecord {
		return ProfitRecord{SourceKind: SourceAdvertising, SourceID: ids[index], MicroCenterID: micros[index], Costs: Costs{OperatingExpensesMinor: cost}, EvidenceReference: "independent-ad-cost-evidence"}
	}
	t.Run("exact-postal-authority-and-supplier-isolation", func(t *testing.T) {
		tx, err := one.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, err = ValidateEarnedSource(f.ctx, tx, f.a.TenantID, "IN", SourceAdvertising, ids[0])
		_ = tx.Rollback(f.ctx)
		if !errors.Is(err, ErrInvalid) {
			t.Fatal("advertising became supplier purchase authority", err)
		}
		bad := f.a
		bad.ChangeID, bad.Country = uuid.NewString(), "NG"
		raw, _ := json.Marshal(record(0, 6000000))
		if err := f.service.Apply(f.ctx, bad, RecordProfit, ids[0], raw); !errors.Is(err, ErrIncomplete) {
			t.Fatal("foreign advertising accepted", err)
		}
		bad = f.a
		bad.ChangeID = uuid.NewString()
		wrong := record(0, 6000000)
		wrong.MicroCenterID = micros[1]
		raw, _ = json.Marshal(wrong)
		if err := f.service.Apply(f.ctx, bad, RecordProfit, ids[0], raw); !errors.Is(err, ErrConflict) {
			t.Fatal("wrong postal cost center accepted", err)
		}
		f.apply(RecordProfit, ids[0], record(0, 6000000))
		f.rejected(PostDistribution, uuid.NewString(), period)
		f.apply(RecordProfit, ids[1], record(1, 4000000))
	})
	// Four Master holders must split the PRD's 7,000-rupee pool into 1,750 each.
	var master string
	if err := one.QueryRow(f.ctx, `SELECT id::text FROM fulfillment.franchise_centers WHERE tenant_id=$1 AND tier='MASTER'`, f.a.TenantID).Scan(&master); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		holder, licence := uuid.NewString(), uuid.NewString()
		f.exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'local',$1,$3)`, holder, f.a.TenantID, f.now)
		f.apply(GrantLicense, licence, License{ID: licence, CenterID: master, HolderID: holder, ValidFrom: f.now.Add(-24 * time.Hour), VerificationReference: "verified-ad-franchise-holder"})
	}
	batch := uuid.NewString()
	var stored Statement
	payable := func(want bool) {
		t.Helper()
		tx, err := one.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(f.ctx)
		err = ValidatePayableBatch(f.ctx, tx, f.a.TenantID, "IN", batch)
		if want && err != nil || !want && !errors.Is(err, ErrIncomplete) {
			t.Fatal("wrong payout authority", want, err)
		}
	}
	t.Run("verified-costs-close-with-exact-prd-pools", func(t *testing.T) {
		auth := f.apply(PostDistribution, batch, period)
		raw, _ := json.Marshal(period)
		if err := f.service.Apply(f.ctx, auth, PostDistribution, batch, raw); err != nil {
			t.Fatal("close replay", err)
		}
		var snapshot []byte
		if err := one.QueryRow(f.ctx, `SELECT snapshot FROM fulfillment.franchise_batches WHERE id=$1`, batch).Scan(&snapshot); err != nil || json.Unmarshal(snapshot, &stored) != nil {
			t.Fatal(err)
		}
		if stored.NetProfitMinor != 10000000 || stored.PlatformRetainedMinor != 7600000 || stored.SourceCount != 2 || stored.SourceOrderCount != 0 {
			t.Fatal("wrong advertising statement", stored)
		}
		pools := map[string]int64{}
		for _, p := range stored.Pools {
			pools[p.Pool.Tier] += p.Pool.AmountMinor
			if p.Pool.Tier == "MASTER" {
				if len(p.Pool.Shares) != 4 {
					t.Fatal("wrong holders", p.Pool)
				}
				for _, share := range p.Pool.Shares {
					if share.AmountMinor != 175000 {
						t.Fatal("wrong equal holder allocation", share)
					}
				}
			}
		}
		if pools["MICRO"] != 800000 || pools["MINI"] != 900000 || pools["MASTER"] != 700000 {
			t.Fatal("wrong tier pools", pools)
		}
		payable(true)
		if _, err := rebuildRetainedStatement(f.ctx, one, f.a.TenantID, "IN", stored); err != nil {
			t.Fatal("retained reconciliation omitted current advertising", err)
		}
	})
	t.Run("rollback-cannot-remove-approved-financial-evidence", func(t *testing.T) {
		tx, err := f.pool.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(f.ctx, consumer.Down)
		_ = tx.Rollback(f.ctx)
		if err == nil {
			t.Fatal("rollback erased advertising recognition")
		}
	})
	if feeOnly {
		testFeeFranchiseReapproval(t, f, proof, req, original, geography, allocation, ids, micros, period, batch, stored)
		return
	}
	var netted adreconciliation.NettedReceipt
	var recovery adcashevidence.NettingRecovery
	var zero adreconciliation.ZeroCashReceipt
	var zeroRecovery adcashevidence.ZeroCashRecovery
	var split adreconciliation.SplitCreditReceipt
	var splitRecovery adcashevidence.SplitCreditRecovery
	var splitDebit adreconciliation.SplitCreditAdjustmentReceipt
	t.Run("cash-correction-invalidates-statement-and-retained-reconciliation", func(t *testing.T) {
		debit := req
		debit.ChangeID, debit.RemittanceReference, debit.BankMovementReference = advertisingChange(f.a.TenantID+"debit"), "adjustment-one", "bank-debit-one"
		if splitOriginal {
			splitDebit, err = cash.ApplySplitCreditAdjustment(f.ctx, adreconciliation.ApplyAdjustmentRequest{ApplyRequest: debit, OriginalChangeID: originalID}, guard, guard)
			if err != nil || splitDebit.AmountMinor != 2000000 || splitDebit.OriginalTransferReference != splitSeed.Transfers[0].Reference || splitDebit.OriginalBankMovementReference != splitSeed.Credits[0].BankMovementReference {
				t.Fatal("physical debit did not bind the exact original credit", splitDebit, err)
			}
		} else if splitCredits {
			split, err = cash.ApplySplitCredits(f.ctx, adreconciliation.SplitCreditRequest{ChangeID: debit.ChangeID, TenantID: req.TenantID, CountryCode: "IN", RequestedBy: req.RequestedBy, ApprovedBy: req.ApprovedBy, Reason: req.Reason, Provider: req.Provider, PublisherID: req.PublisherID, SettlementAccountID: req.SettlementAccountID, PublisherRemittanceReference: "split-current-remittance", AccountConfirmationReference: "split-current-confirmation"}, guard, guard)
			if err != nil || split.CashAmountMinor != 3000000 || split.GrossAmountMinor != 5000000 || len(split.Credits) != 2 {
				t.Fatal("split settlement lost actual cash or gross basis", split, err)
			}
			splitRecovery = adcashevidence.SplitCreditRecovery{Settlement: franchiseSplitCreditSource(split), OriginalRemittanceReference: original.RemittanceReference, Reference: split.Deductions[0].Reference, AmountMinor: split.Deductions[0].AmountMinor, FinalizedAtUS: split.Deductions[0].FinalizedAt.UnixMicro()}
		} else if zeroCash {
			zero, err = cash.ApplyZeroCash(f.ctx, adreconciliation.ZeroCashRequest{ChangeID: debit.ChangeID, TenantID: req.TenantID, CountryCode: "IN", RequestedBy: req.RequestedBy, ApprovedBy: req.ApprovedBy, Reason: req.Reason, Provider: req.Provider, PublisherID: req.PublisherID, SettlementAccountID: req.SettlementAccountID, PublisherSettlementReference: "zero-current-remittance", AccountConfirmationReference: "zero-current-confirmation"}, guard, guard)
			if err != nil || zero.GrossAmountMinor != 2000000 {
				t.Fatal("fully offset settlement did not preserve earnings", zero, err)
			}
			zeroRecovery = adcashevidence.ZeroCashRecovery{Settlement: franchiseZeroCashSource(zero), OriginalRemittanceReference: original.RemittanceReference, Reference: zero.Deductions[0].Reference, AmountMinor: zero.Deductions[0].AmountMinor, FinalizedAtUS: zero.Deductions[0].FinalizedAt.UnixMicro()}
		} else if netting {
			debit.RemittanceReference, debit.BankMovementReference = "remittance-netted", "bank-credit-netted"
			netted, err = cash.ApplyNettedDeposit(f.ctx, debit, guard, guard)
			if err != nil || netted.AmountMinor != 3000000 || netted.GrossAmountMinor != 5000000 {
				t.Fatal("net deposit did not retain actual cash and gross basis", netted, err)
			}
			recovery = adcashevidence.NettingRecovery{Deposit: adcashevidence.CashSource{RemittanceAuthorityID: netted.RemittanceAuthorityID,
				RemittanceReference: netted.RemittanceReference, BankAuthorityID: netted.BankAuthorityID, BankMovementReference: netted.BankMovementReference, AmountMinor: netted.AmountMinor},
				RemittanceEvidenceSHA256: netted.RemittanceEvidenceSHA256, BankEvidenceSHA256: netted.BankEvidenceSHA256,
				OriginalRemittanceReference: original.RemittanceReference, Reference: netted.Deductions[0].Reference, AmountMinor: netted.Deductions[0].AmountMinor,
				FinalizedAtUS: netted.Deductions[0].FinalizedAt.UnixMicro(), DepositFinalizedAtUS: netted.RemittanceFinalizedAt.UnixMicro(), DepositSettledAtUS: netted.BankSettledAt.UnixMicro()}
			var debits int
			if err := one.QueryRow(f.ctx, `SELECT count(*) FROM configuration.advertising_cash_adjustments WHERE tenant_id=$1`, f.a.TenantID).Scan(&debits); err != nil || debits != 0 {
				t.Fatal("netting manufactured a bank debit", debits, err)
			}
		} else {
			if _, err := cash.ApplyAdjustment(f.ctx, adreconciliation.ApplyAdjustmentRequest{ApplyRequest: debit, OriginalChangeID: original.ChangeID}, guard, guard); err != nil {
				t.Fatal(err)
			}
		}
		payable(false)
		if _, err := rebuildRetainedStatement(f.ctx, one, f.a.TenantID, "IN", stored); !errors.Is(err, ErrIncomplete) {
			t.Fatal("retained fallback restored stale advertising", err)
		}
		view, err := f.service.Workspace(f.ctx, f.a.TenantID, "IN")
		if err != nil || len(view.Statements) != 1 || !view.Statements[0].RequiresReconciliation {
			t.Fatal("changed cash not flagged", err, view.Statements)
		}
	})
	t.Run("reapproval-needs-reversal-and-current-cost-snapshots", func(t *testing.T) {
		proof.claims.Reference, proof.claims.NetAmountMinor = "allocation-two", 18000000
		proof.claims.Adjustments = []adcashevidence.CashSource{{RemittanceAuthorityID: original.RemittanceAuthorityID, RemittanceReference: "adjustment-one", BankAuthorityID: original.BankAuthorityID, BankMovementReference: "bank-debit-one", AmountMinor: 2000000}}
		if splitOriginal {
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
		proof.claims.Lines[0].AmountMinor = 10000000
		allocation.ChangeID, allocation.Reference, allocation.ExpectedRevision = advertisingChange(f.a.TenantID+"allocation-two"), proof.claims.Reference, 1
		if netting && !zeroCash && !splitCredits {
			t.Run("same-amount-with-different-deposit-evidence-is-refused", func(t *testing.T) {
				for _, mutate := range []func(*adcashevidence.NettingRecovery){
					func(r *adcashevidence.NettingRecovery) { r.BankEvidenceSHA256 = strings.Repeat("c", 64) },
					func(r *adcashevidence.NettingRecovery) { r.RemittanceEvidenceSHA256 = strings.Repeat("d", 64) },
					func(r *adcashevidence.NettingRecovery) { r.Deposit.BankMovementReference = "different-bank-credit" },
					func(r *adcashevidence.NettingRecovery) { r.FinalizedAtUS-- },
				} {
					mutate(&proof.claims.Netting.Outgoing[0])
					if _, err := adcashevidence.GeographicFingerprint(proof.claims); err != nil {
						t.Fatal("fixture must pass source-format validation before owner correlation", err)
					}
					if _, err := geography.Apply(f.ctx, allocation, guard, guard); !errors.Is(err, adgeography.ErrEvidence) {
						t.Fatal("same-amount unrelated evidence was accepted", err)
					}
					proof.claims.Netting.Outgoing[0] = recovery
				}
			})
		}
		if _, err := geography.Apply(f.ctx, allocation, guard, guard); err != nil {
			t.Fatal(err)
		}
		payable(false)
		amend := CostAmendment{ProfitRecord: record(0, 5000000), ExpectedRevision: 1}
		bad := f.a
		bad.ChangeID = uuid.NewString()
		raw, _ := json.Marshal(amend)
		if err := f.service.Apply(f.ctx, bad, AmendProfit, ids[0], raw); !errors.Is(err, ErrConflict) {
			t.Fatal("cost amendment changed a posted statement", err)
		}
		f.apply(ReverseDistribution, batch, map[string]string{"batch_id": batch})
		f.apply(AmendProfit, ids[0], amend)
		f.rejected(PostDistribution, uuid.NewString(), period)
		f.apply(AmendProfit, ids[1], CostAmendment{ProfitRecord: record(1, 4000000), ExpectedRevision: 1})
		batch = uuid.NewString()
		f.apply(PostDistribution, batch, period)
		var snapshot []byte
		if err := one.QueryRow(f.ctx, `SELECT snapshot FROM fulfillment.franchise_batches WHERE id=$1`, batch).Scan(&snapshot); err != nil || json.Unmarshal(snapshot, &stored) != nil || stored.NetProfitMinor != 9000000 || stored.PlatformRetainedMinor != 6840000 {
			t.Fatal("wrong corrected net earnings", err, stored)
		}
		payable(true)
		if splitOriginal {
			t.Run("missing-private-debit-lineage-blocks-franchise-and-retained-payout", func(t *testing.T) {
				tx, err := f.pool.Begin(f.ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback(f.ctx)
				if _, err := tx.Exec(f.ctx, `ALTER TABLE configuration.advertising_split_credit_debit_claims DISABLE TRIGGER USER`); err != nil {
					t.Fatal(err)
				}
				if _, err := tx.Exec(f.ctx, `DELETE FROM configuration.advertising_split_credit_debit_claims WHERE change_id=$1`, splitDebit.ChangeID); err != nil {
					t.Fatal(err)
				}
				if _, err := tx.Exec(f.ctx, `ALTER TABLE configuration.advertising_split_credit_debit_claims ENABLE TRIGGER USER`); err != nil {
					t.Fatal(err)
				}
				if err := ValidatePayableBatch(f.ctx, tx, f.a.TenantID, "IN", batch); !errors.Is(err, ErrIncomplete) {
					t.Fatal("missing physical debit lineage restored spendable franchise money", err)
				}
				if _, err := rebuildRetainedStatement(f.ctx, tx, f.a.TenantID, "IN", stored); !errors.Is(err, ErrIncomplete) {
					t.Fatal("retained payout silently omitted physical debit lineage", err)
				}
			})
			var actual, remaining, physical int64
			var ordinary int
			if err := one.QueryRow(f.ctx, `SELECT sum(r.cash_amount_minor),sum(b.remaining_minor),
 (SELECT coalesce(sum(amount_minor),0) FROM configuration.advertising_split_credit_adjustments WHERE tenant_id=$1),
 (SELECT count(*) FROM configuration.advertising_cash_adjustments WHERE tenant_id=$1)
 FROM configuration.advertising_accounting_receipts r JOIN configuration.advertising_cash_receipt_balances b ON b.original_change_id=r.change_id WHERE r.tenant_id=$1`, f.a.TenantID).Scan(&actual, &remaining, &physical, &ordinary); err != nil || actual != 20000000 || remaining != 18000000 || physical != 2000000 || actual-physical != remaining || ordinary != 0 {
				t.Fatal("corrected franchise pools did not conserve INR cash", actual, remaining, physical, ordinary, err)
			}
			payable(true)
		}
		if netting {
			t.Run("netting-history-cannot-be-removed-by-downgrade", func(t *testing.T) {
				tx, err := f.pool.Begin(f.ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback(f.ctx)
				if geographicNetting.Name == "" {
					t.Fatal("geographic netting migration missing")
				}
				if _, err := tx.Exec(f.ctx, geographicNetting.Down); err == nil {
					t.Fatal("downgrade removed approved geographic netting history")
				}
			})
			t.Run("missing-lineage-cannot-silently-return-eligible-earnings", func(t *testing.T) {
				// A disposable owner transaction models damaged restore data. It is
				// always rolled back; runtime cannot mutate these append-only facts.
				tx, err := f.pool.Begin(f.ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback(f.ctx)
				depositID, table, key := netted.ChangeID, "configuration.advertising_cash_netting_deductions", "netting_change_id"
				if zeroCash {
					depositID, table, key = zero.ChangeID, "configuration.advertising_zero_cash_recoveries", "settlement_change_id"
				}
				if splitCredits {
					depositID, table, key = split.ChangeID, "configuration.advertising_split_credit_recoveries", "settlement_change_id"
				}
				if _, err := tx.Exec(f.ctx, "ALTER TABLE "+table+" DISABLE TRIGGER USER"); err != nil {
					t.Fatal(err)
				}
				if _, err := tx.Exec(f.ctx, "DELETE FROM "+table+" WHERE "+key+"=$1", depositID); err != nil {
					t.Fatal(err)
				}
				for _, id := range []string{original.ChangeID, depositID} {
					var current, unsupported bool
					if err := tx.QueryRow(f.ctx, `SELECT cash_current,configuration.advertising_cash_netting_facts($1,'IN',$2)='{"unsupported":true}'::jsonb FROM configuration.advertising_geographic_status WHERE original_change_id=$2`, f.a.TenantID, id).Scan(&current, &unsupported); err != nil || current || !unsupported {
						t.Fatal("missing owner lineage did not invalidate exact source authority", id, current, unsupported, err)
					}
				}
			})
		}
	})
	if netting {
		t.Run("later-settlement-recognizes-gross-without-inventing-bank-money", func(t *testing.T) {
			depositID, wantProfit, wantCash := netted.ChangeID, int64(5000000), int64(23000000)
			proof.claims.Original = recovery.Deposit
			proof.claims.Reference, proof.claims.NetAmountMinor = "netted-deposit-allocation", 5000000
			proof.claims.Adjustments = nil
			proof.claims.Lines = []adcashevidence.GeographicLine{{PostalCode: "600001", AmountMinor: 5000000}}
			proof.claims.Netting = &adcashevidence.GeographicNetting{Incoming: []adcashevidence.NettingRecovery{recovery}, Outgoing: []adcashevidence.NettingRecovery{}}
			if zeroCash {
				depositID, wantProfit, wantCash = zero.ChangeID, 2000000, 20000000
				proof.claims.Original = adcashevidence.CashSource{}
				source := franchiseZeroCashSource(zero)
				proof.claims.ZeroCashOriginal = &source
				proof.claims.Netting = nil
				proof.claims.ZeroCashRecoveries = &adcashevidence.GeographicZeroCashRecoveries{Incoming: []adcashevidence.ZeroCashRecovery{zeroRecovery}, Outgoing: []adcashevidence.ZeroCashRecovery{}}
				proof.claims.NetAmountMinor, proof.claims.Lines[0].AmountMinor = wantProfit, wantProfit
			}
			if splitCredits {
				depositID = split.ChangeID
				proof.claims.Original = adcashevidence.CashSource{}
				source := franchiseSplitCreditSource(split)
				proof.claims.SplitCreditOriginal = &source
				proof.claims.Netting = nil
				proof.claims.SplitCreditRecoveries = &adcashevidence.GeographicSplitCreditRecoveries{Incoming: []adcashevidence.SplitCreditRecovery{splitRecovery}, Outgoing: []adcashevidence.SplitCreditRecovery{}}
			}
			allocation.ChangeID, allocation.OriginalChangeID, allocation.Reference, allocation.ExpectedRevision = advertisingChange(f.a.TenantID+"netted-geography"), depositID, proof.claims.Reference, 0
			if _, err := geography.Apply(f.ctx, allocation, guard, guard); err != nil {
				t.Fatal("independent geographic proof did not bind recovered basis", err)
			}
			var id string
			var completed time.Time
			if err := one.QueryRow(f.ctx, `SELECT id::text,completed_at FROM configuration.advertising_geographic_revenue_sources WHERE tenant_id=$1 AND authority->>'original_change_id'=$2`, f.a.TenantID, depositID).Scan(&id, &completed); err != nil {
				t.Fatal(err)
			}
			f.apply(RecordProfit, id, ProfitRecord{SourceKind: SourceAdvertising, SourceID: id, MicroCenterID: f.micro, EvidenceReference: "reviewed-netted-deposit-costs"})
			newBatch := uuid.NewString()
			f.apply(PostDistribution, newBatch, Period{StartsAt: period.EndsAt, EndsAt: completed.Add(time.Second), PolicyVersion: financial.Version})
			var raw []byte
			var statement Statement
			if err := one.QueryRow(f.ctx, `SELECT snapshot FROM fulfillment.franchise_batches WHERE id=$1`, newBatch).Scan(&raw); err != nil || json.Unmarshal(raw, &statement) != nil || statement.NetProfitMinor != wantProfit || statement.SourceCount != 1 {
				t.Fatal("franchise recognition lost or duplicated recovered basis", statement, err)
			}
			var cashTotal, balanceTotal int64
			if err := one.QueryRow(f.ctx, `SELECT sum(r.cash_amount_minor),sum(b.remaining_minor) FROM configuration.advertising_accounting_receipts r JOIN configuration.advertising_cash_receipt_balances b ON b.original_change_id=r.change_id WHERE r.tenant_id=$1`, f.a.TenantID).Scan(&cashTotal, &balanceTotal); err != nil || cashTotal != wantCash || balanceTotal != cashTotal {
				t.Fatal("netting created or lost cash", cashTotal, balanceTotal, err)
			}
		})
		return
	}
	t.Run("unclaimed-advertising-blocks-an-existing-period", func(t *testing.T) {
		additional := req
		additional.ChangeID, additional.RemittanceReference, additional.BankMovementReference = advertisingChange(f.a.TenantID+"extra-credit"), "remittance-extra", "bank-credit-extra"
		if _, err := cash.Apply(f.ctx, additional, guard, guard); err != nil {
			t.Fatal(err)
		}
		payable(false)
		if _, err := rebuildRetainedStatement(f.ctx, one, f.a.TenantID, "IN", stored); !errors.Is(err, ErrIncomplete) {
			t.Fatal("retained fallback silently omitted an unattributed credit", err)
		}
	})
}

func advertisingChange(value string) string {
	h := sha256.Sum256([]byte(value))
	return "change-" + hex.EncodeToString(h[:])
}

func franchiseZeroCashSource(z adreconciliation.ZeroCashReceipt) adcashevidence.ZeroCashSource {
	return adcashevidence.ZeroCashSource{Kind: "ZERO_CASH_SETTLEMENT", PublisherAuthorityID: z.PublisherAuthorityID, PublisherSettlementReference: z.PublisherSettlementReference, AccountAuthorityID: z.AccountAuthorityID, AccountConfirmationReference: z.AccountConfirmationReference, PublisherEvidenceSHA256: z.PublisherEvidenceSHA256, AccountEvidenceSHA256: z.AccountEvidenceSHA256, GrossAmountMinor: z.GrossAmountMinor, PublisherFinalizedAtUS: z.PublisherFinalizedAt.UnixMicro(), AccountFinalizedAtUS: z.AccountFinalizedAt.UnixMicro()}
}

func franchiseSplitCreditSource(s adreconciliation.SplitCreditReceipt) adcashevidence.SplitCreditSource {
	return adcashevidence.SplitCreditSource{Kind: "SPLIT_CREDIT_SETTLEMENT", PublisherAuthorityID: s.PublisherAuthorityID, PublisherRemittanceReference: s.PublisherRemittanceReference, AccountAuthorityID: s.AccountAuthorityID, AccountConfirmationReference: s.AccountConfirmationReference,
		PublisherEvidenceSHA256: s.PublisherEvidenceSHA256, AccountEvidenceSHA256: s.AccountEvidenceSHA256, CashAmountMinor: s.CashAmountMinor, GrossAmountMinor: s.GrossAmountMinor, CreditCount: int64(len(s.Credits)), PublisherFinalizedAtUS: s.PublisherFinalizedAt.UnixMicro(), AccountFinalizedAtUS: s.AccountFinalizedAt.UnixMicro()}
}

type franchiseAdvertisingEvidence struct {
	now           time.Time
	claims        adcashevidence.GeographicClaims
	splitOriginal bool
	realHashes    bool
}

func (r *franchiseAdvertisingEvidence) ReadRemittance(_ context.Context, l adcashevidence.Lookup) (adcashevidence.Remittance, error) {
	v := adcashevidence.Remittance{Scope: l.Scope, AuthorityID: "remittance-source", Reference: l.Reference, Currency: "INR", AmountMinor: 20000000, FinalizedAt: r.now.Add(-time.Hour), ObservedAt: time.Now(), EvidenceSHA256: strings.Repeat("a", 64)}
	if r.realHashes {
		h, err := adcashevidence.RemittanceFingerprint(v)
		v.EvidenceSHA256 = h
		return v, err
	}
	return v, nil
}
func (r *franchiseAdvertisingEvidence) ReadBankMovement(_ context.Context, l adcashevidence.Lookup) (adcashevidence.BankMovement, error) {
	amount, settled := int64(20000000), r.now.Add(-30*time.Minute)
	if l.Reference == "bank-credit-netted" {
		amount, settled = 3000000, r.now.Add(-5*time.Minute)
	}
	v := adcashevidence.BankMovement{Scope: l.Scope, AuthorityID: "bank-source", Reference: l.Reference, RemittanceAuthorityID: "remittance-source", RemittanceReference: strings.Replace(l.Reference, "bank-credit-", "remittance-", 1), Currency: "INR", AmountMinor: amount, SettledAt: settled, ObservedAt: time.Now(), EvidenceSHA256: strings.Repeat("b", 64)}
	if r.realHashes {
		h, err := adcashevidence.BankMovementFingerprint(v)
		v.EvidenceSHA256 = h
		return v, err
	}
	return v, nil
}

func (r *franchiseAdvertisingEvidence) ReadNettedRemittance(_ context.Context, l adcashevidence.Lookup) (adcashevidence.NettedRemittance, error) {
	claims := adcashevidence.NettedRemittanceClaims{Scope: l.Scope, AuthorityID: "remittance-source", Reference: l.Reference, Currency: "INR",
		AmountMinor: 3000000, GrossAmountMinor: 5000000, FinalizedAt: r.now.Add(-10 * time.Minute),
		Deductions: []adcashevidence.NettingDeduction{{OriginalRemittanceReference: "remittance-original", Reference: "correction-netting-one", AmountMinor: 2000000, FinalizedAt: r.now.Add(-15 * time.Minute)}},
	}
	digest, err := adcashevidence.NettedRemittanceFingerprint(claims)
	return adcashevidence.NettedRemittance{NettedRemittanceClaims: claims, ObservedAt: time.Now(), EvidenceSHA256: digest}, err
}
func (r *franchiseAdvertisingEvidence) ReadSplitRemittance(_ context.Context, l adcashevidence.Lookup) (adcashevidence.SplitRemittance, error) {
	v := adcashevidence.SplitRemittanceClaims{Scope: l.Scope, AuthorityID: "remittance-source", Reference: l.Reference, Currency: "INR", AmountMinor: 3000000, GrossAmountMinor: 5000000, FinalizedAt: r.now.Add(-10 * time.Minute),
		Transfers:  []adcashevidence.SplitTransfer{{Reference: "franchise-split-transfer-a", AmountMinor: 1800000, IssuedAt: r.now.Add(-11 * time.Minute)}, {Reference: "franchise-split-transfer-b", AmountMinor: 1200000, IssuedAt: r.now.Add(-11 * time.Minute)}},
		Deductions: []adcashevidence.NettingDeduction{{OriginalRemittanceReference: "remittance-original", Reference: "split-franchise-correction", AmountMinor: 2000000, FinalizedAt: r.now.Add(-15 * time.Minute)}}}
	if l.Reference == "remittance-original" {
		v.AmountMinor, v.GrossAmountMinor, v.FinalizedAt = 20000000, 20000000, r.now.Add(-time.Hour)
		v.Transfers = []adcashevidence.SplitTransfer{{Reference: "franchise-split-transfer-a", AmountMinor: 12000000, IssuedAt: r.now.Add(-61 * time.Minute)}, {Reference: "franchise-split-transfer-b", AmountMinor: 8000000, IssuedAt: r.now.Add(-61 * time.Minute)}}
		v.Deductions = []adcashevidence.NettingDeduction{}
	}
	h, e := adcashevidence.SplitRemittanceFingerprint(v)
	return adcashevidence.SplitRemittance{SplitRemittanceClaims: v, ObservedAt: time.Now(), EvidenceSHA256: h}, e
}
func (r *franchiseAdvertisingEvidence) ReadSplitCreditConfirmation(ctx context.Context, l adcashevidence.Lookup) (adcashevidence.SplitCreditConfirmation, error) {
	ref, at := "split-current-remittance", r.now.Add(-5*time.Minute)
	if l.Reference == "franchise-original-split-confirmation" {
		ref, at = "remittance-original", r.now.Add(-30*time.Minute)
	}
	p, _ := r.ReadSplitRemittance(ctx, adcashevidence.Lookup{Scope: l.Scope, Reference: ref})
	v := adcashevidence.SplitCreditConfirmationClaims{Scope: l.Scope, AuthorityID: "bank-source", Reference: l.Reference, PublisherAuthorityID: p.AuthorityID, PublisherRemittanceReference: p.Reference, PublisherEvidenceSHA256: p.EvidenceSHA256,
		Currency: "INR", AmountMinor: p.AmountMinor, FinalizedAt: at, Credits: []adcashevidence.SplitCredit{{TransferReference: p.Transfers[0].Reference, BankMovementReference: "franchise-split-credit-a", AmountMinor: p.Transfers[0].AmountMinor, SettledAt: at.Add(-time.Minute)},
			{TransferReference: p.Transfers[1].Reference, BankMovementReference: "franchise-split-credit-b", AmountMinor: p.Transfers[1].AmountMinor, SettledAt: at.Add(-time.Minute)}}}
	h, e := adcashevidence.SplitCreditConfirmationFingerprint(v)
	return adcashevidence.SplitCreditConfirmation{SplitCreditConfirmationClaims: v, ObservedAt: time.Now(), EvidenceSHA256: h}, e
}
func (r *franchiseAdvertisingEvidence) ReadZeroCashSettlement(_ context.Context, l adcashevidence.Lookup) (adcashevidence.ZeroCashSettlement, error) {
	v := adcashevidence.ZeroCashClaims{Scope: l.Scope, AuthorityID: "remittance-source", Reference: l.Reference, Currency: "INR", AmountMinor: 0, GrossAmountMinor: 2000000, FinalizedAt: r.now.Add(-10 * time.Minute), Deductions: []adcashevidence.NettingDeduction{{OriginalRemittanceReference: "remittance-original", Reference: "zero-franchise-correction", AmountMinor: 2000000, FinalizedAt: r.now.Add(-15 * time.Minute)}}}
	digest, err := adcashevidence.ZeroCashFingerprint(v)
	return adcashevidence.ZeroCashSettlement{ZeroCashClaims: v, ObservedAt: time.Now(), EvidenceSHA256: digest}, err
}
func (r *franchiseAdvertisingEvidence) ReadNonCashConfirmation(ctx context.Context, l adcashevidence.Lookup) (adcashevidence.NonCashConfirmation, error) {
	p, _ := r.ReadZeroCashSettlement(ctx, adcashevidence.Lookup{Scope: l.Scope, Reference: "zero-current-remittance"})
	v := adcashevidence.NonCashConfirmationClaims{Scope: l.Scope, AuthorityID: "bank-source", Reference: l.Reference, Basis: "FULLY_OFFSET_NO_TRANSFER", PublisherAuthorityID: p.AuthorityID, PublisherSettlementReference: p.Reference, PublisherEvidenceSHA256: p.EvidenceSHA256, Currency: "INR", CashAmountMinor: 0, FinalizedAt: r.now.Add(-5 * time.Minute)}
	digest, err := adcashevidence.NonCashConfirmationFingerprint(v)
	return adcashevidence.NonCashConfirmation{NonCashConfirmationClaims: v, ObservedAt: time.Now(), EvidenceSHA256: digest}, err
}
func (r *franchiseAdvertisingEvidence) ReadPublisherAdjustment(ctx context.Context, l adcashevidence.Lookup) (adcashevidence.PublisherAdjustment, error) {
	v, _ := r.ReadRemittance(ctx, l)
	v.AmountMinor, v.FinalizedAt = 2000000, r.now.Add(-10*time.Minute)
	result := adcashevidence.PublisherAdjustment{Remittance: v, OriginalRemittanceReference: "remittance-original"}
	digest, err := adcashevidence.PublisherAdjustmentFingerprint(result.CanonicalClaims())
	result.EvidenceSHA256 = digest
	return result, err
}
func (r *franchiseAdvertisingEvidence) ReadBankDebit(ctx context.Context, l adcashevidence.Lookup) (adcashevidence.BankDebit, error) {
	v, _ := r.ReadBankMovement(ctx, l)
	v.AmountMinor, v.RemittanceReference, v.SettledAt = 2000000, "adjustment-one", r.now.Add(-10*time.Minute)
	result := adcashevidence.BankDebit{BankMovement: v, OriginalBankMovementReference: "bank-credit-original"}
	if r.splitOriginal {
		result.OriginalBankMovementReference = "franchise-split-credit-a"
	}
	digest, err := adcashevidence.BankDebitFingerprint(result.CanonicalClaims())
	result.EvidenceSHA256 = digest
	return result, err
}
func (r *franchiseAdvertisingEvidence) ReadGeographicAllocation(_ context.Context, _ adcashevidence.Lookup) (adcashevidence.GeographicAllocation, error) {
	digest, err := adcashevidence.GeographicFingerprint(r.claims)
	return adcashevidence.GeographicAllocation{GeographicClaims: r.claims, ObservedAt: time.Now(), EvidenceSHA256: digest}, err
}
