//go:build integration

package adminshell

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
	"github.com/yazhsab/planext4u-backend/internal/notification"
	"github.com/yazhsab/planext4u-backend/internal/order"
)

type queueOnlyOrderEmailProvider struct{}

func (queueOnlyOrderEmailProvider) Send(context.Context, notification.ProviderMessage) (notification.ProviderReceipt, error) {
	panic("the template qualification must never dispatch email")
}

func TestPostgresOrderEmailPublicationRequiresExactApprovalAndPinsDeliveries(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "ORDER_EMAIL_TEMPLATE_DATABASE_TEST_URL")
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	notify := integrationfixture.RuntimePool(t, ctx, root, "planext4u_notification_runtime")
	policy, err := adminpolicy.NewService(admin, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	fallback, err := adminops.NewPostgresDomainExecutor(admin, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	operations, err := adminops.NewPostgresService(admin, time.Now, fallback)
	if err != nil {
		t.Fatal(err)
	}
	operations.SetAuthorizer(policy)
	if err := operations.EnableOrderEmailPublication(policy); err != nil {
		t.Fatal(err)
	}
	reader, err := NewPostgresEmailDeliveryReview(admin, policy)
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	cipher, err := notification.NewAESGCMTokenCipher(map[int][]byte{1: bytes.Repeat([]byte{7}, 32)}, 1)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := notification.NewPostgresRepository(notify, cipher)
	if err != nil {
		t.Fatal(err)
	}
	service, err := notification.NewService(repo, map[notification.Channel]notification.Provider{notification.ChannelEmail: queueOnlyOrderEmailProvider{}}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	notifier, err := notification.NewOrderNotifier(service, 1)
	if err != nil {
		t.Fatal(err)
	}
	tenant, foreign, requester, approver, customer := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	template := notification.Template{TenantID: tenant, Country: "IN", Key: notification.OrderEmailTemplateKey, Version: 1, Locale: "en",
		Channel: notification.ChannelEmail, Subject: "Original confirmation", Body: "Order {{order_id}} was placed.", Variables: []string{"order_id"}}
	if _, err := service.PublishTemplate(ctx, template); err != nil {
		t.Fatal(err)
	}
	firstOrder := order.Notification{ID: uuid.NewString(), TenantID: tenant, Country: "IN", CustomerID: customer, OrderID: uuid.NewString(), Status: order.StatusPlaced, Revision: 1, CreatedAt: time.Now()}
	if err := notifier.Send(ctx, firstOrder); err != nil {
		t.Fatal(err)
	}
	sessions, err := NewMemorySessionStore(time.Now)
	if err != nil {
		t.Fatal(err)
	}
	principal := func(scope, actor, country string) Principal {
		return Principal{SessionID: uuid.NewString(), SubjectID: actor, TenantID: scope, DisplayName: "Fixture Administrator",
			Roles: []Role{RoleSuperAdmin}, SelectedCountry: country, AllowedCountries: []string{"IN", "NG"},
			AuthMethods: []string{"webauthn"}, AuthenticatedAt: time.Now()}
	}
	a := issue(t, sessions, principal(tenant, requester, "IN"))
	b := issue(t, sessions, principal(tenant, approver, "IN"))
	other := issue(t, sessions, principal(foreign, approver, "IN"))
	ng := issue(t, sessions, principal(tenant, approver, "NG"))
	h := &Handler{sessions: sessions, clock: time.Now, policy: policy, operations: operations, emailDeliveries: reader,
		allowedOrigins: map[string]bool{"https://admin.planext4u.net": true}, requireMFA: true}
	mux := http.NewServeMux()
	const operationsPath = "/admin/api/v1/operations"
	mux.HandleFunc("POST "+operationsPath, h.submitOperation)
	mux.HandleFunc("POST "+operationsPath+"/{change_id}/approve", h.approveOperation)
	mux.HandleFunc("GET "+OrderEmailTemplatesPath, h.orderEmailTemplates)
	origin := "https://admin.planext4u.net"
	post := func(path, token string, payload any) *httptest.ResponseRecorder {
		t.Helper()
		data, e := json.Marshal(payload)
		if e != nil {
			t.Fatal(e)
		}
		return serve(mux, http.MethodPost, path, data, token, resolveCSRF(t, sessions, token), origin)
	}
	history := func(token string) orderEmailTemplateHistory {
		t.Helper()
		response := serve(mux, http.MethodGet, OrderEmailTemplatesPath, nil, token, "", "")
		var value orderEmailTemplateHistory
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &value) != nil || value.Items == nil {
			t.Fatalf("unexpected template history: %d %s", response.Code, response.Body.String())
		}
		return value
	}
	const approvedSubject = "Order placed"
	const approvedBody = "Your order {{order_id}} is confirmed."
	draft := func(subject, body string, version int64) map[string]any {
		return map[string]any{"domain": "SUPPORT", "action": adminops.ActionPublishOrderEmailTemplate, "target_id": notification.OrderEmailTemplateKey,
			"reason": "Review the order confirmation copy", "payload": map[string]any{"subject": subject, "body": body, "expected_active_version": version}}
	}
	request := func(subject, body string, version int64) adminops.Change {
		t.Helper()
		response := post(operationsPath, a, draft(subject, body, version))
		var change adminops.Change
		if response.Code != 201 || json.Unmarshal(response.Body.Bytes(), &change) != nil || change.Status != adminops.StatusPending {
			t.Fatalf("draft was not stored as pending: %d %s", response.Code, response.Body.String())
		}
		return change
	}
	approve := func(change adminops.Change, token string) *httptest.ResponseRecorder {
		return post(operationsPath+"/"+change.ID+"/approve", token, map[string]int64{"expected_revision": change.Revision})
	}
	invalid := post(operationsPath, a, draft("Verification header\r\nOther", "Order {{order_id}} {{email}}", 0))
	assertStatusAndCode(t, invalid, 422, "ADMIN_OPERATION_INVALID")
	assertStatusAndCode(t, serve(mux, http.MethodGet, OrderEmailTemplatesPath, nil, ng, "", ""), 404, "ORDER_EMAIL_TEMPLATES_NOT_FOUND")
	change := request(approvedSubject, approvedBody, 0)
	stale := request("Stale confirmation", approvedBody, 0)
	if got := history(b); got.ActiveVersion != 0 || len(got.Items) != 0 {
		t.Fatal("a draft became active before approval")
	}
	var result string
	if err := admin.QueryRow(ctx, `SELECT notification.publish_order_confirmation($1::text::uuid,'IN',$2,$3::text::uuid,$4::text::uuid)`,
		tenant, change.ID, requester, approver).Scan(&result); err != nil || result != "FORBIDDEN" {
		t.Fatal("the database accepted an unapproved publication", err)
	}
	assertStatusAndCode(t, approve(change, a), 409, "ADMIN_FOUR_EYES_REQUIRED")
	assertStatusAndCode(t, approve(change, other), 404, "ADMIN_CHANGE_NOT_FOUND")
	decision := approve(change, b)
	if decision.Code != 200 {
		t.Fatalf("independent approval failed: %d %s", decision.Code, decision.Body.String())
	}
	retry := approve(change, b)
	if retry.Code != 200 || retry.Body.String() != decision.Body.String() {
		t.Fatal("approval retry did not recover the same result")
	}
	assertStatusAndCode(t, approve(stale, b), 409, "ADMIN_CHANGE_STALE")
	got := history(b)
	if len(got.Items) != 1 || got.ActiveVersion != 2 || got.Items[0].ChangeID != change.ID ||
		got.Items[0].Subject != approvedSubject || got.Items[0].Body != approvedBody {
		t.Fatalf("unexpected published draft: %+v", got)
	}
	if got := history(other); got.ActiveVersion != 0 || len(got.Items) != 0 {
		t.Fatal("the published draft leaked into another tenant")
	}
	if err := notifier.Send(ctx, firstOrder); err != nil {
		t.Fatal("earlier order replay lost its acknowledgment", err)
	}
	next := firstOrder
	next.ID, next.OrderID = uuid.NewString(), uuid.NewString()
	if err := notifier.Send(ctx, next); err != nil {
		t.Fatal(err)
	}
	var old, current, total, published int
	if err := root.QueryRow(ctx, `SELECT
        count(*) FILTER(WHERE template_version=1 AND rendered_subject='Original confirmation'),
        count(*) FILTER(WHERE template_version=2 AND rendered_subject=$2 AND rendered_body=$3),count(*),
        (SELECT count(*) FROM notification.order_email_publications WHERE tenant_id=$1)
        FROM notification.deliveries WHERE tenant_id=$1`, tenant, approvedSubject, strings.ReplaceAll(approvedBody, "{{order_id}}", next.OrderID)).
		Scan(&old, &current, &total, &published); err != nil || old != 1 || current != 1 || total != 2 || published != 1 {
		t.Fatalf("publication changed queued copies or replay: %d %d %d %d %v", old, current, total, published, err)
	}
	blocked := request("Second template", approvedBody, 2)
	if _, err := root.Exec(ctx, `INSERT INTO configuration.admin_role_bindings(tenant_id,country,subject_id,roles,revision,updated_at)
		VALUES($1,'IN',$2,ARRAY[]::text[],1,now())`, tenant, requester); err != nil {
		t.Fatal(err)
	}
	assertStatusAndCode(t, approve(blocked, b), 403, "ADMIN_OPERATION_FORBIDDEN")
	if got := history(b); got.ActiveVersion != 2 || len(got.Items) != 1 {
		t.Fatal("revoked approval changed active template")
	}
	migrationsList, err := migrations.Discover("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	var publication []migrations.Migration
	for _, migration := range migrationsList {
		if migration.Service == "notification" && migration.Version == 11 {
			publication = append(publication, migration)
		}
	}
	connection, err := root.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Release()
	runner, err := migrations.NewRunner(connection.Conn())
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Down(ctx, publication, "notification", 1); len(publication) != 1 || err == nil || !strings.Contains(err.Error(), "downgrade would discard approved order email template authority") {
		t.Fatal("rollback did not protect active template selection", err)
	}
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM notification.templates`).Scan(new(int)); err == nil {
		t.Fatal("admin runtime gained unrestricted template access")
	}
}
