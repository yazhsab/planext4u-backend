//go:build integration

package adminops_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

func TestPostgresCarrierApprovalReadersRequireExactCurrentOwnerEvidence(t *testing.T) {
	const key = "CARRIER_APPROVAL_READERS_DATABASE_TEST_URL"
	if raw := os.Getenv(key); raw != "" {
		target, err := url.Parse(raw)
		if err != nil || (target.Hostname() != "127.0.0.1" && target.Hostname() != "localhost") || !strings.HasPrefix(target.Path, "/p4u_authority_") {
			t.Fatal("carrier approval fixture requires a disposable loopback database")
		}
	}
	ctx, root := integrationfixture.Database(t, key)
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	ordering := integrationfixture.RuntimePool(t, ctx, root, "planext4u_ordering_owner")
	tenant, customer, vendor, orderID, generation := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	requester, approver := uuid.NewString(), uuid.NewString()
	const decide = `SELECT admin.current_carrier_consignment_decision($1,$2,$3,$4,$5,$6)`
	const enrolled = `SELECT supply.lock_approved_carrier_vendor($1,$2,$3)`
	assertDenied := func(err error) {
		t.Helper()
		var failure *pgconn.PgError
		if !errors.As(err, &failure) || failure.Code != "42501" {
			t.Fatalf("expected restricted SQL permission denial, got %v", err)
		}
	}
	for _, table := range []string{"admin.changes", "admin.operation_events", "supply.vendor_applications", "identity.identities", "identity.identity_roles"} {
		_, err := ordering.Exec(ctx, `SELECT 1 FROM `+table)
		assertDenied(err)
	}
	_, err := admin.Exec(ctx, decide, tenant, "IN", orderID, "change-"+strings.Repeat("a", 64), requester, approver)
	assertDenied(err)
	_, err = admin.Exec(ctx, enrolled, tenant, "IN", vendor)
	assertDenied(err)
	t.Run("decision is exact and belongs to the finalization transaction", func(t *testing.T) {
		type testCase struct {
			name, payloadField string
			payloadValue       any
			omitAudit          bool
		}
		cases := []testCase{
			{name: "exact"},
			{name: "missing reviewer audit", omitAudit: true},
			{name: "vendor is reviewer", payloadField: "vendor_id", payloadValue: approver},
			{name: "fractional revision", payloadField: "ordering_revision", payloadValue: 7.5},
			{name: "numeric string revision", payloadField: "ordering_revision", payloadValue: "7"},
			{name: "extra caller approval flag", payloadField: "approved", payloadValue: true},
			{name: "wrong public-key hash", payloadField: "verification_key_sha256", payloadValue: strings.Repeat("0", 64)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				change, correlation := "change-"+strings.Repeat("a", 32)+strings.ReplaceAll(uuid.NewString(), "-", ""), uuid.NewString()
				payload := map[string]any{"customer_id": customer, "vendor_id": vendor, "shipment_id": "", "ordering_revision": int64(7),
					"authority_id": "synthetic-carrier", "generation_id": generation, "consignment_reference": "synthetic-consignment",
					"provider_record_sha256": strings.Repeat("b", 64), "verification_key_sha256": strings.Repeat("c", 64)}
				if tc.payloadField != "" {
					payload[tc.payloadField] = tc.payloadValue
				}
				command, err := json.Marshal(map[string]any{"domain": "ORDER", "action": "APPROVE_CARRIER_CONSIGNMENT", "target_id": orderID,
					"correlation_id": correlation, "reason": "Synthetic fixture for the exact reviewed carrier terms", "payload": payload})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := admin.Exec(ctx, `WITH pending AS (
					INSERT INTO admin.changes (id,revision,tenant_id,country,command,risk,status,requested_by,created_at,updated_at)
					VALUES ($1,1,$2,'IN',$3,'HIGH','PENDING_APPROVAL',$4,statement_timestamp(),statement_timestamp()) RETURNING created_at)
					INSERT INTO admin.operation_events(tenant_id,country,actor_id,action,target_id,outcome,reason,correlation_id,created_at)
					SELECT $2,'IN',$4,'ORDER.APPROVE_CARRIER_CONSIGNMENT',$5,'SUCCEEDED','PENDING_APPROVAL',$6,created_at FROM pending`,
					change, tenant, command, requester, orderID, correlation); err != nil {
					t.Fatal(err)
				}
				check := func(q interface {
					QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
				}, country, target, maker, reviewer string, want bool) {
					t.Helper()
					var terms []byte
					if err := q.QueryRow(ctx, decide, tenant, country, target, change, maker, reviewer).Scan(&terms); err != nil || (len(terms) > 0) != want {
						t.Fatalf("carrier decision accepted=%t want=%t err=%v", len(terms) > 0, want, err)
					}
					if want {
						var decoded map[string]json.RawMessage
						if err := json.Unmarshal(terms, &decoded); err != nil || len(decoded) != len(payload) || string(decoded["provider_record_sha256"]) != `"`+strings.Repeat("b", 64)+`"` {
							t.Fatalf("owner did not receive the exact stable terms: %v", err)
						}
					}
				}
				check(ordering, "IN", orderID, requester, approver, false)
				tx, err := root.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback(ctx)
				exec := func(statement string, args ...any) {
					t.Helper()
					if _, err := tx.Exec(ctx, statement, args...); err != nil {
						t.Fatal(err)
					}
				}
				exec(`SET LOCAL ROLE planext4u_admin_runtime`)
				exec(`UPDATE admin.changes SET status='EXECUTED',approved_by=$2,revision=2,updated_at=clock_timestamp() WHERE id=$1`, change, approver)
				if !tc.omitAudit {
					exec(`INSERT INTO admin.operation_events(tenant_id,country,actor_id,action,target_id,outcome,reason,correlation_id,created_at)
						VALUES ($1,'IN',$2,'ORDER.APPROVE_CARRIER_CONSIGNMENT',$3,'SUCCEEDED','FOUR_EYES_APPROVED',$4,clock_timestamp())`, tenant, approver, orderID, correlation)
				}
				exec(`SET LOCAL ROLE planext4u_ordering_owner`)
				check(tx, "IN", orderID, requester, approver, tc.name == "exact")
				if tc.name == "exact" {
					check(tx, "NG", orderID, requester, approver, false)
					check(tx, "IN", uuid.NewString(), requester, approver, false)
					check(tx, "IN", orderID, requester, requester, false)
					check(tx, "IN", orderID, approver, requester, false)
				}
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				check(ordering, "IN", orderID, requester, approver, false)
			})
		}
	})
	t.Run("current vendor enrollment and identity are scoped and locked", func(t *testing.T) {
		exec := func(statement string, args ...any) {
			t.Helper()
			if _, err := root.Exec(ctx, statement, args...); err != nil {
				t.Fatal(err)
			}
		}
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at) VALUES($1,$2,'carrier-fixture',$1,clock_timestamp())`, vendor, tenant)
		exec(`INSERT INTO supply.vendor_applications(id,tenant_id,country,vendor_identity_id,revision,status,business_name,business_type,contact_name,verified,created_at,updated_at)
			VALUES(gen_random_uuid(),$1,'IN',$2,1,'APPROVED','Synthetic vendor','RETAIL','Synthetic contact',true,clock_timestamp(),clock_timestamp())`, tenant, vendor)
		check := func(scope, country string, want bool) {
			t.Helper()
			var allowed bool
			if err := ordering.QueryRow(ctx, enrolled, scope, country, vendor).Scan(&allowed); err != nil || allowed != want {
				t.Fatalf("carrier vendor admitted=%t want=%t err=%v", allowed, want, err)
			}
		}
		check(tenant, "IN", false)
		exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at) VALUES ($1,'VENDOR',clock_timestamp())`, vendor)
		check(tenant, "IN", true)
		check(tenant, "NG", false)
		check(uuid.NewString(), "IN", false)
		held, err := ordering.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer held.Rollback(ctx)
		var allowed bool
		if err := held.QueryRow(ctx, enrolled, tenant, "IN", vendor).Scan(&allowed); err != nil || !allowed {
			t.Fatalf("exact vendor could not retain enrollment authority: %v", err)
		}
		var free bool
		if err := root.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('commercialgeo:'||$1,0))`, tenant).Scan(&free); err != nil || free {
			t.Fatalf("concurrent enrollment/identity mutation was not fenced: %v", err)
		}
		if err := held.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		mutation, err := root.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer mutation.Rollback(ctx)
		if _, err := mutation.Exec(ctx, `DELETE FROM identity.identity_roles WHERE identity_id=$1 AND role='VENDOR'`, vendor); err != nil {
			t.Fatal(err)
		}
		check(tenant, "IN", false)
		if err := mutation.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		check(tenant, "IN", true)
		exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)
			VALUES ($1,$2,'SCHEDULED',clock_timestamp()-interval '2 days',clock_timestamp()-interval '1 day')`, uuid.NewString(), vendor)
		check(tenant, "IN", false)
	})
}
