//go:build integration

package supplierterms_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/supplierterms"
)

func TestPostgresSupplierPolicyGovernanceIsolationAndConcurrentPublication(t *testing.T) {
	ctx, pool := integrationfixture.Database(t, "SUPPLIER_TERMS_DATABASE_TEST_URL")
	now := time.Now().UTC()
	clock := func() time.Time { return now }
	tenant, customer, payee := uuid.NewString(), uuid.NewString(), uuid.NewString()
	s, auth, policy := integrationfixture.SupplierAuthority(t, ctx, pool, clock, tenant, customer, payee, "BOOKING")
	request := supplierterms.Request{TenantID: tenant, Country: "IN", CustomerID: customer, SourceKind: "BOOKING", SourceID: uuid.NewString(), PayeeID: payee, Currency: "INR", GrossMinor: 50000}
	tx, _ := pool.Begin(ctx)
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE planext4u_booking_runtime`); err != nil {
		t.Fatal(err)
	}
	original, err := s.AuthorizeInTransaction(ctx, tx, request)
	tx.Rollback(ctx)
	if err != nil || original.NetMinor != 45000 {
		t.Fatal(original, err)
	}
	badAuth := auth
	badAuth.ApprovedBy = badAuth.RequestedBy
	raw, _ := json.Marshal(policy)
	if err = s.Apply(ctx, badAuth, supplierterms.PublishPolicy, uuid.NewString(), raw); !errors.Is(err, supplierterms.ErrForbidden) {
		t.Fatal("self approved supplier agreement", err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for i := range 8 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			p := policy
			p.ExpectedRevision = 1
			p.Version = fmt.Sprintf("parallel-agreement-%d", i)
			a := auth
			a.ChangeID = uuid.NewString()
			body, _ := json.Marshal(p)
			results <- s.Apply(ctx, a, supplierterms.PublishPolicy, uuid.NewString(), body)
		}(i)
	}
	wg.Wait()
	close(results)
	success := 0
	for e := range results {
		if e == nil {
			success++
		} else if !errors.Is(e, supplierterms.ErrConflict) {
			t.Fatal(e)
		}
	}
	if success != 1 {
		t.Fatal("revision race published several agreements", success)
	}
	policy.ExpectedRevision = 2
	policy.Version = "disabled-new-agreement"
	policy.Active = false
	auth.ChangeID = uuid.NewString()
	target := uuid.NewString()
	raw, _ = json.Marshal(policy)
	for range 2 {
		if err = s.Apply(ctx, auth, supplierterms.PublishPolicy, target, raw); err != nil {
			t.Fatal("same approved command replay changed", err)
		}
	}
	a := auth
	a.Reason = "A different approved command reason"
	if err = s.Apply(ctx, a, supplierterms.PublishPolicy, target, raw); !errors.Is(err, supplierterms.ErrConflict) {
		t.Fatal("reused command with changed authority", err)
	}
	tx, _ = pool.Begin(ctx)
	if _, err = s.AuthorizeInTransaction(ctx, tx, request); !errors.Is(err, supplierterms.ErrUnavailable) {
		t.Fatal("disabled head authorized new purchase", err)
	}
	tx.Rollback(ctx)
	tx, _ = pool.Begin(ctx)
	if _, err = tx.Exec(ctx, `SET LOCAL ROLE planext4u_fulfillment_runtime`); err != nil {
		t.Fatal(err)
	}
	err = supplierterms.ValidatePurchased(ctx, tx, request, original)
	tx.Rollback(ctx)
	if err != nil {
		t.Fatal("new policy repriced old purchased terms", err)
	}
	for _, change := range []func(*supplierterms.Request){func(r *supplierterms.Request) { r.Country = "NG"; r.Currency = "NGN" }, func(r *supplierterms.Request) { r.CustomerID = uuid.NewString() }, func(r *supplierterms.Request) { r.PayeeID = uuid.NewString() }, func(r *supplierterms.Request) { r.GrossMinor++ }} {
		r := request
		change(&r)
		tx, _ = pool.Begin(ctx)
		er := supplierterms.ValidatePurchased(ctx, tx, r, original)
		tx.Rollback(ctx)
		if !errors.Is(er, supplierterms.ErrUnavailable) {
			t.Fatal("crossscope or changed purchased amount accepted", r, er)
		}
	}
	workspace, err := s.Workspace(ctx, tenant, "IN")
	if err != nil || len(workspace.Policies) != 1 || workspace.Policies[0].Active || len(workspace.UnavailableSources) != 2 {
		t.Fatal(workspace, err)
	}
}
