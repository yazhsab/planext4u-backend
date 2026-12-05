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
	"strconv"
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

func TestPostgresAdvertisingCashAdjustmentSignedBridgesAndStartup(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "ADVERTISING_CASH_ADJUSTMENTS_DATABASE_TEST_URL")
	pool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	const adjustFlag = "ADVERTISING_CASH_ADJUSTMENTS_ENABLED"
	for _, env := range []advertisingCashEnv{
		{adjustFlag: "true"}, {adjustFlag: "true", advertisingCashFlag: "false"},
		{adjustFlag: "True"}, {adjustFlag: " true"}, {adjustFlag: "0"},
	} {
		if client, scopes, err := configureAdvertisingCash(env.lookup, true); client != nil || scopes != nil || err == nil {
			t.Fatal("adjustment flag accepted a noncanonical value or absent cash reconciliation")
		}
	}

	env := advertisingCashTestEnvironment(t)
	scope := advertisingCashTestScope()
	scope.TenantID = uuid.NewString()
	env[advertisingCashScopeJSON] = advertisingCashTestBindings(t, scope)
	const remittanceRef, creditRef = "issued-remittance-91", "settled-credit-92"
	const total, partial int64 = 9007199254740993, 37
	const remainder = total - partial
	creditFinalizedAt := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Microsecond)
	creditSettledAt := creditFinalizedAt.Add(time.Hour)
	adjustmentFinalizedAt := creditFinalizedAt.Add(24 * time.Hour)
	debitSettledAt := adjustmentFinalizedAt.Add(time.Hour)
	type fact struct {
		amount    int64
		publisher string
	}
	adjustments := map[string]fact{
		"adjustment-partial":   {amount: partial},
		"adjustment-remainder": {amount: remainder},
		"adjustment-excess":    {amount: 1},
	}
	debits := map[string]fact{
		"debit-partial":   {amount: partial, publisher: "adjustment-partial"},
		"debit-remainder": {amount: remainder, publisher: "adjustment-remainder"},
		"debit-excess":    {amount: 1, publisher: "adjustment-excess"},
	}
	var calls atomic.Int32
	var mismatch, outage atomic.Bool
	remittanceAuthority := env["ADVERTISING_CASH_REMITTANCE_AUTHORITY_ID"]

	// Sign exactly as independent bridge operators do. The fixture never uses
	// the client's wire types or proof implementation.
	proof := func(key []byte, message string, raw []byte) string {
		mac := hmac.New(sha256.New, key)
		fmt.Fprintf(mac, "%s\n%x", message, sha256.Sum256(raw))
		return hex.EncodeToString(mac.Sum(nil))
	}
	startBridge := func(role, keyFile, creditPath, adjustmentPath string, facts map[string]fact) *httptest.Server {
		t.Helper()
		authority := env["ADVERTISING_CASH_"+role+"_AUTHORITY_ID"]
		key, err := os.ReadFile(env[keyFile])
		if err != nil {
			t.Fatal(err)
		}
		publisher := role == "REMITTANCE"
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			path := r.URL.RequestURI()
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
			var req struct {
				Scope     adcashevidence.Scope `json:"scope"`
				Reference string               `json:"reference"`
				Authority string               `json:"authority_id"`
				Nonce     string               `json:"nonce"`
				Issued    int64                `json:"issued_at_ms"`
				Deadline  int64                `json:"deadline_ms"`
			}
			const header = "X-P4U-Ad-Cash-Proof"
			signed := proof(key, "p4u-advertising-cash-request-v1\nPOST\n"+path+"\n"+authority, body)
			now := time.Now().UTC()
			if err != nil || r.Method != http.MethodPost || (path != creditPath && path != adjustmentPath) ||
				len(r.Header.Values(header)) != 1 || !hmac.Equal([]byte(r.Header.Get(header)), []byte(signed)) ||
				json.Unmarshal(body, &req) != nil || req.Scope != scope || req.Authority != authority ||
				req.Issued > now.UnixMilli() || req.Deadline <= now.UnixMilli() || req.Deadline-req.Issued != 4000 {
				t.Error("unexpected signed adjustment lookup")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if nonce, err := hex.DecodeString(req.Nonce); err != nil || len(nonce) != 16 {
				t.Error("invalid signed adjustment nonce")
				w.WriteHeader(http.StatusForbidden)
				return
			}
			send := func(status int, raw []byte) {
				w.Header().Set(header, proof(key, "p4u-advertising-cash-response-v1\n"+signed+"\n"+strconv.Itoa(status), raw))
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Cache-Control", "no-store")
				w.WriteHeader(status)
				_, _ = w.Write(raw)
			}
			if outage.Load() && !publisher {
				send(http.StatusServiceUnavailable, nil)
				return
			}
			claims := map[string]any{
				"scope": scope, "authority_id": authority, "reference": req.Reference, "currency": "INR",
			}
			status := ""
			if path == creditPath {
				claims["amount_minor"] = total
				if publisher && req.Reference == remittanceRef {
					status = "FINAL"
					claims["finalized_at"] = creditFinalizedAt
				} else if !publisher && req.Reference == creditRef {
					status = "SETTLED_CREDIT"
					claims["settled_at"] = creditSettledAt
					claims["remittance_authority_id"] = remittanceAuthority
					claims["remittance_reference"] = remittanceRef
				}
			} else if receipt, ok := facts[req.Reference]; ok {
				claims["amount_minor"] = receipt.amount
				if publisher {
					status = "FINAL_NEGATIVE_ADJUSTMENT"
					claims["finalized_at"] = adjustmentFinalizedAt
					claims["original_remittance_reference"] = remittanceRef
				} else {
					status = "SETTLED_DEBIT"
					claims["settled_at"] = debitSettledAt
					claims["remittance_authority_id"] = remittanceAuthority
					claims["remittance_reference"] = receipt.publisher
					claims["original_bank_movement_reference"] = creditRef
					if mismatch.Load() {
						claims["original_bank_movement_reference"] = "different-settled-credit"
					}
				}
			}
			if status == "" {
				send(http.StatusNotFound, nil)
				return
			}
			raw, err := json.Marshal(map[string]any{"status": status, "observed_at": now, "receipt": claims})
			if err != nil {
				t.Error(err)
				send(http.StatusServiceUnavailable, nil)
				return
			}
			send(http.StatusOK, raw)
		}))
		t.Cleanup(server.Close)
		return server
	}
	publisher := startBridge("REMITTANCE", advertisingCashRemitKeyFile,
		"/v1/advertising-cash/remittances/lookup", "/v1/advertising-cash/publisher-adjustments/lookup", adjustments)
	bank := startBridge("BANK", advertisingCashBankKeyFile,
		"/v1/advertising-cash/bank-movements/lookup", "/v1/advertising-cash/bank-debits/lookup", debits)
	env[advertisingCashRemitURL], env["ADVERTISING_CASH_BANK_BASE_URL"] = publisher.URL, bank.URL
	for _, flag := range []string{"", "false", "true"} {
		env[adjustFlag] = flag
		client, scopes, err := configureAdvertisingCash(env.lookup, true)
		if err != nil || client == nil || scopes == nil {
			t.Fatalf("configure exact synthetic bridges with adjustment flag %q: %v", flag, err)
		}
		t.Cleanup(client.CloseIdleConnections)
		binding, ok := scopes(scope.TenantID, scope.CountryCode)
		if !ok || binding.Scope != scope || binding.AdjustmentsEnabled != (flag == "true") {
			t.Fatalf("wrong scoped capability for flag %q: %+v", flag, binding)
		}
		if _, ok := scopes(scope.TenantID, "NG"); ok {
			t.Fatal("another country inherited adjustment settings")
		}
	}
	client, _, err := configureAdvertisingCash(env.lookup, true)
	if err != nil || client == nil {
		t.Fatal(err)
	}
	t.Cleanup(client.CloseIdleConnections)
	service := adreconciliation.NewService(pool, client)
	if _, err := root.Exec(ctx, `GRANT UPDATE (amount_minor) ON configuration.advertising_cash_adjustments TO planext4u_admin_runtime`); err != nil {
		t.Fatal(err)
	}
	if err := service.Ready(ctx); !errors.Is(err, adreconciliation.ErrForbidden) {
		t.Fatalf("readiness accepted an adjustment ledger with a mutable amount: %v", err)
	}
	if _, err := root.Exec(ctx, `REVOKE UPDATE (amount_minor) ON configuration.advertising_cash_adjustments FROM planext4u_admin_runtime`); err != nil {
		t.Fatal(err)
	}
	if err := service.Ready(ctx); err != nil || !service.SupportsAdjustments() || calls.Load() != 0 {
		t.Fatalf("readiness must validate restricted ledger access without contacting the bridges: %v", err)
	}

	guard := func(context.Context, pgx.Tx) error { return nil }
	var approvals int
	finalize := func(context.Context, pgx.Tx) error { approvals++; return nil }
	changeID := func(letter string) string { return "change-" + strings.Repeat(letter, 64) }
	original := adreconciliation.ApplyRequest{
		ChangeID: changeID("a"), TenantID: scope.TenantID, CountryCode: scope.CountryCode,
		Provider: scope.Provider, PublisherID: scope.PublisherID, SettlementAccountID: scope.SettlementAccountID,
		RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Record a synthetic settled advertising payment",
		RemittanceReference: remittanceRef, BankMovementReference: creditRef,
	}
	credit, err := service.Apply(ctx, original, guard, finalize)
	if err != nil || credit.AmountMinor != total || approvals != 1 || calls.Load() != 2 {
		t.Fatalf("initial signed credit failed: %+v, %v", credit, err)
	}
	adjustmentRequest := func(letter, name string) adreconciliation.ApplyAdjustmentRequest {
		req := original
		req.ChangeID, req.Reason = changeID(letter), "Record a synthetic settled adjustment"
		req.RemittanceReference, req.BankMovementReference = "adjustment-"+name, "debit-"+name
		return adreconciliation.ApplyAdjustmentRequest{ApplyRequest: req, OriginalChangeID: original.ChangeID}
	}
	assertBalance := func(adjusted int64, expectedReceipts int) {
		t.Helper()
		rows, err := service.List(ctx, scope.TenantID, scope.CountryCode, "", 10, guard)
		if err != nil || len(rows) != 1 || rows[0].AmountMinor != total || rows[0].AdjustedAmountMinor != adjusted {
			t.Fatalf("invalid signed credit balance: %+v, %v", rows, err)
		}
		rows, err = service.ListAdjustments(ctx, scope.TenantID, scope.CountryCode, original.ChangeID, "", 10, guard)
		if err != nil || len(rows) != expectedReceipts {
			t.Fatalf("invalid signed adjustment receipts: %+v, %v", rows, err)
		}
	}

	first := adjustmentRequest("b", "partial")
	foreign := first
	foreign.TenantID = uuid.NewString()
	if _, err := service.ApplyAdjustment(ctx, foreign, guard, finalize); !errors.Is(err, adreconciliation.ErrEvidence) || calls.Load() != 2 || approvals != 1 {
		t.Fatalf("foreign original reached the bridge or approval: %v", err)
	}
	mismatch.Store(true)
	if _, err := service.ApplyAdjustment(ctx, first, guard, finalize); !errors.Is(err, adreconciliation.ErrEvidence) || approvals != 1 || calls.Load() != 4 {
		t.Fatalf("independently signed but mislinked debit reached approval: %v", err)
	}
	mismatch.Store(false)
	outage.Store(true)
	if _, err := service.ApplyAdjustment(ctx, first, guard, finalize); !errors.Is(err, adreconciliation.ErrUnavailable) || approvals != 1 || calls.Load() != 6 {
		t.Fatalf("bank outage reached approval: %v", err)
	}
	assertBalance(0, 0)
	outage.Store(false)
	firstReceipt, err := service.ApplyAdjustment(ctx, first, guard, finalize)
	if err != nil || firstReceipt.AmountMinor != partial || firstReceipt.Currency != "INR" ||
		!firstReceipt.RemittanceFinalizedAt.Equal(adjustmentFinalizedAt) || !firstReceipt.BankSettledAt.Equal(debitSettledAt) ||
		firstReceipt.RemittanceEvidenceSHA256 == "" || firstReceipt.BankEvidenceSHA256 == "" || approvals != 2 || calls.Load() != 8 {
		t.Fatalf("partial adjustment failed: %+v, %v", firstReceipt, err)
	}
	assertBalance(partial, 1)

	duplicate := first
	duplicate.ChangeID = changeID("c")
	if _, err := service.ApplyAdjustment(ctx, duplicate, guard, finalize); !errors.Is(err, adreconciliation.ErrConflict) || approvals != 2 {
		t.Fatalf("used publisher adjustment and bank debit were accepted again: %v", err)
	}
	final := adjustmentRequest("d", "remainder")
	failure := errors.New("synthetic approval storage failure")
	if _, err := service.ApplyAdjustment(ctx, final, guard, func(context.Context, pgx.Tx) error { return failure }); !errors.Is(err, failure) {
		t.Fatalf("expected failure from approval finalization, got %v", err)
	}
	assertBalance(partial, 1)
	finalReceipt, err := service.ApplyAdjustment(ctx, final, guard, finalize)
	if err != nil || finalReceipt.AmountMinor != remainder || approvals != 3 {
		t.Fatalf("exact remaining adjustment did not commit after retry: %+v, %v", finalReceipt, err)
	}
	assertBalance(total, 2)
	if _, err := service.ApplyAdjustment(ctx, adjustmentRequest("e", "excess"), guard, finalize); !errors.Is(err, adreconciliation.ErrEvidence) || approvals != 3 {
		t.Fatalf("settled debit exceeded the original credit: %v", err)
	}
	assertBalance(total, 2)

	publisher.Close()
	bank.Close()
	beforeReplay := calls.Load()
	if replay, err := service.ApplyAdjustment(ctx, final, guard, finalize); err != nil || replay != finalReceipt || approvals != 3 || calls.Load() != beforeReplay {
		t.Fatalf("exact adjustment replay required the unavailable bridges: %+v, %v", replay, err)
	}
	if replay, err := service.Apply(ctx, original, guard, finalize); err != nil || replay != credit || approvals != 3 || calls.Load() != beforeReplay {
		t.Fatalf("original immutable credit changed after adjustment: %+v, %v", replay, err)
	}
}
