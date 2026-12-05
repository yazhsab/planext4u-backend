//go:build integration

package checkout

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/franchise"
	"github.com/yazhsab/planext4u-backend/internal/franchisepayout"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
)

type crossEngineFranchise struct {
	service                   *franchisepayout.Service
	id                        string
	mu                        sync.Mutex
	receipt                   franchisepayout.Receipt
	reuseKind, reuseReference string
}

// This holder's accrual is posted by the real franchise period engine from the
// same purchased, completed and independently funded order as the vendor credit.
// A fabricated positive ledger without source claims would not be payable.
func newCrossEngineFranchise(t *testing.T, f *verifiedSettlementFixture) *crossEngineFranchise {
	t.Helper()
	finance, _ := franchise.NewService(f.admin, f.f.clock)
	a := franchise.Authorization{TenantID: f.owner.TenantID, Country: "IN", RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Independent cross-engine payout acceptance"}
	apply := func(action, target string, input any) {
		t.Helper()
		a.ChangeID = uuid.NewString()
		raw, _ := json.Marshal(input)
		if err := finance.Apply(f.ctx, a, action, target, raw); err != nil {
			t.Fatal(action, err)
		}
	}
	apply(franchise.PublishRules, financial.Version, map[string]string{"version": financial.Version})
	codes := []string{f.completed.Snapshot.Address.PostalCode}
	for i := 1; len(codes) < 40; i++ {
		code := fmt.Sprintf("699%03d", i)
		if code != codes[0] {
			codes = append(codes, code)
		}
	}
	master := uuid.NewString()
	apply(franchise.CreateCenter, master, franchise.Center{ID: master, Tier: "MASTER", Name: "Verified Master", PostalCodes: codes})
	var micro string
	for i := range 10 {
		mini := uuid.NewString()
		apply(franchise.CreateCenter, mini, franchise.Center{ID: mini, Tier: "MINI", ParentID: master, Name: "Verified Mini " + strconv.Itoa(i), PostalCodes: codes[i*4 : i*4+4]})
		for j := range 4 {
			id := uuid.NewString()
			if i == 0 && j == 0 {
				micro = id
			}
			apply(franchise.CreateCenter, id, franchise.Center{ID: id, Tier: "MICRO", ParentID: mini, Name: fmt.Sprintf("Verified Micro %d/%d", i, j), PostalCodes: []string{codes[i*4+j]}})
		}
	}
	license := uuid.NewString()
	apply(franchise.GrantLicense, license, franchise.License{ID: license, CenterID: master, HolderID: f.owner.Subject, ValidFrom: f.f.clock().Add(-time.Hour), VerificationReference: "verified-cross-engine-license"})
	bank := "bankref_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err := f.pool.Exec(f.ctx, `INSERT INTO bankverification.sessions(id,tenant_id,country,subject_id,application_role,reference,expected_name,provider_id,status,expires_at,updated_at,revision,destination_reference) VALUES($1,$2,'IN',$3,'FRANCHISE',$4,'Verified Vendor','verified-franchise-bank','VERIFIED',$5,$6,1,'franchise-beneficiary')`, uuid.NewString(), f.owner.TenantID, f.owner.Subject, bank, f.f.clock().Add(time.Hour), f.f.clock())
	if err != nil {
		t.Fatal(err)
	}
	apply(franchise.RecordProfit, f.completed.ID, franchise.ProfitRecord{OrderID: f.completed.ID, MicroCenterID: micro, Costs: franchise.Costs{SupplierPayablesMinor: 18000}, EvidenceReference: "original-source-supplier-cost"})
	start, end := f.f.clock().Add(-time.Hour), f.f.clock().Add(time.Second)
	f.f.advance(2 * time.Second)
	apply(franchise.PostDistribution, uuid.NewString(), franchise.Period{StartsAt: start, EndsAt: end, PolicyVersion: financial.Version})
	x := &crossEngineFranchise{id: uuid.NewString()}
	secret := []byte(strings.Repeat("cross-engine-authentication-key", 2))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic-cross-engine-token" {
			w.WriteHeader(401)
			return
		}
		var result any
		if r.URL.Path == "/v1/franchise-payout-destinations/verify" {
			var d franchisepayout.Destination
			if json.NewDecoder(r.Body).Decode(&d) != nil {
				w.WriteHeader(400)
				return
			}
			result = franchisepayout.DestinationProof{Destination: d, Verified: true, NameMatched: true, HolderName: d.ExpectedHolderName}
		} else {
			var transfer franchisepayout.Transfer
			if json.NewDecoder(r.Body).Decode(&transfer) != nil {
				w.WriteHeader(400)
				return
			}
			x.mu.Lock()
			if r.URL.Path == "/v1/franchise-payouts" {
				if x.receipt.PayoutID == "" {
					x.receipt = franchisepayout.Receipt{Transfer: transfer, ProviderReference: "franchise-transfer-" + transfer.PayoutID, ReceiptID: "franchise-receipt-" + transfer.PayoutID, SettlementReference: "franchise-settlement-" + transfer.PayoutID, Status: "SUCCEEDED", Sequence: 1}
					switch x.reuseKind {
					case "TRANSFER":
						x.receipt.ProviderReference = x.reuseReference
					case "RECEIPT":
						x.receipt.ReceiptID = x.reuseReference
					case "SETTLEMENT":
						x.receipt.SettlementReference = x.reuseReference
					}
				}
				result = x.receipt
			} else if r.URL.Path == "/v1/franchise-payouts/lookup" {
				if x.receipt.PayoutID == "" {
					result = franchisepayout.Receipt{Transfer: transfer, Status: "NOT_FOUND"}
				} else {
					result = x.receipt
				}
			} else {
				x.mu.Unlock()
				w.WriteHeader(404)
				return
			}
			x.mu.Unlock()
		}
		raw, _ := json.Marshal(result)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-P4U-Receipt-Signature", franchisepayout.ReceiptSignature(secret, r.Header.Get("X-P4U-Request-Nonce"), r.Method, r.URL.Path, 200, raw))
		w.Write(raw)
	}))
	t.Cleanup(server.Close)
	base, _ := url.Parse(server.URL)
	provider, err := franchisepayout.NewHTTPProvider(franchisepayout.HTTPProviderConfig{BaseURL: base, Token: "synthetic-cross-engine-token", HMACSecret: secret, Timeout: 5 * time.Second, Development: true})
	if err != nil {
		t.Fatal(err)
	}
	x.service, _ = franchisepayout.NewService(f.admin, provider, f.f.clock)
	w, err := x.service.Workspace(f.ctx, f.owner.TenantID, "IN")
	if err != nil {
		t.Fatal(err)
	}
	amount := int64(0)
	for _, account := range w.Accounts {
		if account.HolderID == f.owner.Subject {
			amount = account.AvailableMinor
		}
	}
	if amount <= 0 {
		t.Fatal("real source produced no payable franchise entitlement", w)
	}
	a.ChangeID = uuid.NewString()
	raw, _ := json.Marshal(franchisepayout.Request{HolderID: f.owner.Subject, BankReference: bank, AmountMinor: amount, Currency: "INR"})
	if err = x.service.Apply(f.ctx, a, franchisepayout.RequestPayout, x.id, raw); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(f.ctx, `UPDATE fulfillment.franchise_payouts SET next_attempt_at='infinity' WHERE tenant_id=$1`, f.owner.TenantID)
	})
	return x
}

