//go:build integration

package bankverification_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/bankverification"
	"github.com/yazhsab/planext4u-backend/internal/franchisepayout"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

func TestPostgresHostedBankVerificationBindsSettlementDestinations(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "BANK_VERIFICATION_DATABASE_TEST_URL")
	bank := integrationfixture.RuntimePool(t, ctx, root, "planext4u_bankverification_runtime")
	payout := integrationfixture.RuntimePool(t, ctx, root, "planext4u_fulfillment_runtime")
	repo, err := bankverification.NewPostgresRepository(bank)
	if err != nil {
		t.Fatal(err)
	}
	tenant, subject := uuid.NewString(), uuid.NewString()
	for _, role := range []string{"VENDOR", "RIDER"} {
		t.Run(role, func(t *testing.T) {
			const name = "Synthetic Holder"
			const hostedBearer = "isolated-hosted-fixture-bearer"
			const payoutBearer = "isolated-payout-fixture-bearer"
			const returnURL = "https://return.example.test/bank-verification"
			const continueURL = "https://hosted-bank.example.test/session"
			scope := bankverification.Scope{TenantID: tenant, Country: "IN", Subject: subject, Role: role}
			providerID := "hosted-verification-" + strings.ToLower(role)
			destinationRef := "beneficiary:" + strings.ToLower(role)
			var mode atomic.Value
			mode.Store("legacy")
			var clientReference atomic.Value
			hosted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+hostedBearer {
					t.Error("hosted verification did not use its server credential")
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				result := bankverification.Result{ProviderID: providerID, ExpiresAt: time.Now().UTC().Add(time.Hour)}
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/v1/bank-verifications":
					var input map[string]string
					if json.NewDecoder(r.Body).Decode(&input) != nil || len(input) != 5 || uuid.Validate(input["client_reference"]) != nil ||
						input["country"] != scope.Country || input["role"] != role || input["holder_name"] != name ||
						input["return_url"] != returnURL || r.Header.Get("Idempotency-Key") != input["client_reference"] {
						t.Error("hosted start was not bound to the exact synthetic onboarding session")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					clientReference.Store(input["client_reference"])
					result.ClientReference, result.Status, result.ContinueURL = input["client_reference"], "PENDING", continueURL
				case r.Method == http.MethodGet && r.URL.Path == "/v1/bank-verifications/"+providerID:
					result.ClientReference, _ = clientReference.Load().(string)
					result.Status, result.NameMatched, result.HolderName, result.Last4, result.IFSC = "VERIFIED", true, name, "1234", "TEST0000001"
					switch mode.Load() {
					case "exact":
						result.DestinationReference = destinationRef
					case "invalid":
						result.DestinationReference = "bad alias"
					case "changed":
						result.DestinationReference = "beneficiary:changed"
					case "wrong-session":
						result.ClientReference = uuid.NewString()
					case "revoked":
						result = bankverification.Result{ProviderID: providerID, ClientReference: result.ClientReference, Status: "REJECTED", ExpiresAt: result.ExpiresAt}
					}
				default:
					t.Error("unexpected hosted bank route")
					w.WriteHeader(http.StatusNotFound)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(result)
			}))
			t.Cleanup(hosted.Close)
			base, _ := url.Parse(hosted.URL)
			provider, err := bankverification.NewHTTPProvider(bankverification.HTTPProviderConfig{
				BaseURL: base, Token: hostedBearer, ReturnURL: returnURL, HostedHosts: []string{"hosted-bank.example.test"},
				Timeout: time.Second, Development: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			newService := func() *bankverification.Service {
				t.Helper()
				service, err := bankverification.NewService(repo, provider, time.Now)
				if err != nil {
					t.Fatal(err)
				}
				return service
			}
			readDestination := func(scope bankverification.Scope) (fulfillment.PayoutDestination, error) {
				destination := fulfillment.PayoutDestination{TenantID: scope.TenantID, Country: scope.Country, AccountID: scope.Subject, ApplicationRole: scope.Role}
				err := payout.QueryRow(ctx, `SELECT id::text,reference,provider_id,destination_reference,expected_name
					FROM bankverification.settlement_destinations WHERE tenant_id=$1 AND country=$2 AND subject_id=$3 AND application_role=$4`,
					scope.TenantID, scope.Country, scope.Subject, scope.Role).Scan(&destination.VerificationID, &destination.BankReference,
					&destination.ProviderVerificationID, &destination.DestinationReference, &destination.ExpectedHolderName)
				return destination, err
			}
			service := newService()
			pending, err := service.Start(ctx, scope, "exact-hosted-start", name)
			if err != nil || pending.Status != "PENDING" || pending.ContinueURL != continueURL {
				t.Fatalf("hosted verification did not start: %+v, %v", pending, err)
			}
			legacy, err := service.Refresh(ctx, scope, pending.ID)
			if err != nil || legacy.Status != "VERIFIED" || legacy.Account == nil {
				t.Fatalf("ownership-only attestation failed onboarding: %+v, %v", legacy, err)
			}
			if _, err := readDestination(scope); !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("ownership without a payout attestation yielded a destination: %v", err)
			}
			for _, rejected := range []string{"invalid", "wrong-session"} {
				mode.Store(rejected)
				if _, err := service.Refresh(ctx, scope, pending.ID); !errors.Is(err, bankverification.ErrUnavailable) {
					t.Fatalf("%s provider proof was accepted: %v", rejected, err)
				}
			}
			mode.Store("exact")
			// Existing verified accounts can acquire their first destination after
			// a restart. The original hosted session and public reference survive.
			service = newService()
			for range 2 {
				verified, err := service.Start(ctx, scope, "exact-hosted-start", name)
				if err != nil || verified.ID != pending.ID || verified.Account == nil || *verified.Account != *legacy.Account {
					t.Fatalf("exact attestation replay changed the onboarding reference: %+v, %v", verified, err)
				}
				raw, err := json.Marshal(verified)
				if err != nil || strings.Contains(string(raw), destinationRef) || strings.Contains(string(raw), "destination_reference") {
					t.Fatal("public bank verification session leaked its private payout destination")
				}
			}
			destination, err := readDestination(scope)
			if err != nil || destination.DestinationReference != destinationRef || destination.BankReference != legacy.Account.Reference ||
				destination.VerificationID != pending.ID || destination.ProviderVerificationID != providerID || destination.ExpectedHolderName != name {
				t.Fatalf("fulfillment did not read the exact hosted destination: %+v, %v", destination, err)
			}
			otherRole := "VENDOR"
			if role == otherRole {
				otherRole = "RIDER"
			}
			for _, outside := range []bankverification.Scope{
				{TenantID: uuid.NewString(), Country: scope.Country, Subject: scope.Subject, Role: role},
				{TenantID: scope.TenantID, Country: scope.Country, Subject: uuid.NewString(), Role: role},
				{TenantID: scope.TenantID, Country: "NG", Subject: scope.Subject, Role: role},
				{TenantID: scope.TenantID, Country: scope.Country, Subject: scope.Subject, Role: otherRole},
			} {
				if _, err := service.Resolve(ctx, outside, legacy.Account.Reference, name); !errors.Is(err, bankverification.ErrUnverified) {
					t.Fatalf("cross-scope onboarding reference was accepted: %v", err)
				}
			}
			for _, rejected := range []string{"changed", "legacy"} {
				mode.Store(rejected)
				if _, err := service.Refresh(ctx, scope, pending.ID); !errors.Is(err, bankverification.ErrUnavailable) {
					t.Fatalf("a bound destination accepted a %s attestation: %v", rejected, err)
				}
				if unchanged, err := readDestination(scope); err != nil || unchanged != destination {
					t.Fatalf("a rejected attestation changed the persisted destination: %+v, %v", unchanged, err)
				}
			}
			sandboxKey := []byte("independent-synthetic-payout-signing-key")
			bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				nonce := r.Header.Get("X-P4U-Request-Nonce")
				var input fulfillment.PayoutDestination
				if r.Method != http.MethodPost || r.URL.Path != "/v1/settlement-payout-destinations/verify" ||
					r.Header.Get("Authorization") != "Bearer "+payoutBearer || len(nonce) != 64 || json.NewDecoder(r.Body).Decode(&input) != nil {
					t.Error("unexpected operation reached the isolated payout bridge")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				raw, err := json.Marshal(fulfillment.PayoutDestinationProof{PayoutDestination: destination, Verified: true, NameMatched: true, HolderName: name})
				if err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-P4U-Receipt-Signature", franchisepayout.ReceiptSignature(sandboxKey, nonce, r.Method, r.URL.Path, http.StatusOK, raw))
				_, _ = w.Write(raw)
			}))
			t.Cleanup(bridge.Close)
			base, _ = url.Parse(bridge.URL)
			verifier, err := fulfillment.NewSettlementHTTPProvider(fulfillment.SettlementHTTPProviderConfig{
				BaseURL: base, Token: payoutBearer, HMACSecret: sandboxKey, Timeout: time.Second, Development: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := verifier.VerifyDestination(ctx, destination); err != nil {
				t.Fatalf("signed read-only payout attestation rejected the hosted destination: %v", err)
			}
			wrongRole, wrongAccount := destination, destination
			wrongRole.ApplicationRole = otherRole
			wrongAccount.AccountID = uuid.NewString()
			for _, foreign := range []fulfillment.PayoutDestination{wrongRole, wrongAccount} {
				if _, err := verifier.VerifyDestination(ctx, foreign); !errors.Is(err, fulfillment.ErrPayoutAuthority) {
					t.Fatalf("a signed payout proof was reused across roles or accounts: %v", err)
				}
			}
			mode.Store("revoked")
			revoked, err := service.Refresh(ctx, scope, pending.ID)
			if err != nil || revoked.Status != "REJECTED" || revoked.Account != nil {
				t.Fatalf("provider revocation did not clear the usable bank session: %+v, %v", revoked, err)
			}
			if _, err := readDestination(scope); !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("revoked proof is still visible to fulfillment: %v", err)
			}
			if record, err := repo.Get(ctx, scope, pending.ID); err != nil || record.DestinationReference != "" {
				t.Fatalf("revoked proof retained the stored destination: %v", err)
			}
		})
	}
}
