//go:build integration

package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

type recoveryBlockedProvider struct {
	entered chan string
	release chan struct{}
}

func (p recoveryBlockedProvider) Initialize(ctx context.Context, input payment.ProviderInitialization) (payment.ProviderSession, error) {
	p.entered <- input.PaymentID
	select {
	case <-p.release:
	case <-ctx.Done():
	}
	return payment.ProviderSession{}, payment.ErrProviderUnavailable
}

func TestPostgresCustomerPaymentRecoveryDiscoveryIsReadOnlyScopedOpaqueAndRestartStable(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "CUSTOMER_PAYMENT_RECOVERY_DATABASE_TEST_URL")
	cfg := root.Config().Copy()
	cfg.MaxConns = 1
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, e := c.Exec(ctx, `SET ROLE planext4u_payment_runtime`)
		return e
	}
	pool, e := pgxpool.NewWithConfig(ctx, cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer pool.Close()
	now := time.Now().UTC().Truncate(time.Microsecond)
	tenant, customer := uuid.NewString(), uuid.NewString()
	own := payment.Scope{TenantID: tenant, Country: "IN", CustomerID: customer}
	sibling := payment.Scope{TenantID: tenant, Country: "IN", CustomerID: uuid.NewString()}
	foreign := payment.Scope{TenantID: uuid.NewString(), Country: "IN", CustomerID: customer}
	abroad := payment.Scope{TenantID: tenant, Country: "NG", CustomerID: customer}
	key := []byte(strings.Repeat("r", 32))
	service, _ := payment.NewPostgresService(pool, func() time.Time { return now }, nil, nil)
	handlerFor := func(s payment.PaymentService) http.Handler {
		h, e := NewHandler(&Service{deps: Dependencies{Payment: s}})
		if e != nil {
			t.Fatal(e)
		}
		return h
	}
	request := func(h http.Handler, scope payment.Scope, roles, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("X-Planext4u-Tenant", scope.TenantID)
		r.Header.Set("X-Planext4u-Country", scope.Country)
		r.Header.Set("X-Planext4u-Subject", scope.CustomerID)
		r.Header.Set("X-Planext4u-Roles", roles)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := request(handlerFor(service), own, "CUSTOMER", "/v1/payments/recovery"); w.Code != 503 {
		t.Fatal("missing cursor key fallback", w.Code, w.Body.String())
	}
	if e = service.SetRecoveryCursorKey(key); e != nil {
		t.Fatal(e)
	}
	if e = service.Ready(ctx); e != nil {
		t.Fatal(e)
	}
	create := func(scope payment.Scope, at time.Time, terminal bool) payment.Payment {
		t.Helper()
		s, _ := payment.NewPostgresService(pool, func() time.Time { return at }, nil, nil)
		currency := "INR"
		if scope.Country == "NG" {
			currency = "NGN"
		}
		v, _, e := s.CreateWithPayer(ctx, scope, "recovery-"+uuid.NewString(), "private-order-"+uuid.NewString(), payment.MethodCOD, payment.Money{AmountMinor: 100, Currency: currency}, payment.Payer{Name: "Private customer", Email: "private-recovery@example.test", Phone: "+919999999999"})
		if e != nil {
			t.Fatal(e)
		}
		if terminal {
			v, e = s.MarkCODCollected(scope, v.ID)
			if e != nil {
				t.Fatal(e)
			}
		}
		return v
	}
	oldPending := create(own, now.Add(-90*24*time.Hour), false)
	recentFinal := create(own, now.Add(-time.Hour), true)
	oldFinal := create(own, now.Add(-8*24*time.Hour), true)
	for _, scope := range []payment.Scope{sibling, foreign, abroad} {
		create(scope, now, false)
	}
	create(own, now, false)
	create(own, now, false)
	h := handlerFor(service)
	t.Run("strict-http-no-legacy-ID-query-or-role-guessing", func(t *testing.T) {
		for _, role := range []string{"GUEST", "VENDOR", "RIDER", "", "ADMIN"} {
			if w := request(h, own, role, "/v1/payments/recovery"); w.Code != 403 {
				t.Fatal("role bypass", role, w.Code)
			}
		}
		for _, path := range []string{"?payment_id=" + oldPending.ID, "?customer_id=" + sibling.CustomerID, "?tenant_id=" + foreign.TenantID, "?country=NG", "?limit=0", "?limit=51", "?limit=1&limit=2", "?cursor=", "?cursor=%ZZ", "?offset=0"} {
			if w := request(h, own, "CUSTOMER", "/v1/payments/recovery"+path); w.Code != 422 {
				t.Fatal("unexpected discovery query accepted", path, w.Code, w.Body.String())
			}
		}
	})
	var first payment.RecoveryPage
	t.Run("pagination-ownership-and-restart", func(t *testing.T) {
		w := request(h, own, "CUSTOMER", "/v1/payments/recovery?limit=1")
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &first) != nil || len(first.Items) != 1 || first.NextCursor == "" {
			t.Fatal(w.Code, w.Body.String())
		}
		if first.TerminalSince.Sub(first.AsOf) != -7*24*time.Hour {
			t.Fatal("terminal discovery horizon", first)
		}
		for _, private := range []string{"private-order", "provider_reference", "client_handoff", "amount", "payer", "private-recovery", "phone", "idempotency", "request_fingerprint", tenant, customer} {
			if strings.Contains(w.Body.String(), private) {
				t.Fatal("private recovery metadata leaked", private)
			}
		}
		for _, scope := range []payment.Scope{sibling, foreign, abroad} {
			if w = request(h, scope, "CUSTOMER", "/v1/payments/recovery?cursor="+url.QueryEscape(first.NextCursor)); w.Code != 422 {
				t.Fatal("scope-bound cursor accepted foreign actor", w.Code)
			}
		}
		// A new insert is outside the anchored first-page snapshot and cannot shift
		// its immutable createdAt/id position or repeat a previously returned row.
		added := create(own, first.AsOf.Add(time.Second), false)
		restarted, _ := payment.NewPostgresService(pool, time.Now, nil, nil)
		_ = restarted.SetRecoveryCursorKey(key)
		ids := map[string]bool{first.Items[0].PaymentID: true}
		cursor := first.NextCursor
		for cursor != "" {
			p, e := restarted.ListRecovery(ctx, own, payment.RecoveryRequest{Limit: 1, Cursor: cursor})
			if e != nil {
				t.Fatal(e)
			}
			for _, v := range p.Items {
				if ids[v.PaymentID] {
					t.Fatal("repeated payment under stable cursor", v.PaymentID)
				}
				ids[v.PaymentID] = true
			}
			cursor = p.NextCursor
		}
		if !ids[oldPending.ID] || !ids[recentFinal.ID] || ids[oldFinal.ID] || ids[added.ID] || len(ids) != 4 {
			t.Fatal("owned original/recent terminal/old pending discovery", ids)
		}
	})
	t.Run("lost-provider-ack-remains-discoverable-with-no-provider-call", func(t *testing.T) {
		provider := recoveryBlockedProvider{entered: make(chan string, 1), release: make(chan struct{})}
		p, _ := payment.NewPostgresService(pool, func() time.Time { return now.Add(-30 * 24 * time.Hour) }, map[payment.Method][]byte{payment.MethodRazorpay: []byte(strings.Repeat("s", 32))}, map[payment.Method]payment.ProviderInitializer{payment.MethodRazorpay: provider})
		done := make(chan error, 1)
		go func() {
			_, _, e := p.CreateWithPayer(ctx, own, "recovery-unknown-"+uuid.NewString(), "original-private-reference", payment.MethodRazorpay, payment.Money{AmountMinor: 100, Currency: "INR"}, payment.Payer{})
			done <- e
		}()
		var id string
		select {
		case id = <-provider.entered:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		page, e := service.ListRecovery(ctx, own, payment.RecoveryRequest{Limit: 50})
		close(provider.release)
		if e != nil {
			t.Fatal(e)
		}
		found := false
		for _, v := range page.Items {
			if v.PaymentID == id {
				found = true
			}
		}
		if !found {
			t.Fatal("unknown initialization was silently omitted")
		}
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	})
	t.Run("unresolved-operation-overrides-terminal-hints-at-any-age", func(t *testing.T) {
		cases := []struct {
			status    payment.Status
			operation string
			want      payment.RecoveryStatus
		}{
			{payment.StatusCaptured, "INITIALIZING", payment.RecoveryInitializing},
			{payment.StatusCaptured, "REFUNDING", payment.RecoveryRefunding},
			{payment.StatusRefunded, "REFUNDING", payment.RecoveryRefunding},
			{payment.StatusSignatureInvalid, "READY", payment.RecoveryStatus(payment.StatusSignatureInvalid)},
			{payment.StatusRefundFailed, "READY", payment.RecoveryStatus(payment.StatusRefundFailed)},
			{payment.Status("FUTURE_UNKNOWN_STATUS"), "READY", payment.RecoveryUnknown},
		}
		expected := map[string]payment.RecoveryStatus{}
		for _, v := range cases {
			original := create(own, now.Add(-90*24*time.Hour), true)
			if _, e := root.Exec(ctx, `UPDATE payment.payments SET status=$2,operation_state=$3 WHERE id=$1`, original.ID, v.status, v.operation); e != nil {
				t.Fatal(e)
			}
			expected[original.ID] = v.want
		}
		page, e := service.ListRecovery(ctx, own, payment.RecoveryRequest{Limit: 50})
		if e != nil {
			t.Fatal(e)
		}
		for _, v := range page.Items {
			if want, ok := expected[v.PaymentID]; ok {
				if v.Status != want {
					t.Fatal("terminal row hint erased unresolved operation", v.PaymentID, v.Status, want)
				}
				delete(expected, v.PaymentID)
			}
		}
		if len(expected) != 0 {
			t.Fatal("old unresolved pointers were age-filtered", expected)
		}
	})
	t.Run("concurrent-singleton-reader-no-writes-and-authority-outage", func(t *testing.T) {
		var before, after string
		query := `SELECT md5(COALESCE(string_agg(to_jsonb(p)::text,',' ORDER BY id),'')) FROM payment.payments p`
		if e := root.QueryRow(ctx, query).Scan(&before); e != nil {
			t.Fatal(e)
		}
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, e := service.ListRecovery(ctx, own, payment.RecoveryRequest{Limit: 2})
				errs <- e
			}()
		}
		wg.Wait()
		close(errs)
		for e := range errs {
			if e != nil {
				t.Fatal(e)
			}
		}
		if e := root.QueryRow(ctx, query).Scan(&after); e != nil || before != after {
			t.Fatal("recovery discovery mutated original payment", e)
		}
		if _, e := root.Exec(ctx, `REVOKE SELECT ON payment.payments FROM planext4u_payment_runtime`); e != nil {
			t.Fatal(e)
		}
		defer root.Exec(ctx, `GRANT SELECT ON payment.payments TO planext4u_payment_runtime`)
		if e := service.RecoveryReady(ctx); !errors.Is(e, payment.ErrRecoveryUnavailable) {
			t.Fatal("unreadable source passed readiness", e)
		}
		if w := request(h, own, "CUSTOMER", "/v1/payments/recovery"); w.Code != 503 {
			t.Fatal("source error became empty ownership proof", w.Code, w.Body.String())
		}
	})
}

