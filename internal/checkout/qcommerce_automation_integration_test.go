//go:build integration

package checkout

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/deliverysync"
	"github.com/yazhsab/planext4u-backend/internal/financial"
	"github.com/yazhsab/planext4u-backend/internal/food"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
	"github.com/yazhsab/planext4u-backend/internal/qcommerce"
	"github.com/yazhsab/planext4u-backend/internal/qcommercedispatch"
	"github.com/yazhsab/planext4u-backend/internal/settlementsource"
)

type qCustomerNoticeSink struct {
	ids      []string
	accepted map[string]bool
	loseACK  bool
	ready    bool
}

func (s *qCustomerNoticeSink) SendCustomerDeliveryOTP(_ context.Context, n qcommercedispatch.CustomerOTPNotification) error {
	s.ids = append(s.ids, n.ID)
	s.accepted[n.ID] = true
	raw, _ := json.Marshal(n)
	var fields map[string]any
	_ = json.Unmarshal(raw, &fields)
	if _, exists := fields["code"]; exists {
		return errors.New("plaintext code in notification")
	}
	if s.loseACK {
		s.loseACK = false
		return errors.New("synthetic lost code-ready ACK")
	}
	return nil
}
func (s *qCustomerNoticeSink) QCommerceChannelAvailable(context.Context, string, string) error {
	if !s.ready {
		return errors.New("synthetic push/templates absent")
	}
	return nil
}