func runCrossEngineReferenceCases(t *testing.T, factory func(*testing.T) *verifiedSettlementFixture) {
	for _, kind := range []string{"TRANSFER", "RECEIPT", "SETTLEMENT"} {
		for _, first := range []string{"SETTLEMENT", "FRANCHISE"} {
			t.Run(kind+"-first-"+first, func(t *testing.T) {
				f := factory(t)
				p := f.approved()
				x := newCrossEngineFranchise(t, f)
				if first == "SETTLEMENT" {
					if err := f.run(); err != nil {
						t.Fatal(err)
					}
					f.bridge.mu.Lock()
					r := f.bridge.values[p.ID]
					f.bridge.mu.Unlock()
					x.reuseKind = kind
					switch kind {
					case "TRANSFER":
						x.reuseReference = r.ProviderReference
					case "RECEIPT":
						x.reuseReference = r.ReceiptID
					case "SETTLEMENT":
						x.reuseReference = r.SettlementReference
					}
					if did, err := x.service.RunOnce(f.ctx); !did || !errors.Is(err, franchisepayout.ErrUnverified) {
						t.Fatal("second engine accepted reused bank authority", did, err)
					}
					if v := f.payout(p.ID); v.VerifiedPaidMinor != 18000 {
						t.Fatal("existing cash was erased", v)
					}
					var paid int64
					var review bool
					if err := f.pool.QueryRow(f.ctx, `SELECT verified_paid_minor,requires_reconciliation FROM fulfillment.franchise_payouts WHERE id=$1`, x.id).Scan(&paid, &review); err != nil || paid != 0 || !review {
						t.Fatal("duplicate bank reference paid a second liability", paid, review, err)
					}
				} else {
					if did, err := x.service.RunOnce(f.ctx); !did || err != nil {
						t.Fatal(did, err)
					}
					x.mu.Lock()
					r := x.receipt
					x.mu.Unlock()
					switch kind {
					case "TRANSFER":
						f.bridge.reuseProvider = r.ProviderReference
					case "RECEIPT":
						f.bridge.reuseReceipt = r.ReceiptID
					case "SETTLEMENT":
						f.bridge.reuseSettlement = r.SettlementReference
					}
					if err := f.run(); !errors.Is(err, fulfillment.ErrPayoutAuthority) {
						t.Fatal("second engine accepted reused bank authority", err)
					}
					if v := f.payout(p.ID); v.VerifiedPaidMinor != 0 || !v.RequiresReconciliation || f.claims(p.ID) != 1 {
						t.Fatal(v)
					}
					var paid int64
					if err := f.pool.QueryRow(f.ctx, `SELECT verified_paid_minor FROM fulfillment.franchise_payouts WHERE id=$1`, x.id).Scan(&paid); err != nil || paid <= 0 {
						t.Fatal("existing franchise cash erased", paid, err)
					}
				}
			})
		}
	}
}