func TestPostgresCheckoutRecoveryConfirmsOnlyExactPlacedCODOrders(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "CHECKOUT_COD_RECOVERY_DISCOVERY_DATABASE_TEST_URL")
	cfg := root.Config().Copy()
	cfg.MaxConns = 1
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, `SET ROLE planext4u_transaction_runtime`)
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	service, err := payment.NewPostgresService(pool, time.Now, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.SetRecoveryCursorKey([]byte(strings.Repeat("r", 32))); err != nil {
		t.Fatal(err)
	}
	service.EnableCheckoutRecovery()
	if err := service.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	h, err := NewHandler(&Service{deps: Dependencies{Payment: service}})
	if err != nil {
		t.Fatal(err)
	}
	owner := payment.Scope{TenantID: uuid.NewString(), Country: "IN", CustomerID: uuid.NewString()}
	other := payment.Scope{TenantID: owner.TenantID, Country: owner.Country, CustomerID: uuid.NewString()}
	create := func() payment.Payment {
		t.Helper()
		value, _, err := service.Create(owner, uuid.NewString(), uuid.NewString(), payment.MethodCOD, payment.Money{AmountMinor: 12500, Currency: "INR"})
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	order := func(scope payment.Scope, value payment.Payment, status, method, ref, currency string, minor int64) {
		t.Helper()
		_, err := root.Exec(ctx, `INSERT INTO ordering.orders
		 (id,tenant_id,country,customer_identity_id,revision,status,checkout_snapshot,allowed_actions,created_at,updated_at)
		 VALUES ($1,$2,$3,$4,1,$5,jsonb_build_object(
		  'payment_id',$6::text,'payment_method',$7::text,'checkout_reference',$8::text,
		  'total',jsonb_build_object('amount_minor',$9::bigint,'currency',$10::text)
		 ),ARRAY[]::text[],now(),now())`,
			uuid.NewString(), scope.TenantID, scope.Country, scope.CustomerID, status,
			value.ID, method, ref, minor, currency)
		if err != nil {
			t.Fatal(err)
		}
	}
	confirmed := create()
	order(owner, confirmed, "PLACED", "COD", confirmed.OrderReference, "INR", 12500)
	accepted := create()
	order(owner, accepted, "ACCEPTED", "COD", accepted.OrderReference, "INR", 12500)
	pending := create()
	order(owner, pending, "PENDING_PAYMENT", "COD", pending.OrderReference, "INR", 12500)
	cancel := create()
	order(owner, cancel, "CANCEL_REQUESTED", "COD", cancel.OrderReference, "INR", 12500)
	terms := create()
	order(owner, terms, "PLACED", "COD", terms.OrderReference, "INR", 12499)
	wrongReference := create()
	order(owner, wrongReference, "PLACED", "COD", uuid.NewString(), "INR", 12500)
	wrongMethod := create()
	order(owner, wrongMethod, "PLACED", "WALLET", wrongMethod.OrderReference, "INR", 12500)
	wrongCurrency := create()
	order(owner, wrongCurrency, "PLACED", "COD", wrongCurrency.OrderReference, "NGN", 12500)
	crossOwner := create()
	order(other, crossOwner, "PLACED", "COD", crossOwner.OrderReference, "INR", 12500)
	duplicate := create()
	order(owner, duplicate, "PLACED", "COD", duplicate.OrderReference, "INR", 12500)
	order(owner, duplicate, "PLACED", "COD", duplicate.OrderReference, "INR", 12500)
	refunding := create()
	order(owner, refunding, "PLACED", "COD", refunding.OrderReference, "INR", 12500)
	if _, err := root.Exec(ctx, `UPDATE payment.payments SET operation_state='REFUNDING' WHERE id=$1`, refunding.ID); err != nil {
		t.Fatal(err)
	}

	request := func(scope payment.Scope, path string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("X-Planext4u-Tenant", scope.TenantID)
		r.Header.Set("X-Planext4u-Country", scope.Country)
		r.Header.Set("X-Planext4u-Subject", scope.CustomerID)
		r.Header.Set("X-Planext4u-Roles", "CUSTOMER")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("unexpected status %d: %s", w.Code, w.Body.String())
		}
		return w
	}

	expected := map[string]payment.RecoveryStatus{
		confirmed.ID: payment.RecoveryCODOrderConfirmed,
		accepted.ID:  payment.RecoveryCODOrderConfirmed,
		refunding.ID: payment.RecoveryRefunding,
	}
	for _, value := range []payment.Payment{pending, cancel, terms, wrongReference, wrongMethod, wrongCurrency, crossOwner, duplicate} {
		expected[value.ID] = payment.RecoveryStatus(payment.StatusAuthorisationPending)
	}
	path := "/v1/payments/recovery?limit=3"
	for range 4 {
		page := payment.RecoveryPage{}
		if err := json.Unmarshal(request(owner, path).Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		for _, item := range page.Items {
			if item.Status != expected[item.PaymentID] {
				t.Fatalf("unexpected recovery status %q for %s", item.Status, item.PaymentID)
			}
			delete(expected, item.PaymentID)
		}
		path = "/v1/payments/recovery?limit=3&cursor=" + url.QueryEscape(page.NextCursor)
		if page.NextCursor == "" {
			break
		}
	}
	if len(expected) != 0 {
		t.Fatalf("%d payment proofs were absent", len(expected))
	}
	var sibling payment.RecoveryPage
	if err := json.Unmarshal(request(other, "/v1/payments/recovery").Body.Bytes(), &sibling); err != nil || len(sibling.Items) != 0 {
		t.Fatal("checkout confirmation exposed a payment to the order's other owner", err)
	}
	var detail payment.Payment
	if err := json.Unmarshal(request(owner, "/v1/payments/"+confirmed.ID).Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.Status != payment.StatusAuthorisationPending || detail.Amount != confirmed.Amount || detail.CODCollectedAmount == nil || detail.CODCollectedAmount.AmountMinor != 0 {
		t.Fatal("recovery changed the payment instead of confirming its order", detail.Status)
	}
}
