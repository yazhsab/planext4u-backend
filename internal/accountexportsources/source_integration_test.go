//go:build integration

package accountexportsources

import (
	"bytes"
	"context"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	ae "github.com/yazhsab/planext4u-backend/internal/accountexport"
	"github.com/yazhsab/planext4u-backend/internal/emergency"
	"github.com/yazhsab/planext4u-backend/internal/gateway"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/localverticals"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestPostgresAccountExportSourcesAreOwnerScopedReadOnlyAndBounded(t *testing.T) {
	ctx, pool := integrationfixture.Database(t, "ACCOUNT_EXPORT_SOURCES_DATABASE_TEST_URL")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	tenant, owner, other, session := "b"+uuid.NewString()[1:], "a"+uuid.NewString()[1:], uuid.NewString(), uuid.NewString()
	exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,clock_timestamp()),($3,$2,'fixture',$3,clock_timestamp())`, owner, tenant, other)
	exec(`INSERT INTO identity.sessions(id,identity_id,tenant_id,country,device_id,device_reference,refresh_expires_at,authenticated_at,last_seen_at) VALUES($1,$2,$3,'IN','fixture-device','fixture-reference',clock_timestamp()+interval '1 hour',clock_timestamp(),clock_timestamp())`, session, owner, tenant)
	actor := ae.Actor{Scope: ae.Scope{TenantID: tenant, Country: "IN", SubjectID: owner}, SessionID: session} // Roles intentionally empty: retained ownership survives role removal.
	var cutoff time.Time
	if err := pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&cutoff); err != nil {
		t.Fatal(err)
	}
	purposePool := func(role string) *pgxpool.Pool {
		cfg := pool.Config()
		cfg.MaxConns = 1
		cfg.MinConns = 0
		cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error { _, err := c.Exec(ctx, "SET ROLE "+role); return err }
		v, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(v.Close)
		return v
	}
	txn := purposePool("planext4u_transaction_runtime")
	local, err := localverticals.NewPostgresService(txn, time.Now, bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	emergencyService, err := emergency.NewPostgresService(txn, time.Now, bytes.Repeat([]byte{8}, 32))
	if err != nil {
		t.Fatal(err)
	}
	options := func(group string) Options {
		return Options{Group: group, CursorKey: bytes.Repeat([]byte{5}, 32), Transforms: map[string]Transform{"transaction.classified_listings": local.ExportClassifiedContacts, "transaction.emergency_requests": emergencyService.ExportRequestLocations, "transaction.emergency_messages": emergencyService.ExportMessages}, TransformReady: map[string]func(context.Context) error{"transaction.classified_listings": local.AccountExportReady, "transaction.emergency_requests": emergencyService.AccountExportReady, "transaction.emergency_messages": emergencyService.AccountExportReady}}
	}
	sources := map[string]*Source{}
	for _, group := range Groups() {
		p := txn
		if group != "transaction" {
			role := group
			if group == "administration" {
				role = "admin"
			}
			p = purposePool("planext4u_" + role + "_runtime")
		}
		s, err := NewSource(p, options(group))
		if err != nil {
			t.Fatal(err)
		}
		sources[group] = s
		t.Run("schema_"+group, func(t *testing.T) {
			if err := s.Ready(ctx); err != nil {
				t.Fatal(err)
			}
			for _, d := range s.Datasets() {
				_, err = s.Page(ctx, actor, ae.SourceRequest{JobID: uuid.NewString(), Dataset: d.ID, CutoffAt: cutoff, Limit: 1})
				if err != nil {
					t.Errorf("dataset %s: %v", d.ID, err)
				}
			}
		})
	}
	if t.Failed() {
		return
	}
	s := sources["transaction"]
	t.Run("every_scoped_relation_in_join_has_its_own_scope_predicate", func(t *testing.T) {
		pattern := regexp.MustCompile(`(?:^|\bJOIN\s+)([a-z_]+)\.([a-z_]+)\s+([a-z]+)\b`)
		for _, d := range allDefinitions() {
			for _, m := range pattern.FindAllStringSubmatch(d.from, -1) {
				var columns int
				if err := pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_schema=$1 AND table_name=$2 AND column_name IN('tenant_id','country')`, m[1], m[2]).Scan(&columns); err != nil {
					t.Fatal(err)
				}
				if columns == 2 && (!strings.Contains(d.where, m[3]+".tenant_id") || !strings.Contains(d.where, m[3]+".country")) {
					t.Errorf("dataset %s does not scope relation %s.%s alias %s", d.dataset.ID, m[1], m[2], m[3])
				}
			}
		}
	})
	pageFor := func(t *testing.T, group, dataset string) ae.SourcePage {
		t.Helper()
		page, err := sources[group].Page(ctx, actor, ae.SourceRequest{JobID: uuid.NewString(), Dataset: group + "." + dataset, CutoffAt: cutoff, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		return page
	}
	seal := func(key []byte, aad string, plain []byte) []byte {
		t.Helper()
		block, _ := aes.NewCipher(key)
		aead, _ := cipher.NewGCM(block)
		nonce := make([]byte, aead.NonceSize())
		if _, err := rand.Read(nonce); err != nil {
			t.Fatal(err)
		}
		return aead.Seal(nonce, nonce, plain, []byte(aad))
	}
	t.Run("owner_cutoff_cursor_restart_and_current_state", func(t *testing.T) {
		ids := []string{uuid.NewString(), uuid.NewString(), uuid.NewString()}
		for _, id := range ids {
			exec(`INSERT INTO commerce.customer_addresses(id,tenant_id,country,customer_identity_id,label,postal_code,locality,created_at,updated_at) VALUES($1,$2,'IN',$3,'Own address','600001','Own locality',$4,$4)`, id, tenant, owner, cutoff.Add(-time.Second))
		}
		exec(`INSERT INTO commerce.customer_addresses(id,tenant_id,country,customer_identity_id,label,postal_code,locality,created_at,updated_at) VALUES($1,$2,'IN',$3,'Foreign address','600001','Foreign locality',$4,$4),($5,$2,'NG',$6,'Other country','100001','Foreign locality',$4,$4),($7,$2,'IN',$6,'After cutoff','600001','New locality',$8,$8)`, uuid.NewString(), tenant, other, cutoff.Add(-time.Second), uuid.NewString(), owner, uuid.NewString(), cutoff.Add(time.Second))
		request := ae.SourceRequest{JobID: uuid.NewString(), Dataset: "transaction.addresses", CutoffAt: cutoff, Limit: 1}
		first, err := s.Page(ctx, actor, request)
		if err != nil || first.Complete || len(first.Records) != 1 || first.NextCursor == "" {
			t.Fatal("first page", err)
		}
		restarted, err := NewSource(txn, options("transaction"))
		if err != nil {
			t.Fatal(err)
		}
		request.Cursor = first.NextCursor
		second, err := restarted.Page(ctx, actor, request)
		if err != nil || len(second.Records) != 1 || bytes.Equal(first.Records[0], second.Records[0]) {
			t.Fatal("restart pagination", err)
		}
		changed := actor
		changed.SubjectID = other
		if _, err = s.Page(ctx, changed, request); !errors.Is(err, ae.ErrInvalid) {
			t.Fatal("foreign cursor adopted", err)
		}
		changed = actor
		changed.Country = "NG"
		if _, err = s.Page(ctx, changed, request); !errors.Is(err, ae.ErrInvalid) {
			t.Fatal("cross-country cursor", err)
		}
		changed = actor
		changed.TenantID = uuid.NewString()
		if _, err = s.Page(ctx, changed, request); !errors.Is(err, ae.ErrInvalid) {
			t.Fatal("cross-tenant cursor", err)
		}
		for _, change := range []func(*ae.SourceRequest){func(r *ae.SourceRequest) { r.JobID = uuid.NewString() }, func(r *ae.SourceRequest) { r.Dataset = "transaction.payments" }, func(r *ae.SourceRequest) { r.CutoffAt = r.CutoffAt.Add(-time.Second) }} {
			foreign := request
			change(&foreign)
			if _, err = s.Page(ctx, actor, foreign); !errors.Is(err, ae.ErrInvalid) {
				t.Fatal("cursor escaped original job/dataset/cutoff", err)
			}
		}
		request.Cursor = second.NextCursor
		last, err := s.Page(ctx, actor, request)
		if err != nil || !last.Complete || len(last.Records) != 1 {
			t.Fatal("last page", err)
		}
		// Current state is not falsely filtered by updated_at after job cutoff.
		exec(`INSERT INTO wallet.accounts(tenant_id,country,customer_identity_id,balance_points,revision,updated_at) VALUES($1,'IN',$2,0,1,$3)`, tenant, owner, cutoff.Add(time.Hour))
		page, err := s.Page(ctx, actor, ae.SourceRequest{JobID: uuid.NewString(), Dataset: "transaction.points_account", CutoffAt: cutoff, Limit: 1})
		if err != nil || len(page.Records) != 1 {
			t.Fatal("current state disappeared", err)
		}
	})
	t.Run("private_snapshots_and_notification_credentials_are_not_exported", func(t *testing.T) {
		order, payment, asset := uuid.NewString(), uuid.NewString(), uuid.NewString()
		secret := "PRIVATE_INTERNAL_CANARY_DO_NOT_EXPORT"
		snapshot, _ := json.Marshal(map[string]any{"subtotal": map[string]any{"amount_minor": 100, "currency": "INR"}, "total": map[string]any{"amount_minor": 100, "currency": "INR"}, "lines": []map[string]any{{"item_name": "Own purchased item", "variant_name": "One unit", "quantity": 1, "unit_price": map[string]any{"amount_minor": 100, "currency": "INR"}, "line_total": map[string]any{"amount_minor": 100, "currency": "INR"}, "source_proof": secret}}, "qcommerce_route": map[string]any{"riders": []string{secret}, "evidence_reference": secret}, "cash_tender": map[string]any{"funding_proof": secret}})
		exec(`INSERT INTO ordering.orders(id,tenant_id,country,customer_identity_id,revision,status,checkout_snapshot,allowed_actions,created_at,updated_at) VALUES($1,$2,'IN',$3,1,'PLACED',$4,'{}',$5,$5)`, order, tenant, owner, snapshot, cutoff.Add(-time.Second))
		exec(`INSERT INTO payment.payments(id,tenant_id,country,customer_identity_id,order_reference,method,status,amount_minor,currency,provider_reference,idempotency_key,request_fingerprint,payer,created_at,updated_at) VALUES($1,$2,'IN',$3,$4,'RAZORPAY','UNKNOWN',100,'INR',$5,'private-fixture-key',$6,$7,$8,$8)`, payment, tenant, owner, order, secret, strings.Repeat("b", 64), `{"email":"counterparty-private@example.test"}`, cutoff.Add(-time.Second))
		exec(`INSERT INTO media.assets(id,tenant_id,country,owner_id,object_key,content_type,size_bytes,checksum_sha256,status,classification,purpose,lifecycle_state,upload_expires_at,version,ready_at,created_at,updated_at) VALUES($1,$2,'IN',$3,$4,'image/jpeg',100,$5,'READY','RESTRICTED','IDENTITY_DOCUMENT','READY',$6::timestamptz+interval '1 hour',1,$6,$6,$6)`, asset, tenant, owner, secret, strings.Repeat("c", 64), cutoff.Add(-time.Second))
		exec(`INSERT INTO notification.deliveries(id,tenant_id,country,subject_id,recipient_ref,channel,purpose,template_key,template_version,locale,rendered_subject,rendered_body,status,idempotency_key,created_at,updated_at) VALUES($1,$2,'IN',$3,$4,'PUSH','TRANSACTIONAL','receipt',1,'en',$4,$4,'QUEUED','private-notification-key',$5,$5)`, uuid.NewString(), tenant, owner, secret, cutoff.Add(-time.Second))
		for _, v := range []struct{ group, dataset string }{{"transaction", "orders"}, {"transaction", "payments"}, {"media", "assets"}, {"notification", "deliveries"}} {
			page := pageFor(t, v.group, v.dataset)
			if len(page.Records) != 1 {
				t.Fatalf("missing own %s", v.dataset)
			}
			raw, _ := json.Marshal(page)
			if bytes.Contains(raw, []byte(secret)) || bytes.Contains(raw, []byte("counterparty-private@example.test")) {
				t.Fatalf("private field escaped %s", v.dataset)
			}
		}
		page := pageFor(t, "transaction", "order_lines")
		if !bytes.Contains(page.Records[0], []byte("Own purchased item")) {
			t.Fatal("purchased item name was omitted")
		}
	})
	t.Run("owner_domain_decryption_works_with_single_connection", func(t *testing.T) {
		listing, request, message := uuid.NewString(), uuid.NewString(), uuid.NewString()
		contact := seal(bytes.Repeat([]byte{7}, 32), "classified:"+listing, []byte("+919999000111"))
		location, _ := json.Marshal(emergency.Location{Latitude: 12, Longitude: 80, AccuracyM: 25, CapturedAt: cutoff.Add(-time.Minute)})
		exec(`INSERT INTO local_verticals.classified_listings(id,tenant_id,country,owner_identity_id,revision,category,title,description,price_amount_minor,currency,locality,status,plan,encrypted_contact,contact_last4,expires_at,created_at,updated_at) VALUES($1,$2,'IN',$3,1,'PRODUCTS','Own retained listing','Own description',100,'INR','Own locality','WITHDRAWN','STANDARD',$4,'0111',$5,$6,$6)`, listing, tenant, owner, contact, cutoff.Add(time.Hour), cutoff.Add(-time.Second))
		exec(`INSERT INTO emergency.requests(id,tenant_id,country,requester_identity_id,revision,category,description,priority,status,location_consent,encrypted_location,location_captured_at,sla_deadline,created_at,updated_at) VALUES($1,$2,'IN',$3,1,'MEDICAL','Own retained request','HIGH','OPEN',true,$4,$5,$6,$7,$7)`, request, tenant, owner, seal(bytes.Repeat([]byte{8}, 32), request+":location", location), cutoff.Add(-time.Minute), cutoff.Add(time.Hour), cutoff.Add(-time.Second))
		exec(`INSERT INTO emergency.communications(id,tenant_id,country,request_id,sender_identity_id,body_ciphertext,delivery_status,created_at) VALUES($1,$2,'IN',$3,$4,$5,'DELIVERED',$6)`, message, tenant, request, owner, seal(bytes.Repeat([]byte{8}, 32), request+":message:"+message, []byte("Own original emergency message")), cutoff.Add(-time.Second))
		for _, v := range []struct{ dataset, expected string }{{"classified_listings", "+919999000111"}, {"emergency_requests", "latitude"}, {"emergency_messages", "Own original emergency message"}} {
			page := pageFor(t, "transaction", v.dataset)
			if len(page.Records) != 1 || !bytes.Contains(page.Records[0], []byte(v.expected)) {
				t.Fatalf("owner decryption omitted %s", v.dataset)
			}
			if bytes.Contains(page.Records[0], []byte("ciphertext")) {
				t.Fatal("ciphertext escaped")
			}
		}
		// Unknown ciphertext cannot silently become missing/empty content.
		exec(`UPDATE local_verticals.classified_listings SET encrypted_contact=$2 WHERE id=$1`, listing, []byte("invalid retained ciphertext"))
		if _, err := s.Page(ctx, actor, ae.SourceRequest{JobID: uuid.NewString(), Dataset: "transaction.classified_listings", CutoffAt: cutoff, Limit: 100}); err == nil {
			t.Fatal("unreadable contact marked complete")
		}
		exec(`UPDATE local_verticals.classified_listings SET encrypted_contact=$2 WHERE id=$1`, listing, contact)
		// Enforced technical bound errors instead of truncating source content.
		exec(`UPDATE local_verticals.classified_listings SET description=repeat('x',1100000) WHERE id=$1`, listing)
		if _, err := s.Page(ctx, actor, ae.SourceRequest{JobID: uuid.NewString(), Dataset: "transaction.classified_listings", CutoffAt: cutoff, Limit: 100}); !errors.Is(err, ae.ErrTooLarge) {
			t.Fatal("oversized record did not fail closed", err)
		}
		exec(`UPDATE local_verticals.classified_listings SET description='Own description' WHERE id=$1`, listing)
	})
	t.Run("post_query_current_session_check_and_fresh_session_resume", func(t *testing.T) {
		short := uuid.NewString()
		var deadline time.Time
		if err := pool.QueryRow(ctx, `INSERT INTO identity.sessions(id,identity_id,tenant_id,country,device_id,device_reference,refresh_expires_at,authenticated_at,last_seen_at) VALUES($1,$2,$3,'IN','fixture-short','fixture-short',clock_timestamp()+interval '400 milliseconds',clock_timestamp(),clock_timestamp()) RETURNING refresh_expires_at`, short, owner, tenant).Scan(&deadline); err != nil {
			t.Fatal(err)
		}
		entered := false
		opts := options("transaction")
		opts.Transforms["transaction.classified_listings"] = func(ctx context.Context, tx pgx.Tx, a ae.Actor, records []json.RawMessage) ([]json.RawMessage, error) {
			entered = true
			if _, err := tx.Exec(ctx, `SELECT pg_sleep(GREATEST(0,EXTRACT(EPOCH FROM($1::timestamptz-clock_timestamp())))+0.02)`, deadline); err != nil {
				return nil, err
			}
			return local.ExportClassifiedContacts(ctx, tx, a, records)
		}
		withWait, err := NewSource(txn, opts)
		if err != nil {
			t.Fatal(err)
		}
		shortActor := actor
		shortActor.SessionID = short
		if _, err = withWait.Page(ctx, shortActor, ae.SourceRequest{JobID: uuid.NewString(), Dataset: "transaction.classified_listings", CutoffAt: cutoff, Limit: 100}); !errors.Is(err, ae.ErrAuthRequired) {
			t.Fatal("session expiring during owner read returned content", err)
		}
		if !entered {
			t.Fatal("fixture did not reach the post-query authority boundary")
		}
		request := ae.SourceRequest{JobID: uuid.NewString(), Dataset: "transaction.addresses", CutoffAt: cutoff, Limit: 1}
		first, err := s.Page(ctx, actor, request)
		if err != nil || first.NextCursor == "" {
			t.Fatal(err)
		}
		fresh := uuid.NewString()
		exec(`INSERT INTO identity.sessions(id,identity_id,tenant_id,country,device_id,device_reference,refresh_expires_at,authenticated_at,last_seen_at) VALUES($1,$2,$3,'IN','fixture-fresh','fixture-fresh',clock_timestamp()+interval '1 hour',clock_timestamp(),clock_timestamp())`, fresh, owner, tenant)
		resumed := actor
		resumed.SessionID = fresh
		request.Cursor = first.NextCursor
		if page, err := s.Page(ctx, resumed, request); err != nil || len(page.Records) != 1 {
			t.Fatal("fresh same-owner session could not resume", err)
		}
	})
	t.Run("actual_owner_fields_and_private_counterparty_exclusion", func(t *testing.T) {
		exec(`INSERT INTO support.tickets(id,tenant_id,country,owner_identity_id,owner_role,category,subject,related_reference,priority,status,create_idempotency_key,request_fingerprint,created_at,updated_at) VALUES($1,$2,'IN',$3,'CUSTOMER','OTHER','Own support subject','','NORMAL','OPEN','fixture-create-key',$4,$5,$5)`, uuid.NewString(), tenant, owner, strings.Repeat("a", 64), cutoff.Add(-time.Second))
		page, err := sources["support"].Page(ctx, actor, ae.SourceRequest{JobID: uuid.NewString(), Dataset: "support.tickets", CutoffAt: cutoff, Limit: 100})
		if err != nil || len(page.Records) != 1 {
			t.Fatal("support own history", err)
		}
		var value map[string]any
		if err = json.Unmarshal(page.Records[0], &value); err != nil {
			t.Fatal(err)
		}
		if value["subject"] != "Own support subject" || value["request_fingerprint"] != nil || value["create_idempotency_key"] != nil {
			t.Fatal("unapproved source fields")
		}
	})
	t.Run("foreign_scope_children_cannot_borrow_ownership_from_parent_fk", func(t *testing.T) {
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := pool.Exec(ctx, q, args...); err != nil {
				t.Fatal(err)
			}
		}
		foreignTenant := uuid.NewString()
		canary := "FOREIGN_SCOPE_CHILD_CANARY"
		created := cutoff.Add(-time.Second)
		var ticket, request string
		if err := pool.QueryRow(ctx, `SELECT id::text FROM support.tickets WHERE tenant_id=$1 AND country='IN' AND owner_identity_id=$2 LIMIT 1`, tenant, owner).Scan(&ticket); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `SELECT id::text FROM emergency.requests WHERE tenant_id=$1 AND country='IN' AND requester_identity_id=$2 LIMIT 1`, tenant, owner).Scan(&request); err != nil {
			t.Fatal(err)
		}
		restaurant, home := uuid.NewString(), uuid.NewString()
		exec(`INSERT INTO food.restaurants(id,tenant_id,country,owner_identity_id,name,cuisine,postal_codes,rating,verified,open,accept_until_minute,preparation_minutes,delivery_fee_minor,minimum_order_minor,currency,updated_at) VALUES($1,$2,'IN',$3,'Own retained kitchen','{}','{}',0,false,false,1440,20,0,0,'INR',$4)`, restaurant, tenant, owner, created)
		exec(`INSERT INTO local_verticals.home_listings(id,tenant_id,country,owner_identity_id,revision,title,property_type,purpose,locality,latitude,longitude,area_sq_ft,bedrooms,price_amount_minor,currency,status,kyc_verified,plan,estimate,created_at,updated_at) VALUES($1,$2,'IN',$3,1,'Own retained home','HOUSE','SALE','Own locality',12,80,100,1,100,'INR','DRAFT',false,'STANDARD','{}',$4,$4)`, home, tenant, owner, created)
		// Every child FK below permits these malformed retained links. Both a
		// foreign tenant and a foreign country must be independently excluded.
		for _, scope := range []struct{ tenant, country, marker string }{{tenant, "IN", "OWN_RETAINED_CHILD"}, {foreignTenant, "IN", canary}, {tenant, "NG", canary}} {
			exec(`INSERT INTO support.messages(id,tenant_id,country,ticket_id,author_type,author_identity_id,body,request_fingerprint,created_at) VALUES($1,$2,$3,$4,'SUPPORT','private-staff',$5,$6,$7)`, uuid.NewString(), scope.tenant, scope.country, ticket, scope.marker, strings.Repeat("d", 64), created)
			exec(`INSERT INTO emergency.timeline(id,tenant_id,country,request_id,actor_identity_id,event_type,detail,created_at) VALUES($1,$2,$3,$4,$5,$6,'{}',$7)`, uuid.NewString(), scope.tenant, scope.country, request, other, scope.marker, created)
			message := uuid.NewString()
			exec(`INSERT INTO emergency.communications(id,tenant_id,country,request_id,sender_identity_id,body_ciphertext,delivery_status,created_at) VALUES($1,$2,$3,$4,$5,$6,'DELIVERED',$7)`, message, scope.tenant, scope.country, request, other, seal(bytes.Repeat([]byte{8}, 32), request+":message:"+message, []byte(scope.marker)), created)
			cart := uuid.NewString()
			exec(`INSERT INTO food.carts(id,tenant_id,country,customer_identity_id,restaurant_id,revision,postal_code,lines,subtotal_minor,delivery_fee_minor,tax_minor,total_minor,currency,pricing_version,expires_at,updated_at) VALUES($1,$2,$3,$4,$5,1,'600001','[]',100,0,0,100,'INR','fixture',$6,$7)`, cart, scope.tenant, scope.country, other, restaurant, cutoff.Add(time.Hour), created)
			exec(`INSERT INTO food.orders(id,tenant_id,country,customer_identity_id,restaurant_id,revision,status,lines,subtotal_minor,delivery_fee_minor,tax_minor,total_minor,currency,pricing_version,payment_reference,payment_status,accept_by,created_at,updated_at,source_cart_id,postal_code,payment_method) VALUES($1,$2,$3,$4,$5,1,$6,'[]',100,0,0,100,'INR','fixture','fixture-reference','PENDING',$7,$8,$8,$9,'600001','RAZORPAY')`, uuid.NewString(), scope.tenant, scope.country, other, restaurant, scope.marker, cutoff.Add(time.Hour), created, cart)
			exec(`INSERT INTO local_verticals.home_inquiries(id,tenant_id,country,listing_id,buyer_identity_id,message,status,response,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,'OPEN',$6,$7,$7)`, uuid.NewString(), scope.tenant, scope.country, home, other, scope.marker, created)
			exec(`INSERT INTO local_verticals.home_visits(id,tenant_id,country,listing_id,visitor_identity_id,scheduled_at,status,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$8)`, uuid.NewString(), scope.tenant, scope.country, home, other, cutoff.Add(time.Hour), scope.marker, created)
		}
		for _, v := range []struct{ group, dataset string }{{"support", "ticket_messages"}, {"transaction", "emergency_history"}, {"transaction", "emergency_messages"}, {"transaction", "restaurant_orders"}, {"transaction", "home_owner_inquiries"}, {"transaction", "home_owner_visits"}} {
			page := pageFor(t, v.group, v.dataset)
			raw, _ := json.Marshal(page)
			if bytes.Contains(raw, []byte(canary)) {
				t.Fatalf("foreign scoped child escaped %s", v.dataset)
			}
			if !bytes.Contains(raw, []byte("OWN_RETAINED_CHILD")) {
				t.Fatalf("valid same-scope child disappeared from %s", v.dataset)
			}
		}
	})
	t.Run("opaque_legacy_identity_has_no_guessed_uuid_ownership", func(t *testing.T) {
		legacy := ae.Actor{Scope: ae.Scope{TenantID: "tenant-opaque-export-fixture", Country: "IN", SubjectID: "opaque-export-owner"}, SessionID: "opaque-export-session"}
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,clock_timestamp())`, legacy.SubjectID, legacy.TenantID)
		exec(`INSERT INTO identity.sessions(id,identity_id,tenant_id,country,device_id,device_reference,refresh_expires_at,authenticated_at,last_seen_at) VALUES($1,$2,$3,'IN','opaque-device','opaque-device',clock_timestamp()+interval '1 hour',clock_timestamp(),clock_timestamp())`, legacy.SessionID, legacy.SubjectID, legacy.TenantID)
		for _, v := range []struct{ group, dataset string }{{"transaction", "addresses"}, {"administration", "franchise_earnings"}, {"catalog", "product_questions"}, {"media", "assets"}, {"notification", "deliveries"}, {"support", "tickets"}} {
			page, err := sources[v.group].Page(ctx, legacy, ae.SourceRequest{JobID: uuid.NewString(), Dataset: v.group + "." + v.dataset, CutoffAt: cutoff, Limit: 100})
			if err != nil || !page.Complete || len(page.Records) != 0 {
				t.Fatalf("opaque identity source %s failed or guessed UUID ownership: %v", v.dataset, err)
			}
		}
	})
	t.Run("uuid_index_predicate_preserves_case_sensitive_identity_scope", func(t *testing.T) {
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := pool.Exec(ctx, q, args...); err != nil {
				t.Fatal(err)
			}
		}
		upperSubject := strings.ToUpper(owner)
		if upperSubject == owner {
			t.Fatal("fixture requires a distinct uppercase alias")
		}
		upperSession := uuid.NewString()
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,clock_timestamp())`, upperSubject, tenant)
		exec(`INSERT INTO identity.sessions(id,identity_id,tenant_id,country,device_id,device_reference,refresh_expires_at,authenticated_at,last_seen_at) VALUES($1,$2,$3,'IN','uppercase-device','uppercase-device',clock_timestamp()+interval '1 hour',clock_timestamp(),clock_timestamp())`, upperSession, upperSubject, tenant)
		upper := ae.Actor{Scope: ae.Scope{TenantID: tenant, Country: "IN", SubjectID: upperSubject}, SessionID: upperSession}
		for _, dataset := range []string{"transaction.points_account", "transaction.orders"} {
			page, err := s.Page(ctx, upper, ae.SourceRequest{JobID: uuid.NewString(), Dataset: dataset, CutoffAt: cutoff, Limit: 100})
			if err != nil || !page.Complete || len(page.Records) != 0 {
				t.Fatalf("uppercase identity adopted lowercase UUID-owned %s: %v", dataset, err)
			}
		}
		// The canonical owner must still receive its original rows.
		for _, dataset := range []string{"points_account", "orders"} {
			if len(pageFor(t, "transaction", dataset).Records) != 1 {
				t.Fatal("canonical owner disappeared", dataset)
			}
		}
		// Text-owned domains retain exact uppercase ownership rather than
		// normalizing, rejecting, or borrowing the other identity's data.
		exec(`INSERT INTO support.tickets(id,tenant_id,country,owner_identity_id,owner_role,category,subject,priority,status,create_idempotency_key,request_fingerprint,created_at,updated_at) VALUES($1,$2,'IN',$3,'CUSTOMER','OTHER','Uppercase own support ticket','NORMAL','OPEN','uppercase-own-ticket-key',$4,$5,$5)`, uuid.NewString(), tenant, upperSubject, strings.Repeat("e", 64), cutoff.Add(-time.Second))
		page, err := sources["support"].Page(ctx, upper, ae.SourceRequest{JobID: uuid.NewString(), Dataset: "support.tickets", CutoffAt: cutoff, Limit: 100})
		raw, _ := json.Marshal(page)
		if err != nil || len(page.Records) != 1 || !bytes.Contains(raw, []byte("Uppercase own support ticket")) || bytes.Contains(raw, []byte("Own support subject")) {
			t.Fatal("text identity ownership was normalized", err)
		}
		upperTenant := strings.ToUpper(tenant)
		if upperTenant == tenant {
			t.Fatal("fixture requires a distinct uppercase tenant")
		}
		tenantOwner, tenantSession := uuid.NewString(), uuid.NewString()
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'fixture',$1,clock_timestamp())`, tenantOwner, upperTenant)
		exec(`INSERT INTO identity.sessions(id,identity_id,tenant_id,country,device_id,device_reference,refresh_expires_at,authenticated_at,last_seen_at) VALUES($1,$2,$3,'IN','uppercase-tenant-device','uppercase-tenant-device',clock_timestamp()+interval '1 hour',clock_timestamp(),clock_timestamp())`, tenantSession, tenantOwner, upperTenant)
		// A retained lower-UUID-tenant row cannot prove ownership by a distinct
		// uppercase TEXT tenant, even if its customer UUID happens to match.
		exec(`INSERT INTO wallet.accounts(tenant_id,country,customer_identity_id,balance_points,revision,updated_at) VALUES($1,'IN',$2,0,1,$3)`, tenant, tenantOwner, cutoff)
		aliasedTenant := ae.Actor{Scope: ae.Scope{TenantID: upperTenant, Country: "IN", SubjectID: tenantOwner}, SessionID: tenantSession}
		page, err = s.Page(ctx, aliasedTenant, ae.SourceRequest{JobID: uuid.NewString(), Dataset: "transaction.points_account", CutoffAt: cutoff, Limit: 100})
		if err != nil || !page.Complete || len(page.Records) != 0 {
			t.Fatal("uppercase tenant adopted a distinct canonical tenant's row", err)
		}
	})
	t.Run("http_requires_real_verified_bearer_and_ignores_forged_owner_headers", func(t *testing.T) {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		verifier, err := gateway.NewJWTVerifier(gateway.JWTVerifierConfig{Issuer: "fixture-export", Audience: "fixture-export", Keys: map[string]*rsa.PublicKey{"fixture": &key.PublicKey}, Now: func() time.Time { return cutoff }})
		if err != nil {
			t.Fatal(err)
		}
		encode := func(v any) string { b, _ := json.Marshal(v); return base64.RawURLEncoding.EncodeToString(b) }
		header := encode(map[string]string{"alg": "RS256", "typ": "JWT", "kid": "fixture"})
		claims := encode(map[string]any{"iss": "fixture-export", "aud": "fixture-export", "sub": owner, "sid": session, "tenant_id": tenant, "country": "IN", "roles": []string{"CUSTOMER"}, "iat": cutoff.Unix(), "nbf": cutoff.Unix() - 1, "exp": cutoff.Add(time.Hour).Unix()})
		unsigned := header + "." + claims
		digest := sha256.Sum256([]byte(unsigned))
		signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		token := unsigned + "." + base64.RawURLEncoding.EncodeToString(signature)
		handler, err := NewHandler(sources["support"], "support", verifier)
		if err != nil {
			t.Fatal(err)
		}
		path := "/v1/export-sources/support/support.tickets?job_id=" + uuid.NewString() + "&cutoff_at=" + cutoff.UTC().Format(time.RFC3339Nano) + "&limit=100"
		request := httptest.NewRequest("GET", path, nil)
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("X-Planext4u-Subject", other)
		request.Header.Set("X-Planext4u-Tenant", uuid.NewString())
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != 200 || !strings.Contains(response.Body.String(), "Own support subject") {
			t.Fatal("valid owner JWT did not reach scoped source", response.Code)
		}
		request = httptest.NewRequest("GET", path, nil)
		request.Header.Set("X-Planext4u-Subject", owner)
		request.Header.Set("X-Planext4u-Session", session)
		request.Header.Set("X-Planext4u-Tenant", tenant)
		request.Header.Set("X-Planext4u-Country", "IN")
		response = httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != 401 {
			t.Fatal("forged trusted headers bypassed verified user JWT", response.Code)
		}
	})
	t.Run("revocation_and_readonly_failure_do_not_become_empty_complete", func(t *testing.T) {
		broken := sources["support"]
		exec(`REVOKE SELECT ON support.messages FROM planext4u_support_runtime`)
		if err := broken.Ready(ctx); err == nil {
			t.Fatal("revoked source stayed ready")
		}
		_, err := broken.Page(ctx, actor, ae.SourceRequest{JobID: uuid.NewString(), Dataset: "support.ticket_messages", CutoffAt: cutoff, Limit: 1})
		if err == nil {
			t.Fatal("source outage became empty success")
		}
		exec(`GRANT SELECT ON support.messages TO planext4u_support_runtime`)
		// A decryption hook cannot mutate the owner source inside an export TX.
		opts := options("transaction")
		opts.Transforms["transaction.classified_listings"] = func(ctx context.Context, tx pgx.Tx, _ ae.Actor, records []json.RawMessage) ([]json.RawMessage, error) {
			_, err := tx.Exec(ctx, `UPDATE local_verticals.classified_listings SET title='Forbidden export write'`)
			return records, err
		}
		readonly, err := NewSource(txn, opts)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = readonly.Page(ctx, actor, ae.SourceRequest{JobID: uuid.NewString(), Dataset: "transaction.classified_listings", CutoffAt: cutoff, Limit: 1}); err == nil {
			t.Fatal("export allowed an owner write")
		}
		exec(`UPDATE identity.sessions SET revoked_at=clock_timestamp() WHERE id=$1`, session)
		if _, err = s.Page(ctx, actor, ae.SourceRequest{JobID: uuid.NewString(), Dataset: "transaction.orders", CutoffAt: cutoff, Limit: 1}); !errors.Is(err, ae.ErrAuthRequired) {
			t.Fatal("revoked session exported", err)
		}
	})
}
