//go:build integration

package adminshell

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

func TestPostgresEmailDeliveryReviewIsScopedCurrentAndRedacted(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "NOTIFICATION_REVIEW_DATABASE_TEST_URL")
	pool := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	policy, err := adminpolicy.NewService(pool, func() time.Time { return testNow })
	if err != nil {
		t.Fatal(err)
	}
	review, err := NewPostgresEmailDeliveryReview(pool, policy)
	if err != nil {
		t.Fatal(err)
	}
	if err := review.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	unprivileged := integrationfixture.RuntimePool(t, ctx, root, "planext4u_notification_runtime")
	if err := unprivileged.QueryRow(ctx, `SELECT count(*) FROM notification.admin_order_email_deliveries(NULL,'IN',NULL,NULL,NULL,NULL,25)`).Scan(new(int)); err == nil {
		t.Fatal("notification runtime can invoke the administrator projection")
	}
	tenant, foreign, actor := uuid.NewString(), uuid.NewString(), uuid.NewString()
	order, a, b, outside, nonIndia, push := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	// Fixture data is owned by the disposable database. Every private string
	// must stay outside the database projection and the HTTP representation.
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	add := func(id, scope, country, channel, status, key string, stamp time.Time, reason *string) {
		t.Helper()
		exec(`INSERT INTO notification.deliveries(id,tenant_id,country,subject_id,recipient_ref,channel,purpose,template_key,
            template_version,locale,rendered_subject,rendered_body,data,status,idempotency_key,created_at,updated_at,last_error_code)
            VALUES($1,$2,$3,'private-owner-fixture','private-recipient-fixture@example.invalid',$4,
            'TRANSACTIONAL','order-confirmation',1,'en','private-subject-fixture','private-body-fixture',
            '{"trace":"private-data-fixture"}',$5,$6,$7,$7,$8)`, id, scope, country, channel, status, key, stamp, reason)
	}
	digest := sha256.Sum256([]byte("order-email:" + tenant + ":" + order))
	privateReason := "private-provider-diagnostic@example.invalid"
	add(a, tenant, "IN", "EMAIL", "DELIVERED", "order-email-"+hex.EncodeToString(digest[:16]), testNow, nil)
	add(b, tenant, "IN", "EMAIL", "FAILED", "second-fixture-email", testNow.Add(-time.Minute), &privateReason)
	add(outside, foreign, "IN", "EMAIL", "FAILED", "foreign-fixture-email", testNow, nil)
	add(nonIndia, tenant, "NG", "EMAIL", "FAILED", "non-india-fixture-email", testNow, nil)
	add(push, tenant, "IN", "PUSH", "SENT", "push-fixture", testNow, nil)
	tag, provider := uuid.NewString(), uuid.NewString()
	exec(`UPDATE notification.deliveries SET resend_reference=$2,resend_sender_sha256=$3,provider_message_id=$4,
        email_dispatched_at=created_at WHERE id=$1`, a, tag, strings.Repeat("b", 64), provider)
	exec(`INSERT INTO notification.resend_receipts(event_id,delivery_id,tenant_id,provider_message_id,event_type,
        projected_status,disposition,occurred_at,message_created_at)
        VALUES ('msg_first_fixture',$1,$2,$3,'email.delivered','DELIVERED','APPLIED',$4,$4),
               ('msg_later_fixture',$1,$2,$3,'email.failed','FAILED','CONFLICT',$4,$4)`, a, tenant, provider, testNow)
	exec(`INSERT INTO configuration.admin_role_bindings(tenant_id,country,subject_id,roles,revision,updated_at)
        VALUES($1,'IN',$2,ARRAY['TENANT_ADMIN'],1,now()),
              ($3,'IN',$2,ARRAY['TENANT_ADMIN'],1,now()),
              ($1,'NG',$2,ARRAY['TENANT_ADMIN'],1,now())`, tenant, actor, foreign)

	config, sessions, _, _ := vendorBankBoundaryConfig(t, false, nil)
	config.Policy, config.EmailDeliveries = policy, review
	handler, err := NewHandler(config)
	if err != nil {
		t.Fatal(err)
	}
	token := vendorBankBoundarySessionForActor(t, sessions, tenant, "IN", actor)
	foreignToken := vendorBankBoundarySessionForActor(t, sessions, foreign, "IN", actor)
	ngToken := vendorBankBoundarySessionForActor(t, sessions, tenant, "NG", actor)
	get := func(url, session string, target any) {
		t.Helper()
		response := serve(handler, http.MethodGet, url, nil, session, "", "")
		if response.Code != 200 || response.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(response.Body.Bytes(), target) != nil {
			t.Fatalf("review HTTP status/content = %d %s", response.Code, response.Body.String())
		}
		for _, value := range []string{"private-", "email_dispatched_at", "resend_reference", "resend_sender_sha256", tag, strings.Repeat("b", 64)} {
			if strings.Contains(response.Body.String(), value) {
				t.Fatal("review exposes private delivery fields")
			}
		}
	}
	var list emailDeliveryReviewPage
	get(EmailDeliveriesPath+"?limit=1", token, &list)
	if len(list.Items) != 1 || list.Items[0].ID != a || !list.Items[0].NeedsReview || list.NextCursor != a {
		t.Fatalf("first page = %+v", list)
	}
	list = emailDeliveryReviewPage{}
	get(EmailDeliveriesPath+"?limit=1&cursor="+a, token, &list)
	if len(list.Items) != 1 || list.Items[0].ID != b || list.Items[0].Reason == nil || *list.Items[0].Reason != "OTHER" || list.NextCursor != "" {
		t.Fatalf("second page = %+v", list)
	}
	list = emailDeliveryReviewPage{}
	get(EmailDeliveriesPath+"?order_id="+order+"&status=DELIVERED", token, &list)
	if len(list.Items) != 1 || list.Items[0].ID != a {
		t.Fatal("order reference failed to resolve the exact derived key")
	}
	list = emailDeliveryReviewPage{}
	get(EmailDeliveriesPath+"?cursor="+outside, token, &list)
	if list.Items == nil || len(list.Items) != 0 {
		t.Fatal("foreign cursor changed the scoped listing")
	}
	var detail emailDeliveryReviewDetail
	get(EmailDeliveriesPath+"/"+a+"?limit=1", token, &detail)
	if len(detail.Events) != 1 || detail.Events[0].Disposition != "CONFLICT" || detail.NextCursor != "msg_later_fixture" ||
		detail.Delivery.Status != "DELIVERED" || detail.Delivery.ResendMessageID == nil || *detail.Delivery.ResendMessageID != provider {
		t.Fatalf("inconsistent delivery history: %+v", detail)
	}
	detail = emailDeliveryReviewDetail{}
	get(EmailDeliveriesPath+"/"+a+"?cursor="+"msg_later_fixture", token, &detail)
	if len(detail.Events) != 1 || detail.Events[0].Disposition != "APPLIED" || detail.NextCursor != "" {
		t.Fatal("older signed evidence did not remain reachable")
	}
	assertStatusAndCode(t, serve(handler, http.MethodGet, EmailDeliveriesPath+"/"+a, nil, foreignToken, "", ""), 404, "EMAIL_DELIVERY_NOT_FOUND")
	assertStatusAndCode(t, serve(handler, http.MethodGet, EmailDeliveriesPath, nil, ngToken, "", ""), 404, "EMAIL_DELIVERY_NOT_FOUND")
	assertStatusAndCode(t, serve(handler, http.MethodGet, EmailDeliveriesPath, nil, "", "", ""), 401, "ADMIN_AUTHENTICATION_REQUIRED")
	for _, query := range []string{"?limit=51", "?limit=1&limit=2", "?tenant_id=" + foreign, "?order_id=malformed"} {
		assertStatusAndCode(t, serve(handler, http.MethodGet, EmailDeliveriesPath+query, nil, token, "", ""), 422, "EMAIL_DELIVERY_FILTER_INVALID")
	}
	exec(`INSERT INTO configuration.admin_policy_revisions(tenant_id,country,revision) VALUES($1,'IN',1)`, tenant)
	rule := `INSERT INTO configuration.admin_permission_cells(tenant_id,country,role,section,action,allowed,revision,change_id)
        VALUES($1,'IN','TENANT_ADMIN','COMMUNICATIONS','READ',false,1,'fixture-deny')`
	exec(rule, tenant)
	assertStatusAndCode(t, serve(handler, http.MethodGet, EmailDeliveriesPath+"/"+a, nil, token, "", ""), 403, "ADMIN_PERMISSION_FORBIDDEN")
}