func TestPostgresQcommerceAutomationRequiresGovernedTariffAndSecureCustomerCode(t *testing.T) {
	testPostgresQcommerceAutomation(t, "QCOMMERCE_AUTOMATION_DATABASE_TEST_URL", false)
}
func TestPostgresQcommerceDeliveredRiderHasIndependentPayableAuthority(t *testing.T) {
	testPostgresQcommerceAutomation(t, "QCOMMERCE_RIDER_EARNING_DATABASE_TEST_URL", true)
}
func testPostgresQcommerceAutomation(t *testing.T, env string, verifyRider bool) {
	raw := os.Getenv(env)
	if raw == "" {
		t.Skip(env + " is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	pool, e := pgxpool.New(ctx, raw)
	if e != nil {
		t.Fatal(e)
	}
	defer pool.Close()
	all, e := migrations.Discover("../../migrations")
	if e != nil {
		t.Fatal(e)
	}
	conn, e := pool.Acquire(ctx)
	if e != nil {
		t.Fatal(e)
	}
	runner, _ := migrations.NewRunner(conn.Conn())
	e = runner.Up(ctx, all, "all")
	conn.Release()
	if e != nil {
		t.Fatal(e)
	}
	f := newPGPlaceFixture(t, pool)
	qops, facility, _ := installQcommerceFixture(t, ctx, f)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := pool.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	exec(`INSERT INTO fulfillment.policies(tenant_id,country,version,offer_ttl_seconds,location_ttl_seconds,chat_after_delivery_seconds,settlement_cooling_seconds,commission_basis_points,tax_basis_points,updated_at) VALUES($1,'IN','explicit-auto-fixture-v1',300,120,7200,0,500,500,$2)`, f.scope.TenantID, f.clock())
	exec(`INSERT INTO fulfillment.territories(id,tenant_id,country,region_id,franchise_identity_id,name,center_latitude,center_longitude,radius_km,postal_codes) VALUES($1,$2,'IN','CITY_OPERATIONS',$3,'Approved automatic dispatch territory',0,0,5,ARRAY['600001'])`, uuid.NewString(), f.scope.TenantID, uuid.NewString())
	roles := func(role string) *pgxpool.Pool {
		t.Helper()
		cfg, e := pgxpool.ParseConfig(raw)
		if e != nil {
			t.Fatal(e)
		}
		cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error { _, e := c.Exec(ctx, "SET ROLE "+role); return e }
		p, e := pgxpool.NewWithConfig(ctx, cfg)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(p.Close)
		return p
	}
	runtime, admin := roles("planext4u_fulfillment_runtime"), roles("planext4u_admin_runtime")
	tasks, _ := fulfillment.NewPostgresService(runtime, f.clock)
	if verifyRider {
		tasks.SetPayoutFundingValidator(settlementsource.Validate)
	}
	meals, _ := food.NewPostgresService(pool, f.payments, f.points, f.clock)
	bridge, _ := deliverysync.New(f.orders, meals, func(context.Context, string, string, string) (string, error) { return "", food.ErrNotFound })
	bridge.SetQCommerceAuthority(qops)
	bridge.SetQCommerceSourceReader(runtime)
	bridge.SetCODAuthority(f.payments)
	tasks.SetDispatchAuthority(bridge)
	key := sha256.Sum256([]byte("synthetic-auto-dispatch-test-key"))
	sink := &qCustomerNoticeSink{accepted: map[string]bool{}, ready: true}
	options := qcommercedispatch.Options{Keys: map[string][]byte{"synthetic-auto-key-v1": key[:]}, CurrentKeyID: "synthetic-auto-key-v1", CustomerSink: sink}
	worker, _ := qcommercedispatch.NewService(runtime, f.clock, options)
	worker.SetRuntime(tasks, bridge)
	if e = worker.Ready(ctx); e != nil {
		t.Fatal(e)
	}
	// Production's installed availability callback denies Q mode before a
	// tariff/channel/key exists; the direct fixture then creates one old-style
	// READY source to verify recovery reports setup instead of inventing money.
	f.service.deps.QCommerceAvailability = worker
	request := QuoteRequest{CartRevision: 1, AddressID: f.quote.Address.ID, DeliverySlot: f.quote.Delivery.ID, WalletPoints: 400, FulfillmentMode: FulfillmentQCommerce}
	if _, _, e = f.service.Quote(ctx, f.scope, "qcommerce-auto-no-policy", request); !errors.Is(e, ErrFulfillmentUnavailable) {
		t.Fatalf("unconfigured Q mode quoted: %v", e)
	}
	f.service.deps.QCommerceAvailability = nil
	q, _, e := f.service.Quote(ctx, f.scope, "qcommerce-auto-source-quote", request)
	if e != nil {
		t.Fatal(e)
	}
	placed, _, e := f.service.Place(ctx, f.scope, f.key, q.ID, payment.MethodCOD)
	if e != nil {
		t.Fatal(e)
	}
	current := placed.Order
	// Exercise the actual source service role: the READY trigger must persist
	// its intent without owner privileges.
	restrictedOrders, _ := order.NewPostgresService(roles("planext4u_ordering_runtime"), f.clock)
	for _, status := range []order.Status{order.StatusAccepted, order.StatusPacking, order.StatusReadyForHandover} {
		current, _, e = restrictedOrders.Transition(orderScope(f.scope), "auto-source-"+string(status), current.ID, current.Revision, status, "VENDOR", "Physical hub packing confirmed")
		if e != nil {
			t.Fatal(e)
		}
	}
	if n, e := worker.ProcessReady(ctx, 10); e != nil || n != 0 {
		t.Fatalf("missing tariff worker %d %v", n, e)
	}
	var state, reason string
	pool.QueryRow(ctx, `SELECT state,setup_reason FROM ordering.qcommerce_ready_dispatches WHERE order_id=$1`, current.ID).Scan(&state, &reason)
	if state != "SETUP_UNAVAILABLE" || reason != "ACTIVE_POLICY_UNAVAILABLE" {
		t.Fatalf("missing tariff invented setup: %s %s", state, reason)
	}
	policyService, _ := qcommercedispatch.NewService(admin, f.clock, qcommercedispatch.Options{})
	auth := qcommercedispatch.Authorization{ChangeID: uuid.NewString(), TenantID: f.scope.TenantID, Country: "IN", RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Independent approved automatic rider earning rule"}
	policyID := uuid.NewString()
	input := qcommercedispatch.PolicyInput{Currency: "INR", Enabled: true, BaseEarningMinor: 1000, PerKMMinor: 1000, MaximumEarningMinor: 10000, OTPTTLSeconds: 300}
	payload, _ := json.Marshal(input)
	if e = policyService.Apply(ctx, auth, qcommercedispatch.SetPolicy, policyID, payload); e != nil {
		t.Fatal(e)
	}
	if e = policyService.Apply(ctx, auth, qcommercedispatch.SetPolicy, policyID, payload); e != nil {
		t.Fatal(e)
	}
	sink.ready = false
	if e = worker.Available(ctx, f.scope.TenantID, "IN", "INR"); !errors.Is(e, qcommercedispatch.ErrUnavailable) {
		t.Fatalf("missing actual push/templates accepted: %v", e)
	}
	f.advance(6 * time.Second)
	if n, e := worker.ProcessReady(ctx, 10); e != nil || n != 0 {
		t.Fatalf("missing channel seeded %d %v", n, e)
	}
	sink.ready = true
	noKeys, _ := qcommercedispatch.NewService(runtime, f.clock, qcommercedispatch.Options{CustomerSink: sink})
	noKeys.SetRuntime(tasks, bridge)
	f.advance(6 * time.Second)
	if n, e := noKeys.ProcessReady(ctx, 10); e != nil || n != 0 {
		t.Fatalf("missing keys seeded %d %v", n, e)
	}
	f.advance(6 * time.Second)
	if n, e := worker.ProcessReady(ctx, 10); e != nil || n != 1 {
		t.Fatalf("automatic task not created %d %v", n, e)
	}
	var taskID string
	var earning int64
	pool.QueryRow(ctx, `SELECT id::text,earning_minor FROM fulfillment.delivery_tasks WHERE order_id=$1`, current.ID).Scan(&taskID, &earning)
	expected, e := qcommerce.DispatchEarning(1000, 1000, 10000, q.QCommerceRoute.DistanceMeters)
	if e != nil || earning != expected {
		t.Fatalf("invented rider earning %d expected %d %v", earning, expected, e)
	}
	scope := qcommercedispatch.CustomerScope{TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID}
	code, e := worker.CustomerOTP(ctx, scope, taskID)
	if e != nil || len(code.Code) != 6 || code.Revision != 1 {
		t.Fatalf("customer code %#v %v", code, e)
	}
	var seedJSON, authorityJSON []byte
	var ciphertext []byte
	if e = pool.QueryRow(ctx, `SELECT seed_payload,source_authority,code_ciphertext FROM fulfillment.qcommerce_seed_authorizations WHERE task_id=$1`, taskID).Scan(&seedJSON, &authorityJSON, &ciphertext); e != nil {
		t.Fatal(e)
	}
	var storedSeed fulfillment.TaskSeed
	if json.Unmarshal(seedJSON, &storedSeed) != nil || storedSeed.DeliveryOTP != "" {
		t.Fatal("plaintext OTP stored in seed")
	}
	var storedProof map[string]json.RawMessage
	if json.Unmarshal(authorityJSON, &storedProof) != nil || storedProof["code"] != nil || storedProof["delivery_otp"] != nil {
		t.Fatal("plaintext OTP authority field")
	}
	if bytes.Contains(ciphertext, []byte(code.Code)) {
		t.Fatal("plaintext OTP stored instead of ciphertext")
	}
	var storedDigest, taskDigest []byte
	if e = pool.QueryRow(ctx, `SELECT a.code_digest,t.delivery_otp_digest FROM fulfillment.qcommerce_seed_authorizations a JOIN fulfillment.delivery_tasks t ON t.id=a.task_id WHERE a.task_id=$1`, taskID).Scan(&storedDigest, &taskDigest); e != nil {
		t.Fatal(e)
	}
	plainHash := sha256.Sum256([]byte(code.Code))
	encoded, _ := json.Marshal(code.Code)
	legacyHash := sha256.Sum256(encoded)
	if !bytes.Equal(storedDigest, taskDigest) || bytes.Equal(storedDigest, plainHash[:]) || bytes.Equal(taskDigest, legacyHash[:]) {
		t.Fatal("persisted governed OTP permits offline enumeration")
	}
	restarted, _ := qcommercedispatch.NewService(runtime, f.clock, options)
	restarted.SetRuntime(tasks, bridge)
	again, e := restarted.CustomerOTP(ctx, scope, taskID)
	if e != nil || again.Code != code.Code {
		t.Fatal("restart lost encrypted delivery code", e)
	}
	if n, e := restarted.ProcessReady(ctx, 10); e != nil || n != 0 {
		t.Fatalf("task duplicated after restart %d %v", n, e)
	}
	handler, _ := qcommercedispatch.NewCustomerHandler(restarted)
	goodRequest := httptest.NewRequest(http.MethodGet, "/v1/orders/"+current.ID+"/delivery-codes", nil)
	goodRequest.Header.Set("X-Planext4u-Tenant", f.scope.TenantID)
	goodRequest.Header.Set("X-Planext4u-Country", "IN")
	goodRequest.Header.Set("X-Planext4u-Subject", f.scope.CustomerID)
	goodRequest.Header.Set("X-Planext4u-Roles", "CUSTOMER")
	goodResponse := httptest.NewRecorder()
	handler.ServeHTTP(goodResponse, goodRequest)
	if goodResponse.Code != 200 || goodResponse.Header().Get("Cache-Control") != "no-store" || !strings.Contains(goodResponse.Body.String(), code.Code) {
		t.Fatal("customer code response was not private/no-store", goodResponse.Code)
	}
	riderID := q.QCommerceRoute.Facility.RiderIDs[0]
	for _, who := range []struct{ role, subject, country string }{{"RIDER", riderID, "IN"}, {"CUSTOMER", riderID, "IN"}, {"CUSTOMER", f.scope.CustomerID, "NG"}} {
		req := httptest.NewRequest(http.MethodGet, "/v1/orders/"+current.ID+"/delivery-codes", nil)
		req.Header.Set("X-Planext4u-Tenant", f.scope.TenantID)
		req.Header.Set("X-Planext4u-Country", who.country)
		req.Header.Set("X-Planext4u-Subject", who.subject)
		req.Header.Set("X-Planext4u-Roles", who.role)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code == 200 || strings.Contains(w.Body.String(), code.Code) {
			t.Fatal("noncustomer/wrong owner/country read code", w.Code)
		}
	}
	sink.loseACK = true
	if n, e := restarted.ProcessCustomerOTPNotifications(ctx, 10); e == nil || n != 0 {
		t.Fatalf("lost code-ready ACK dropped %d %v", n, e)
	}
	f.advance(3 * time.Second)
	if n, e := restarted.ProcessCustomerOTPNotifications(ctx, 10); e != nil || n != 1 || len(sink.ids) != 2 || sink.ids[0] != sink.ids[1] || len(sink.accepted) != 1 {
		t.Fatalf("code notice replay %d %v", n, e)
	}
	input.ExpectedRevision = 1
	input.BaseEarningMinor = 5000
	auth.ChangeID = uuid.NewString()
	payload, _ = json.Marshal(input)
	if e = policyService.Apply(ctx, auth, qcommercedispatch.SetPolicy, policyID, payload); e != nil {
		t.Fatal(e)
	}
	// An unassigned task can wait beyond its code TTL. Recovery rotates only
	// the secret, retains its bought tariff, and works with a rotated keyring.
	newKey := sha256.Sum256([]byte("synthetic-rotated-auto-dispatch-key"))
	rotatedOptions := options
	rotatedOptions.Keys = map[string][]byte{"synthetic-auto-key-v1": key[:], "synthetic-auto-key-v2": newKey[:]}
	rotatedOptions.CurrentKeyID = "synthetic-auto-key-v2"
	restarted, _ = qcommercedispatch.NewService(runtime, f.clock, rotatedOptions)
	restarted.SetRuntime(tasks, bridge)
	if old, e := restarted.CustomerOTP(ctx, scope, taskID); e != nil || old.Code != code.Code {
		t.Fatal("old key could not decrypt after rotation", e)
	}
	f.advance(301 * time.Second)
	if n, e := restarted.ProcessOffers(ctx, 10); e != nil || n != 0 {
		t.Fatal("off-duty expired-code recovery", n, e)
	}
	rotated, e := restarted.CustomerOTP(ctx, scope, taskID)
	if e != nil || rotated.Revision != code.Revision+1 || rotated.Code == code.Code {
		t.Fatal("waiting dispatch did not rotate expired code", e)
	}
	code = rotated
	rider := fulfillment.Actor{TenantID: f.scope.TenantID, Country: "IN", Subject: riderID, Roles: []string{"RIDER"}}
	if _, _, e = tasks.StartDuty(rider, "auto-rider-start-duty", "600001"); e != nil {
		t.Fatal(e)
	}
	if _, _, e = tasks.UpdateLocation(rider, "auto-rider-fresh-location", fulfillment.LocationUpdate{Sequence: 1, Point: fulfillment.Point{Latitude: 0, Longitude: 0.001}, AccuracyM: 8, CapturedAt: f.clock()}); e != nil {
		t.Fatal(e)
	}
	if n, e := restarted.ProcessOffers(ctx, 10); e != nil || n != 1 {
		t.Fatalf("automatic dedicated offer %d %v", n, e)
	}
	offers, e := tasks.Offers(rider)
	if e != nil || len(offers) != 1 || offers[0].Earning.AmountMinor != expected || offers[0].FacilityID != facility {
		t.Fatalf("immutable earning changed %#v %v", offers, e)
	}
	firstOfferRevision := offers[0].Revision
	f.advance(301 * time.Second)
	if _, _, e = tasks.UpdateLocation(rider, "auto-rider-renewed-location", fulfillment.LocationUpdate{Sequence: 2, Point: fulfillment.Point{Latitude: 0, Longitude: 0.001}, AccuracyM: 8, CapturedAt: f.clock()}); e != nil {
		t.Fatal(e)
	}
	if n, err := restarted.ProcessOffers(ctx, 10); err != nil || n != 1 {
		t.Fatal("expired unclaimed offer did not recover", n, err)
	}
	offers, e = tasks.Offers(rider)
	if e != nil || len(offers) != 1 || offers[0].Revision <= firstOfferRevision {
		t.Fatal("expired offer revision was reused", e)
	}
	code, e = restarted.CustomerOTP(ctx, scope, taskID)
	if e != nil {
		t.Fatal(e)
	}
	task, _, e := tasks.AcceptOffer(rider, "auto-rider-accept", taskID, offers[0].Revision)
	if e != nil {
		t.Fatal(e)
	}
	tasks.ProcessDeliveryEvents(ctx, bridge, 100)
	task, _, e = tasks.MarkPickedUp(rider, "auto-rider-pickup", task.ID, task.Revision)
	if e != nil {
		t.Fatal(e)
	}
	proof := &qcommercePODSource{tenant: f.scope.TenantID, owner: riderID, asset: uuid.NewString(), task: task.ID, ready: true}
	integrationfixture.ReadyDeliveryPhoto(t, ctx, pool, rider.TenantID, rider.Country, rider.Subject, task.ID, proof.asset, f.clock())
	tasks.SetMediaValidator(proof)
	wrong := "000000"
	if wrong == code.Code {
		wrong = "111111"
	}
	for i := 0; i < 5; i++ {
		if _, _, e = tasks.CompleteDelivery(rider, "auto-wrong-code-"+uuid.NewString(), task.ID, task.Revision, fulfillment.CompletionRequest{OTP: wrong, BlurredPhotoAssetID: proof.asset, CashCollected: true}); !errors.Is(e, fulfillment.ErrForbidden) {
			t.Fatalf("wrong code accepted/count rolled back %d %v", i, e)
		}
	}
	if _, e = restarted.CustomerOTP(ctx, scope, taskID); !errors.Is(e, qcommercedispatch.ErrCodeExpired) {
		t.Fatalf("guess lockout missing %v", e)
	}
	codes, e := restarted.CustomerCodes(ctx, scope, current.ID)
	if e != nil || len(codes) != 1 || codes[0].State != "LOCKED" || codes[0].Code != "" {
		t.Fatalf("locked code leaked %#v %v", codes, e)
	}
	status, replay, e := restarted.ReissueOTP(ctx, scope, taskID, "customer-code-reissue-0001", code.Revision)
	if e != nil || replay || status.Revision != code.Revision+1 {
		t.Fatal(status, e)
	}
	if _, replay, e = restarted.ReissueOTP(ctx, scope, taskID, "customer-code-reissue-0001", code.Revision); e != nil || !replay {
		t.Fatal("code reissue replay", e)
	}
	newCode, e := restarted.CustomerOTP(ctx, scope, taskID)
	if e != nil || newCode.Code == code.Code || newCode.Revision != code.Revision+1 {
		t.Fatal("old code was not invalidated", e)
	}
	if _, _, e = tasks.CompleteDelivery(rider, "auto-old-code-rejected", task.ID, task.Revision, fulfillment.CompletionRequest{OTP: code.Code, BlurredPhotoAssetID: proof.asset, CashCollected: true}); !errors.Is(e, fulfillment.ErrForbidden) {
		t.Fatalf("revoked code completed delivery %v", e)
	}
	task, _, e = tasks.CompleteDelivery(rider, "auto-customer-code-completion", task.ID, task.Revision, fulfillment.CompletionRequest{OTP: newCode.Code, BlurredPhotoAssetID: proof.asset, CashCollected: true})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = tasks.ProcessDeliveryEvents(ctx, bridge, 100); e != nil {
		t.Fatal(e)
	}
	var originalAuthority []byte
	if e = pool.QueryRow(ctx, `SELECT authority FROM fulfillment.settlement_task_origins WHERE task_id=$1 AND earning_minor=$2`, taskID, expected).Scan(&originalAuthority); e != nil {
		t.Fatal("governed labor origin missing", e)
	}
	var original map[string]any
	json.Unmarshal(originalAuthority, &original)
	if original["policy_revision"] != float64(1) {
		t.Fatal("accepted earning origin repriced")
	}
	if verifyRider {
		var entry settlementsource.Entry
		e = runtime.QueryRow(ctx, `SELECT id::text,reference_id::text,kind,gross_minor,commission_minor,tax_minor,net_minor,currency,calculation_version,source_kind,source_snapshot,source_fingerprint FROM fulfillment.ledger_entries WHERE tenant_id=$1 AND country='IN' AND account_identity_id=$2 AND reference_id=$3 AND source_kind='RIDER_TASK'`, f.scope.TenantID, riderID, taskID).Scan(&entry.ID, &entry.ReferenceID, &entry.Kind, &entry.GrossMinor, &entry.CommissionMinor, &entry.TaxMinor, &entry.NetMinor, &entry.Currency, &entry.CalculationVersion, &entry.SourceKind, &entry.SourceSnapshot, &entry.SourceFingerprint)
		if e != nil {
			t.Fatal("actual delivered rider did not produce original earned terms", e)
		}
		commission, _ := financial.BasisPoints(expected, 500, false)
		tax, _ := financial.BasisPoints(commission, 500, false)
		if entry.GrossMinor != expected || entry.CommissionMinor != commission || entry.TaxMinor != tax || entry.NetMinor != expected-commission-tax || entry.Currency != "INR" {
			t.Fatal("rider payable did not use actual original delivery earning", entry)
		}
		payee := settlementsource.Scope{TenantID: f.scope.TenantID, Country: "IN", AccountID: riderID, ApplicationRole: "RIDER"}
		validate := func(p *pgxpool.Pool, s settlementsource.Scope, entries []settlementsource.Entry) (settlementsource.Snapshot, error) {
			t.Helper()
			tx, er := p.Begin(ctx)
			if er != nil {
				t.Fatal(er)
			}
			defer tx.Rollback(ctx)
			return settlementsource.Validate(ctx, tx, s, entries)
		}
		first, er := validate(runtime, payee, []settlementsource.Entry{entry})
		if er != nil || first.AmountMinor != entry.NetMinor || first.Currency != "INR" || len(first.Fingerprint) != 64 {
			t.Fatal("actual governed rider authority rejected", first, er)
		}
		adminProof, er := validate(admin, payee, []settlementsource.Entry{entry})
		if er != nil || adminProof != first {
			t.Fatal("narrow admin rider projection grants or original proof changed", adminProof, er)
		}
		for _, change := range []func(*settlementsource.Entry){func(v *settlementsource.Entry) { v.GrossMinor++; v.NetMinor++ }, func(v *settlementsource.Entry) { v.SourceFingerprint = "" }, func(v *settlementsource.Entry) { v.ReferenceID = uuid.NewString() }} {
			bad := entry
			change(&bad)
			if _, er = validate(runtime, payee, []settlementsource.Entry{bad}); !errors.Is(er, settlementsource.ErrIneligible) {
				t.Fatal("forged rider cash authority accepted", er)
			}
		}
		wrong := payee
		wrong.AccountID = uuid.NewString()
		if _, er = validate(runtime, wrong, []settlementsource.Entry{entry}); !errors.Is(er, settlementsource.ErrIneligible) {
			t.Fatal("another rider took delivered earnings", er)
		}
		// Country policy changes after acceptance cannot change the agreed net.
		exec(`UPDATE fulfillment.policies SET commission_basis_points=9000,tax_basis_points=0 WHERE tenant_id=$1 AND country='IN'`, f.scope.TenantID)
		after, er := validate(runtime, payee, []settlementsource.Entry{entry})
		if er != nil || after != first {
			t.Fatal("current payout policy repriced delivered labor", after, er)
		}
		// A genuine collected-cash customer refund is independently signed. It
		// removes customer funds, not the rider's already delivered labor.
		cashSecret := []byte("synthetic-governed-rider-cash-refund-secret")
		if er = f.payments.SetCashRefundProvider(f.provider, cashSecret); er != nil {
			t.Fatal(er)
		}
		collected, er := f.payments.Get(paymentScope(f.scope), placed.Payment.ID)
		if er != nil || collected.CODCollectedAmount == nil || collected.CODCollectedAmount.AmountMinor != collected.Amount.AmountMinor {
			t.Fatal("actual delivery did not verify original COD collection", collected, er)
		}
		allocation, er := f.payments.RefundAllocationOnce(ctx, paymentScope(f.scope), collected.ID, "delivered-rider-original-customer-refund", collected.Amount, "Original collected customer payment refunded")
		if er != nil {
			t.Fatal(er)
		}
		body, _ := json.Marshal(payment.ProviderEvent{EventID: "rider-customer-refund-" + uuid.NewString(), TenantID: f.scope.TenantID, Country: "IN", CustomerID: f.scope.CustomerID, PaymentID: collected.ID, AllocationID: allocation.AllocationID, ProviderReference: collected.OrderReference, ProviderRefundReference: allocation.ProviderRefundReference, Status: payment.StatusRefunded, AmountMinor: collected.Amount.AmountMinor, Currency: collected.Amount.Currency})
		refunded, _, er := f.payments.HandleWebhook(payment.MethodCOD, payment.Sign(cashSecret, body), body)
		if er != nil || refunded.Status != payment.StatusRefunded {
			t.Fatal("signed original customer refund did not settle", refunded, er)
		}
		after, er = validate(runtime, payee, []settlementsource.Entry{entry})
		if er != nil || after != first {
			t.Fatal("customer refund erased or repriced earned rider labor", after, er)
		}
	}
	if _, e = restarted.CustomerOTP(ctx, scope, taskID); !errors.Is(e, qcommercedispatch.ErrNotFound) {
		t.Fatalf("terminal delivery code still exposed %v", e)
	}
}
