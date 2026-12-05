//go:build integration

package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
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

func TestPostgresAdvertisingFeeTaxSignedBridgesAndStartup(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "ADVERTISING_FEE_TAX_STARTUP_DATABASE_TEST_URL")
	pool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	env := advertisingCashTestEnvironment(t)
	env["ADVERTISING_FEE_TAX_STATEMENTS_ENABLED"] = "true"
	scope := advertisingCashTestScope()
	scope.TenantID = uuid.NewString()
	env[advertisingCashScopeJSON] = advertisingCashTestBindings(t, scope)
	pubID, bankID := env["ADVERTISING_CASH_REMITTANCE_AUTHORITY_ID"], env["ADVERTISING_CASH_BANK_AUTHORITY_ID"]
	now := time.Now().UTC()
	p := adcashevidence.Remittance{Scope: scope, AuthorityID: pubID, Reference: "original-remittance", Currency: "INR", AmountMinor: 1000000, FinalizedAt: now.Add(-4 * time.Hour), ObservedAt: now}
	p.EvidenceSHA256, _ = adcashevidence.RemittanceFingerprint(p)
	b := adcashevidence.BankMovement{Scope: scope, AuthorityID: bankID, Reference: "original-credit", RemittanceAuthorityID: pubID, RemittanceReference: p.Reference, Currency: "INR", AmountMinor: p.AmountMinor, SettledAt: now.Add(-3 * time.Hour), ObservedAt: now}
	b.EvidenceSHA256, _ = adcashevidence.BankMovementFingerprint(b)
	pc := adcashevidence.FeeTaxStatementClaims{Scope: scope, AuthorityID: pubID, Reference: "signed-fee-statement", Currency: "INR", GrossAmountMinor: 1002360, FinalizedAt: now.Add(-2 * time.Hour),
		Original: adcashevidence.FeeTaxSource{Kind: "CASH_RECEIPT", PublisherAuthorityID: pubID, PublisherReference: p.Reference, PublisherEvidenceSHA256: p.EvidenceSHA256, AccountAuthorityID: bankID, AccountReference: b.Reference, AccountEvidenceSHA256: b.EvidenceSHA256, CashAmountMinor: p.AmountMinor, AccountingAmountMinor: p.AmountMinor, CreditCount: 1, PublisherFinalizedAt: p.FinalizedAt, AccountFinalizedAt: b.SettledAt},
		Charges:  []adcashevidence.FeeTaxCharge{{Reference: "fee", Kind: "FEE", Treatment: "EXPENSE", DocumentReference: "private-fee-document", AmountMinor: 2000, AssessedAt: now.Add(-2 * time.Hour)}, {Reference: "tax", Kind: "TAX", Treatment: "EXPENSE", DocumentReference: "private-tax-document", TaxJurisdiction: "IN", AmountMinor: 360, AssessedAt: now.Add(-2 * time.Hour)}}}
	ph, _ := adcashevidence.FeeTaxStatementFingerprint(pc)
	ac := adcashevidence.FeeTaxConfirmationClaims{Scope: scope, AuthorityID: bankID, Reference: "signed-fee-confirmation", PublisherAuthorityID: pubID, StatementReference: pc.Reference, StatementEvidenceSHA256: ph, AccountingPolicyReference: "signed-net-cash-policy", RecognitionBasis: adcashevidence.FeeTaxCashRecognitionBasis, Currency: "INR", ConfirmedAt: now.Add(-time.Hour)}
	var calls atomic.Int32
	var badProof atomic.Bool
	proof := func(key []byte, purpose string, body []byte) string {
		sum := sha256.Sum256(body)
		mac := hmac.New(sha256.New, key)
		_, _ = mac.Write([]byte(purpose + "\n" + hex.EncodeToString(sum[:])))
		return hex.EncodeToString(mac.Sum(nil))
	}
	server := func(authority string, key []byte) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			defer r.Body.Close()
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
			path := r.URL.RequestURI()
			var request struct {
				Scope     adcashevidence.Scope `json:"scope"`
				Reference string               `json:"reference"`
				Authority string               `json:"authority_id"`
				Nonce     string               `json:"nonce"`
				Issued    int64                `json:"issued_at_ms"`
				Deadline  int64                `json:"deadline_ms"`
			}
			expected := proof(key, "p4u-advertising-cash-request-v1\nPOST\n"+path+"\n"+authority, body)
			var nonceErr error
			if json.Unmarshal(body, &request) == nil {
				var nonce []byte
				nonce, nonceErr = hex.DecodeString(request.Nonce)
				if len(nonce) != 16 {
					nonceErr = adcashevidence.ErrInvalid
				}
			}
			if err != nil || r.Method != "POST" || len(r.Header.Values("X-P4U-Ad-Cash-Proof")) != 1 || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Cache-Control") != "no-store" || request.Scope != scope || request.Authority != authority || nonceErr != nil || request.Issued > time.Now().UnixMilli() || request.Deadline <= time.Now().UnixMilli() || request.Deadline-request.Issued != 4000 || !hmac.Equal([]byte(r.Header.Get("X-P4U-Ad-Cash-Proof")), []byte(expected)) {
				t.Error("invalid signed scoped fee source lookup")
				w.WriteHeader(403)
				return
			}
			if pool.Stat().AcquiredConns() != 0 {
				t.Error("signed source I/O retained owner connection")
			}
			status := ""
			var receipt any
			switch {
			case authority == pubID && path == "/v1/advertising-cash/remittances/lookup" && request.Reference == p.Reference:
				status = "FINAL"
				receipt = map[string]any{"scope": scope, "authority_id": pubID, "reference": p.Reference, "currency": "INR", "amount_minor": p.AmountMinor, "finalized_at": p.FinalizedAt}
			case authority == bankID && path == "/v1/advertising-cash/bank-movements/lookup" && request.Reference == b.Reference:
				status = "SETTLED_CREDIT"
				receipt = map[string]any{"scope": scope, "authority_id": bankID, "reference": b.Reference, "currency": "INR", "amount_minor": b.AmountMinor, "remittance_authority_id": pubID, "remittance_reference": p.Reference, "settled_at": b.SettledAt}
			case authority == pubID && path == "/v1/advertising-cash/fee-tax-statements/lookup" && request.Reference == pc.Reference:
				status = "FINAL_FEE_TAX_STATEMENT"
				receipt = pc
			case authority == bankID && path == "/v1/advertising-cash/fee-tax-confirmations/lookup" && request.Reference == ac.Reference:
				status = "FINAL_FEE_TAX_CONFIRMATION"
				receipt = ac
			default:
				t.Error("unexpected fee source path/reference")
				w.WriteHeader(404)
				return
			}
			raw, _ := json.Marshal(map[string]any{"status": status, "observed_at": time.Now().UTC(), "receipt": receipt})
			signature := proof(key, "p4u-advertising-cash-response-v1\n"+expected+"\n200", raw)
			if authority == bankID && badProof.Load() {
				signature = strings.Repeat("0", 64)
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-P4U-Ad-Cash-Proof", signature)
			_, _ = w.Write(raw)
		}))
	}
	pub, bank := server(pubID, bytes.Repeat([]byte{0xA1}, 32)), server(bankID, bytes.Repeat([]byte{0xB2}, 32))
	defer pub.Close()
	defer bank.Close()
	env[advertisingCashRemitURL], env["ADVERTISING_CASH_BANK_BASE_URL"] = pub.URL, bank.URL
	client, bindings, err := configureAdvertisingCash(env.lookup, true)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	binding, ok := bindings(scope.TenantID, "IN")
	if !ok || !binding.FeeTaxEnabled || binding.SplitDebitsEnabled || binding.SplitCreditsEnabled || binding.NettingEnabled || binding.AdjustmentsEnabled {
		t.Fatal("fee startup changed independent controls")
	}
	svc := adreconciliation.NewService(pool, client)
	if err := svc.ReadyFeeTax(ctx); err != nil || calls.Load() != 0 {
		t.Fatal("fee startup contacted authority or missed owner protections", err)
	}
	guard := func(context.Context, pgx.Tx) error { return nil }
	approvals := 0
	finalize := func(context.Context, pgx.Tx) error { approvals++; return nil }
	r := adreconciliation.ApplyRequest{ChangeID: "change-" + strings.Repeat("a", 64), TenantID: scope.TenantID, CountryCode: "IN", Provider: scope.Provider, PublisherID: scope.PublisherID, SettlementAccountID: scope.SettlementAccountID, RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Verify signed independent fee statement and confirmation", RemittanceReference: p.Reference, BankMovementReference: b.Reference}
	if _, err := svc.Apply(ctx, r, guard, finalize); err != nil {
		t.Fatal(err)
	}
	f := adreconciliation.FeeTaxRequest{ChangeID: "change-" + strings.Repeat("b", 64), OriginalChangeID: r.ChangeID, TenantID: r.TenantID, CountryCode: r.CountryCode, Provider: r.Provider, PublisherID: r.PublisherID, SettlementAccountID: r.SettlementAccountID, RequestedBy: r.RequestedBy, ApprovedBy: r.ApprovedBy, Reason: r.Reason, StatementReference: pc.Reference, ConfirmationReference: ac.Reference}
	badProof.Store(true)
	if _, err := svc.ApplyFeeTax(ctx, f, guard, finalize); !errors.Is(err, adreconciliation.ErrUnavailable) || approvals != 1 {
		t.Fatal("unverified signed bank confirmation reached approval", err)
	}
	badProof.Store(false)
	accepted, err := svc.ApplyFeeTax(ctx, f, guard, finalize)
	if err != nil || accepted.FeeExpenseMinor != 2000 || accepted.TaxExpenseMinor != 360 || accepted.CashAmountMinor != 1000000 || approvals != 2 {
		t.Fatal("signed fee sources failed original correlation", accepted, err)
	}
	pub.Close()
	bank.Close()
	before := calls.Load()
	replay, err := svc.ApplyFeeTax(ctx, f, guard, finalize)
	if err != nil || replay.ChangeID != accepted.ChangeID || calls.Load() != before || approvals != 2 {
		t.Fatal("signed fee exact outage recovery repeated source or effect", err)
	}
}
