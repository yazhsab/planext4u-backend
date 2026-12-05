//go:build integration

package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
	"github.com/yazhsab/planext4u-backend/internal/adreconciliation"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

func TestPostgresAdvertisingCashSignedBridgesAndStartup(t *testing.T) {
	testAdvertisingCashSignedStartup(t, false)
}

func TestPostgresAdvertisingNettingSignedBridgesAndStartup(t *testing.T) {
	testAdvertisingCashSignedStartup(t, true)
}

func TestPostgresAdvertisingZeroCashSignedBridgesAndStartup(t *testing.T) {
	testAdvertisingCashSignedStartup(t, false, true)
}

func TestPostgresAdvertisingSplitCreditSignedBridgesAndStartup(t *testing.T) {
	testAdvertisingCashSignedStartup(t, false, false, true)
}

func TestPostgresAdvertisingSplitDebitSignedBridgesAndStartup(t *testing.T) {
	testAdvertisingCashSignedStartup(t, false, false, false, true)
}

func testAdvertisingCashSignedStartup(t *testing.T, netting bool, zeroMode ...bool) {
	zeroCash := len(zeroMode) > 0 && zeroMode[0]
	splitCredits := len(zeroMode) > 1 && zeroMode[1]
	splitDebits := len(zeroMode) > 2 && zeroMode[2]

	ctx, root := integrationfixture.Database(t, "ADVERTISING_CASH_DATABASE_TEST_URL")
	pool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	env := advertisingCashTestEnvironment(t)
	scope := advertisingCashTestScope()
	scope.TenantID = uuid.NewString()
	env[advertisingCashScopeJSON] = advertisingCashTestBindings(t, scope)
	if zeroCash {
		env["ADVERTISING_ZERO_CASH_SETTLEMENTS_ENABLED"] = "true"
	}
	if netting {
		env["ADVERTISING_CASH_NETTING_ENABLED"] = "true"
	}
	if splitCredits {
		env["ADVERTISING_SPLIT_CREDIT_SETTLEMENTS_ENABLED"] = "true"
	}
	if splitDebits {
		env["ADVERTISING_SPLIT_CREDIT_DEBITS_ENABLED"] = "true"
	}
	const remittanceRef, bankRef = "final-payment-721", "settled-credit-511"
	const netRemittanceRef, netBankRef = "net-payment-722", "net-credit-512"
	const zeroPublisherRef, zeroAccountRef = "zero-payment-723", "zero-confirmation-513"
	const splitPublisherRef, splitAccountRef = "split-payment-724", "split-confirmation-514"
	const splitPublisherDebit, splitBankDebit = "startup-publisher-debit", "startup-bank-debit"
	const amount int64 = 9007199254740993
	var badBankProof atomic.Bool
	var calls atomic.Int32
	finalizedAt := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Microsecond)
	settledAt := finalizedAt.Add(time.Hour)
	remittanceAuthority := env["ADVERTISING_CASH_REMITTANCE_AUTHORITY_ID"]

	// Fixed-order canonical JSON is constructed independently of the evidence
	// fingerprint helper, including its distinct non-cash status namespace.
	scopeJSON, _ := json.Marshal(scope)
	publisherJSON := []byte(fmt.Sprintf(`{"scope":%s,"authority_id":%q,"reference":%q,"currency":"INR","amount_minor":0,"gross_amount_minor":50000,"deductions":[{"original_remittance_reference":%q,"reference":"zero-correction-001","amount_minor":50000,"finalized_at":%q}],"finalized_at":%q}`,
		scopeJSON, remittanceAuthority, zeroPublisherRef, remittanceRef, finalizedAt.Add(2*time.Hour).Format(time.RFC3339Nano), finalizedAt.Add(4*time.Hour).Format(time.RFC3339Nano)))
	publisherDigest := sha256.Sum256(append([]byte("p4u-advertising-cash-evidence-v1\nFINAL_ZERO_CASH_SETTLEMENT\n"), publisherJSON...))
	splitPublisherJSON := []byte(fmt.Sprintf(`{"scope":%s,"authority_id":%q,"reference":%q,"currency":"INR","amount_minor":70000,"gross_amount_minor":120000,"transfers":[{"reference":"startup-transfer-a","amount_minor":40000,"issued_at":%q},{"reference":"startup-transfer-b","amount_minor":30000,"issued_at":%q}],"deductions":[{"original_remittance_reference":%q,"reference":"startup-split-correction","amount_minor":50000,"finalized_at":%q}],"finalized_at":%q}`,
		scopeJSON, remittanceAuthority, splitPublisherRef, finalizedAt.Add(3*time.Hour).Format(time.RFC3339Nano), finalizedAt.Add(4*time.Hour).Format(time.RFC3339Nano), remittanceRef, finalizedAt.Add(2*time.Hour).Format(time.RFC3339Nano), finalizedAt.Add(4*time.Hour).Format(time.RFC3339Nano)))
	splitPublisherDigest := sha256.Sum256(append([]byte("p4u-advertising-cash-evidence-v1\nFINAL_SPLIT_REMITTANCE\n"), splitPublisherJSON...))
	debitPublisherJSON := []byte(fmt.Sprintf(`{"scope":%s,"authority_id":%q,"reference":%q,"currency":"INR","amount_minor":10000,"finalized_at":%q,"original_remittance_reference":%q}`, scopeJSON, remittanceAuthority, splitPublisherDebit, finalizedAt.Add(6*time.Hour).Format(time.RFC3339Nano), splitPublisherRef))
	debitPublisherDigest := sha256.Sum256(append([]byte("p4u-advertising-cash-evidence-v1\nFINAL_NEGATIVE_ADJUSTMENT\n"), debitPublisherJSON...))
	// Model a bridge using the documented wire protocol independently of the
	// client implementation, with an exact synthetic source fact per authority.
	proof := func(key []byte, message string, raw []byte) string {
		mac := hmac.New(sha256.New, key)
		fmt.Fprintf(mac, "%s\n%x", message, sha256.Sum256(raw))
		return hex.EncodeToString(mac.Sum(nil))
	}
	start := func(role, path, keyFile, reference, status string) *httptest.Server {
		t.Helper()
		authority := env["ADVERTISING_CASH_"+role+"_AUTHORITY_ID"]
		key, err := os.ReadFile(env[keyFile])
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
			var request struct {
				Scope     adcashevidence.Scope `json:"scope"`
				Reference string               `json:"reference"`
				Authority string               `json:"authority_id"`
				Nonce     string               `json:"nonce"`
				Issued    int64                `json:"issued_at_ms"`
				Deadline  int64                `json:"deadline_ms"`
			}
			const header = "X-P4U-Ad-Cash-Proof"
			actualPath := r.URL.RequestURI()
			nettedLookup := netting && (actualPath == "/v1/advertising-cash/netted-remittances/lookup" ||
				role == "BANK" && bytesContainsReference(body, netBankRef))
			zeroLookup := zeroCash && (actualPath == "/v1/advertising-cash/zero-cash-settlements/lookup" || actualPath == "/v1/advertising-cash/non-cash-confirmations/lookup")
			splitLookup := (splitCredits || splitDebits) && (actualPath == "/v1/advertising-cash/split-remittances/lookup" || actualPath == "/v1/advertising-cash/split-credit-confirmations/lookup")
			debitLookup := splitDebits && (actualPath == "/v1/advertising-cash/publisher-adjustments/lookup" || actualPath == "/v1/advertising-cash/bank-debits/lookup")
			expectedPath, expectedRef := path, reference
			if nettedLookup {
				if role == "REMITTANCE" {
					expectedPath, expectedRef = "/v1/advertising-cash/netted-remittances/lookup", netRemittanceRef
				} else {
					expectedRef = netBankRef
				}
			}
			if zeroLookup {
				if role == "REMITTANCE" {
					expectedPath, expectedRef = "/v1/advertising-cash/zero-cash-settlements/lookup", zeroPublisherRef
				} else {
					expectedPath, expectedRef = "/v1/advertising-cash/non-cash-confirmations/lookup", zeroAccountRef
				}
			}
			if splitLookup {
				if role == "REMITTANCE" {
					expectedPath, expectedRef = "/v1/advertising-cash/split-remittances/lookup", splitPublisherRef
				} else {
					expectedPath, expectedRef = "/v1/advertising-cash/split-credit-confirmations/lookup", splitAccountRef
				}
			}
			if debitLookup {
				if role == "REMITTANCE" {
					expectedPath, expectedRef = "/v1/advertising-cash/publisher-adjustments/lookup", splitPublisherDebit
				} else {
					expectedPath, expectedRef = "/v1/advertising-cash/bank-debits/lookup", splitBankDebit
				}
			}
			signed := proof(key, "p4u-advertising-cash-request-v1\nPOST\n"+actualPath+"\n"+authority, body)
			now := time.Now().UTC()
			if err != nil || r.Method != http.MethodPost || actualPath != expectedPath ||
				len(r.Header.Values(header)) != 1 || !hmac.Equal([]byte(r.Header.Get(header)), []byte(signed)) ||
				json.Unmarshal(body, &request) != nil || request.Scope != scope || request.Authority != authority ||
				request.Reference != expectedRef || request.Issued > now.UnixMilli() ||
				request.Deadline <= now.UnixMilli() || request.Deadline-request.Issued != 4000 {
				t.Error("unexpected signed advertising evidence lookup")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if nonce, err := hex.DecodeString(request.Nonce); err != nil || len(nonce) != 16 {
				t.Error("invalid signed lookup nonce")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			claims := map[string]any{
				"scope": scope, "authority_id": authority, "reference": expectedRef, "currency": "INR", "amount_minor": amount,
			}
			responseStatus := status
			if role == "REMITTANCE" {
				claims["finalized_at"] = finalizedAt
			} else {
				claims["settled_at"] = settledAt
				claims["remittance_authority_id"] = remittanceAuthority
				claims["remittance_reference"] = remittanceRef
			}
			if nettedLookup {
				claims["amount_minor"] = int64(70000)
				if role == "REMITTANCE" {
					responseStatus = "FINAL_NETTED_REMITTANCE"
					claims["finalized_at"] = finalizedAt.Add(4 * time.Hour)
					claims["gross_amount_minor"] = int64(120000)
					claims["deductions"] = []map[string]any{{"original_remittance_reference": remittanceRef,
						"reference": "net-correction-001", "amount_minor": int64(50000), "finalized_at": finalizedAt.Add(2 * time.Hour)}}
				} else {
					claims["remittance_reference"] = netRemittanceRef
					claims["settled_at"] = settledAt.Add(4 * time.Hour)
				}
			}
			var receipt any = claims
			if zeroLookup {
				if role == "REMITTANCE" {
					responseStatus = "FINAL_ZERO_CASH_SETTLEMENT"
					receipt = json.RawMessage(publisherJSON)
				} else {
					responseStatus = "FINAL_NON_CASH_CONFIRMATION"
					receipt = map[string]any{"scope": scope, "authority_id": authority, "reference": zeroAccountRef, "basis": "FULLY_OFFSET_NO_TRANSFER", "publisher_authority_id": remittanceAuthority,
						"publisher_settlement_reference": zeroPublisherRef, "publisher_evidence_sha256": hex.EncodeToString(publisherDigest[:]), "currency": "INR", "cash_amount_minor": 0, "finalized_at": finalizedAt.Add(5 * time.Hour)}
				}
			}
			if splitLookup {
				if role == "REMITTANCE" {
					responseStatus = "FINAL_SPLIT_REMITTANCE"
					receipt = json.RawMessage(splitPublisherJSON)
				} else {
					responseStatus = "FINAL_SPLIT_CREDIT_CONFIRMATION"
					receipt = map[string]any{"scope": scope, "authority_id": authority, "reference": splitAccountRef, "publisher_authority_id": remittanceAuthority, "publisher_remittance_reference": splitPublisherRef, "publisher_evidence_sha256": hex.EncodeToString(splitPublisherDigest[:]), "currency": "INR", "amount_minor": 70000, "credits": []map[string]any{
						{"transfer_reference": "startup-transfer-a", "bank_movement_reference": "startup-credit-a", "amount_minor": 40000, "settled_at": finalizedAt.Add(4*time.Hour + 30*time.Minute)},
						{"transfer_reference": "startup-transfer-b", "bank_movement_reference": "startup-credit-b", "amount_minor": 30000, "settled_at": finalizedAt.Add(4*time.Hour + 40*time.Minute)}}, "finalized_at": finalizedAt.Add(5 * time.Hour)}
				}
			}
			if debitLookup {
				if role == "REMITTANCE" {
					responseStatus, receipt = "FINAL_NEGATIVE_ADJUSTMENT", json.RawMessage(debitPublisherJSON)
				} else {
					responseStatus = "SETTLED_DEBIT"
					receipt = map[string]any{"scope": scope, "authority_id": authority, "reference": splitBankDebit, "currency": "INR", "amount_minor": 10000, "remittance_authority_id": remittanceAuthority, "remittance_reference": splitPublisherDebit, "settled_at": finalizedAt.Add(7 * time.Hour), "original_bank_movement_reference": "startup-credit-a"}
				}
			}
			raw, err := json.Marshal(map[string]any{"status": responseStatus, "observed_at": now, "receipt": receipt})
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			signature := proof(key, "p4u-advertising-cash-response-v1\n"+signed+"\n200", raw)
			if role == "BANK" && badBankProof.Load() {
				signature = strings.Repeat("0", 64)
			}
			w.Header().Set(header, signature)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write(raw)
		}))
		t.Cleanup(server.Close)
		return server
	}
	remittance := start("REMITTANCE", "/v1/advertising-cash/remittances/lookup", advertisingCashRemitKeyFile, remittanceRef, "FINAL")
	bank := start("BANK", "/v1/advertising-cash/bank-movements/lookup", advertisingCashBankKeyFile, bankRef, "SETTLED_CREDIT")
	env[advertisingCashRemitURL], env["ADVERTISING_CASH_BANK_BASE_URL"] = remittance.URL, bank.URL
	client, bindings, err := configureAdvertisingCash(env.lookup, true)
	if err != nil || client == nil || bindings == nil {
		t.Fatalf("load exact synthetic startup settings: %v", err)
	}
	t.Cleanup(client.CloseIdleConnections)
	binding, ok := bindings(scope.TenantID, scope.CountryCode)
	if !ok || binding.Scope != scope || binding.NettingEnabled != netting || binding.ZeroCashEnabled != zeroCash || binding.SplitCreditsEnabled != splitCredits || binding.SplitDebitsEnabled != splitDebits {
		t.Fatal("startup did not bind the synthetic settlement scope")
	}
	service := adreconciliation.NewService(pool, client)
	if err := service.Ready(ctx); err != nil || calls.Load() != 0 {
		t.Fatalf("restricted runtime readiness must avoid evidence authorities: %v", err)
	}
	if netting {
		if err := service.ReadyNetting(ctx); err != nil || calls.Load() != 0 {
			t.Fatal("restricted netting readiness contacted a remote authority or missed owner grants", err)
		}
	}
	if zeroCash {
		if err := service.ReadyZeroCash(ctx); err != nil || calls.Load() != 0 {
			t.Fatal("zero-cash startup contacted a source or missed owner grants", err)
		}
	}
	if splitCredits {
		if err := service.ReadySplitCredits(ctx); err != nil || calls.Load() != 0 {
			t.Fatal("split startup contacted evidence authorities or missed fences", err)
		}
	}
	if splitDebits {
		if err := service.ReadySplitCreditAdjustments(ctx); err != nil || calls.Load() != 0 {
			t.Fatal("physical split debit startup contacted evidence or missed the owner cohort", err)
		}
	}
	request := adreconciliation.ApplyRequest{
		ChangeID: "change-" + strings.Repeat("a", 64), TenantID: scope.TenantID, CountryCode: scope.CountryCode,
		Provider: scope.Provider, PublisherID: scope.PublisherID, SettlementAccountID: scope.SettlementAccountID,
		RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Reconcile a synthetic settled advertising payment",
		RemittanceReference: remittanceRef, BankMovementReference: bankRef,
	}
	guard := func(context.Context, pgx.Tx) error { return nil }
	var approvals int
	finalize := func(context.Context, pgx.Tx) error { approvals++; return nil }
	badBankProof.Store(true)
	if _, err := service.Apply(ctx, request, guard, finalize); !errors.Is(err, adreconciliation.ErrUnavailable) ||
		approvals != 0 || calls.Load() != 2 {
		t.Fatalf("unverified bank reply reached the approval: %v, approvals %d, calls %d", err, approvals, calls.Load())
	}
	if rows, err := service.List(ctx, scope.TenantID, scope.CountryCode, "", 1, guard); err != nil || len(rows) != 0 {
		t.Fatalf("unverified bank reply recorded a receipt: %d, %v", len(rows), err)
	}
	badBankProof.Store(false)
	receipt, err := service.Apply(ctx, request, guard, finalize)
	if err != nil || receipt.AmountMinor != amount || receipt.Currency != "INR" ||
		receipt.RemittanceAuthorityID != binding.RemittanceAuthorityID || receipt.BankAuthorityID != binding.BankAuthorityID ||
		!receipt.RemittanceFinalizedAt.Equal(finalizedAt) || !receipt.BankSettledAt.Equal(settledAt) ||
		approvals != 1 || calls.Load() != 4 {
		t.Fatalf("independently signed facts did not reconcile exactly once: %+v, %v", receipt, err)
	}

	if splitCredits || splitDebits {
		r := adreconciliation.SplitCreditRequest{ChangeID: "change-" + strings.Repeat("e", 64), TenantID: scope.TenantID, CountryCode: "IN", Provider: scope.Provider, PublisherID: scope.PublisherID, SettlementAccountID: scope.SettlementAccountID, RequestedBy: request.RequestedBy, ApprovedBy: request.ApprovedBy, Reason: "Reconcile complete independently signed split credits", PublisherRemittanceReference: splitPublisherRef, AccountConfirmationReference: splitAccountRef}
		badBankProof.Store(true)
		if _, err := service.ApplySplitCredits(ctx, r, guard, finalize); !errors.Is(err, adreconciliation.ErrUnavailable) || approvals != 1 || calls.Load() != 6 {
			t.Fatal("unsigned account bundle reached finalization", err, approvals, calls.Load())
		}
		if rows, err := service.ListSplitCredits(ctx, scope.TenantID, "IN", "", 10, guard); err != nil || len(rows) != 0 {
			t.Fatal("failed signature left split effects", rows, err)
		}
		badBankProof.Store(false)
		split, err := service.ApplySplitCredits(ctx, r, guard, finalize)
		if err != nil || split.CashAmountMinor != 70000 || split.GrossAmountMinor != 120000 || len(split.Credits) != 2 || split.PublisherEvidenceSHA256 != hex.EncodeToString(splitPublisherDigest[:]) || approvals != 2 || calls.Load() != 8 {
			t.Fatal("independent signed split bridges did not reconcile", split, err, approvals, calls.Load())
		}
		if rows, err := service.List(ctx, scope.TenantID, "IN", "", 10, guard); err != nil || len(rows) != 1 || rows[0].AmountMinor != amount {
			t.Fatal("split bundle manufactured an aggregate bank credit", rows, err)
		}
		if splitDebits {
			debitRequest := adreconciliation.ApplyAdjustmentRequest{ApplyRequest: request, OriginalChangeID: split.ChangeID}
			debitRequest.ChangeID, debitRequest.RemittanceReference, debitRequest.BankMovementReference = "change-"+strings.Repeat("f", 64), splitPublisherDebit, splitBankDebit
			badBankProof.Store(true)
			if _, err := service.ApplySplitCreditAdjustment(ctx, debitRequest, guard, finalize); !errors.Is(err, adreconciliation.ErrUnavailable) || approvals != 2 || calls.Load() != 10 {
				t.Fatal("unsigned physical debit reached finalization", err, approvals, calls.Load())
			}
			badBankProof.Store(false)
			debit, err := service.ApplySplitCreditAdjustment(ctx, debitRequest, guard, finalize)
			if err != nil || debit.AmountMinor != 10000 || debit.OriginalTransferReference != "startup-transfer-a" || debit.OriginalBankMovementReference != "startup-credit-a" || debit.RemittanceEvidenceSHA256 != hex.EncodeToString(debitPublisherDigest[:]) || approvals != 3 || calls.Load() != 12 {
				t.Fatal("signed physical debit failed independent source and child binding", debit, err, approvals, calls.Load())
			}
			remittance.Close()
			bank.Close()
			replay, err := service.ApplySplitCreditAdjustment(ctx, debitRequest, guard, finalize)
			if err != nil || !reflect.DeepEqual(debit, replay) || approvals != 3 || calls.Load() != 12 {
				t.Fatal("accepted physical debit failed exact bridge outage recovery", replay, err, approvals, calls.Load())
			}
			return
		}
		remittance.Close()
		bank.Close()
		replay, err := service.ApplySplitCredits(ctx, r, guard, finalize)
		if err != nil || !reflect.DeepEqual(split, replay) || approvals != 2 || calls.Load() != 8 {
			t.Fatal("accepted split failed exact bridge-outage recovery", replay, err, approvals, calls.Load())
		}
		return
	}
	if zeroCash {
		request := adreconciliation.ZeroCashRequest{ChangeID: "change-" + strings.Repeat("d", 64), TenantID: scope.TenantID, CountryCode: "IN", Provider: scope.Provider, PublisherID: scope.PublisherID, SettlementAccountID: scope.SettlementAccountID,
			RequestedBy: request.RequestedBy, ApprovedBy: request.ApprovedBy, Reason: "Reconcile independently confirmed no-transfer settlement", PublisherSettlementReference: zeroPublisherRef, AccountConfirmationReference: zeroAccountRef}
		badBankProof.Store(true)
		if _, err := service.ApplyZeroCash(ctx, request, guard, finalize); !errors.Is(err, adreconciliation.ErrUnavailable) || approvals != 1 || calls.Load() != 6 {
			t.Fatal("unverified no-transfer signature reached approval", err, approvals, calls.Load())
		}
		if rows, err := service.ListZeroCash(ctx, scope.TenantID, "IN", "", 10, guard); err != nil || len(rows) != 0 {
			t.Fatal("failed no-transfer verification left ledger effects", err)
		}
		badBankProof.Store(false)
		zero, err := service.ApplyZeroCash(ctx, request, guard, finalize)
		if err != nil || zero.GrossAmountMinor != 50000 || zero.PublisherEvidenceSHA256 != hex.EncodeToString(publisherDigest[:]) || approvals != 2 || calls.Load() != 8 {
			t.Fatal("independent signed no-transfer facts did not reconcile", zero, err, approvals, calls.Load())
		}
		if rows, err := service.List(ctx, scope.TenantID, "IN", "", 10, guard); err != nil || len(rows) != 1 || rows[0].AmountMinor != amount {
			t.Fatal("no-transfer accounting created a bank cash row", rows, err)
		}
		remittance.Close()
		bank.Close()
		replay, err := service.ApplyZeroCash(ctx, request, guard, finalize)
		if err != nil || !reflect.DeepEqual(replay, zero) || approvals != 2 || calls.Load() != 8 {
			t.Fatal("committed no-transfer settlement did not recover during both bridge outages", replay, err, approvals, calls.Load())
		}
		return
	}
	var netReceipt adreconciliation.NettedReceipt
	var netRequest adreconciliation.ApplyRequest
	if netting {
		netRequest = request
		netRequest.ChangeID, netRequest.RemittanceReference, netRequest.BankMovementReference = "change-"+strings.Repeat("c", 64), netRemittanceRef, netBankRef
		badBankProof.Store(true)
		if _, err := service.ApplyNettedDeposit(ctx, netRequest, guard, finalize); !errors.Is(err, adreconciliation.ErrUnavailable) || approvals != 1 || calls.Load() != 6 {
			t.Fatal("unverified bank netting evidence reached approval", err, approvals, calls.Load())
		}
		if rows, err := service.List(ctx, scope.TenantID, "IN", "", 10, guard); err != nil || len(rows) != 1 {
			t.Fatal("unverified netting changed original history", len(rows), err)
		}
		badBankProof.Store(false)
		netReceipt, err = service.ApplyNettedDeposit(ctx, netRequest, guard, finalize)
		if err != nil || netReceipt.AmountMinor != 70000 || netReceipt.GrossAmountMinor != 120000 || len(netReceipt.Deductions) != 1 ||
			netReceipt.Deductions[0].OriginalRemittanceReference != remittanceRef || netReceipt.Deductions[0].AmountMinor != 50000 || approvals != 2 || calls.Load() != 8 {
			t.Fatal("independently signed netting failed to conserve exact publisher and bank facts", netReceipt, err, approvals, calls.Load())
		}
	}
	remittance.Close()
	bank.Close()
	if netting {
		replay, err := service.ApplyNettedDeposit(ctx, netRequest, guard, finalize)
		if err != nil || !reflect.DeepEqual(replay, netReceipt) || approvals != 2 || calls.Load() != 8 {
			t.Fatal("committed netting did not recover during both bridge outages", replay, err, approvals, calls.Load())
		}
		return
	}
	replay, err := service.Apply(ctx, request, guard, finalize)
	if err != nil || replay != receipt || approvals != 1 || calls.Load() != 4 {
		t.Fatalf("committed reconciliation did not replay during bridge outage: %+v, %v", replay, err)
	}
}

func bytesContainsReference(body []byte, reference string) bool {
	var request struct {
		Reference string `json:"reference"`
	}
	return json.Unmarshal(body, &request) == nil && request.Reference == reference
}
