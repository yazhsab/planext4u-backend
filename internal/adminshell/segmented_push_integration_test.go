//go:build integration

package adminshell

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/notification"
)

type broadcastToken struct{}

func (broadcastToken) AccessToken(context.Context, string) (string, error) {
	return "synthetic-firebase-authentication-token", nil
}

type broadcastTransport struct {
	calls int
	lost  bool
}

func (p *broadcastTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	p.calls++
	var payload struct {
		Message struct {
			Token        string
			Notification map[string]string
		}
	}
	if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
		return nil, err
	}
	if payload.Message.Token != "eligible_fixture_token_1234567" ||
		payload.Message.Notification["title"] != "Local market update" {
		return nil, errors.New("unexpected test recipient or template")
	}
	if p.lost {
		return nil, errors.New("synthetic acknowledgment lost")
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"name":"synthetic-push-accepted"}`)), Header: make(http.Header)}, nil
}

func TestPostgresSegmentedPushExactApprovalConsentRecoveryAndCancellation(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "SEGMENTED_PUSH_DATABASE_TEST_URL")
	admin := integrationfixture.RuntimePool(t, ctx, root, "planext4u_admin_runtime")
	notify := integrationfixture.RuntimePool(t, ctx, root, "planext4u_notification_runtime")
	authority := integrationfixture.RuntimePool(t, ctx, root, "planext4u_notification_runtime")
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	tenant, foreign, group := uuid.NewString(), uuid.NewString(), uuid.NewString()
	eligible, declined, excluded := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, subject := range []string{eligible, declined, excluded} {
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)
              VALUES($1,$2,'local',$1,clock_timestamp())`, subject, tenant)
	}
	exec(`INSERT INTO configuration.snapshots(tenant_id,country,revision,document,published_at)
          VALUES($1::text::uuid,'IN',1,jsonb_build_object('tenant_id',$1::text,'country','IN','consent_policies',
             jsonb_build_array(jsonb_build_object('purpose','MARKETING','policy_version','campaign-test-v1','required',false))),clock_timestamp())`, tenant)
	exec(`INSERT INTO identity.consent_evidence(evidence_id,identity_id,purpose,granted,policy_version,recorded_at,version)
          VALUES(gen_random_uuid()::text,$1,'MARKETING',true,'campaign-test-v1',clock_timestamp(),1),
                (gen_random_uuid()::text,$2,'MARKETING',false,'campaign-test-v1',clock_timestamp(),1)`, eligible, declined)
	exec(`INSERT INTO configuration.audience_groups(id,tenant_id,country,name,kind,enabled,rule,schedule_seconds,
           revision,membership_revision,computed_revision,updated_at)
          VALUES($1,$2,'IN','Verified local audience','STATIC',true,'{}',0,1,1,1,clock_timestamp())`, group, tenant)
	exec(`INSERT INTO configuration.audience_members(audience_id,tenant_id,country,identity_id,added_at)
          VALUES($1,$2,'IN',$3,clock_timestamp()),($1,$2,'IN',$4,clock_timestamp())`, group, tenant, eligible, declined)

	cipher, _ := notification.NewAESGCMTokenCipher(map[int][]byte{1: bytes.Repeat([]byte{8}, 32)}, 1)
	repo, err := notification.NewPostgresRepository(notify, cipher)
	if err != nil || repo.Ready(ctx) != nil {
		t.Fatal("notification repository unavailable", err)
	}
	transport := &broadcastTransport{}
	fcm, err := notification.NewFCMProvider("synthetic-project", repo, broadcastToken{}, &http.Client{Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	service, err := notification.NewService(repo, map[notification.Channel]notification.Provider{notification.ChannelPush: fcm}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	guard, err := notification.NewPostgresContactabilityGuard(authority)
	if err != nil || guard.Ready(ctx) != nil {
		t.Fatal("recipient authority unavailable", err)
	}
	service.SetContactabilityGuard(guard)
	devices := map[string]string{}
	for subject, token := range map[string]string{
		eligible: "eligible_fixture_token_1234567",
		declined: "declined_fixture_token_1234567",
		excluded: "excluded_fixture_token_1234567",
	} {
		device, err := service.RegisterDevice(ctx, tenant, "IN", subject, "native-device-"+subject, notification.DeviceAndroid, "en", token)
		if err != nil {
			t.Fatal(err)
		}
		devices[subject] = device.ID
		if _, err = service.UpdatePreference(ctx, tenant, subject, notification.PurposeMarketing, notification.ChannelPush, true, 0); err != nil {
			t.Fatal(err)
		}
	}

	policy, _ := adminpolicy.NewService(admin, time.Now)
	executor, _ := adminops.NewPostgresDomainExecutor(admin, time.Now)
	operations, _ := adminops.NewPostgresService(admin, time.Now, executor)
	operations.SetAuthorizer(policy)
	if err = operations.EnableSegmentedPush(policy); err != nil {
		t.Fatal(err)
	}
	reader, _ := NewPostgresEmailDeliveryReview(admin, policy)
	if err = reader.SegmentedPushReady(ctx); err != nil {
		t.Fatal(err)
	}
	sessions, _ := NewMemorySessionStore(time.Now)
	requester, approver := uuid.NewString(), uuid.NewString()
	session := func(tenant, subject, country string) string {
		return issue(t, sessions, Principal{SessionID: uuid.NewString(), SubjectID: subject, TenantID: tenant,
			DisplayName: "Fixture administrator", Roles: []Role{RoleSuperAdmin}, SelectedCountry: country, AllowedCountries: []string{"IN", "NG"},
			AuthMethods: []string{"webauthn"}, AuthenticatedAt: time.Now()})
	}
	one, two, other, ng := session(tenant, requester, "IN"), session(tenant, approver, "IN"), session(foreign, approver, "IN"), session(tenant, approver, "NG")
	const ops = "/admin/api/v1/operations"
	origin := "https://admin.planext4u.net"
	h := &Handler{sessions: sessions, clock: time.Now, policy: policy, operations: operations, emailDeliveries: reader,
		allowedOrigins: map[string]bool{origin: true}, requireMFA: true}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+ops, h.submitOperation)
	mux.HandleFunc("POST "+ops+"/{change_id}/approve", h.approveOperation)
	mux.HandleFunc("GET "+SegmentedPushPath, h.broadcastRead(false))
	mux.HandleFunc("GET "+BroadcastAudiencesPath, h.broadcastRead(true))
	post := func(path, token string, input any) *httptest.ResponseRecorder {
		t.Helper()
		data, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		return serve(mux, http.MethodPost, path, data, token, resolveCSRF(t, sessions, token), origin)
	}
	submit := func(action, target string, payload map[string]any) adminops.Change {
		t.Helper()
		r := post(ops, one, map[string]any{"domain": "SUPPORT", "action": action, "target_id": target, "reason": "Review this exact marketing push", "payload": payload})
		var c adminops.Change
		if r.Code != 201 || json.Unmarshal(r.Body.Bytes(), &c) != nil || c.Status != adminops.StatusPending {
			t.Fatalf("broadcast proposal rejected: %d %s", r.Code, r.Body.String())
		}
		return c
	}
	approve := func(change adminops.Change, token string) *httptest.ResponseRecorder {
		return post(ops+"/"+change.ID+"/approve", token, map[string]int64{"expected_revision": change.Revision})
	}
	publish := func(target string, revision int) adminops.Change {
		t.Helper()
		return submit(adminops.ActionScheduleSegmentedPush, target, map[string]any{
			"audience_id": group, "audience_revision": 1, "membership_revision": revision,
			"subject": "Local market update", "body": "New products in your neighbourhood", "scheduled_at": "",
		})
	}
	history := func(token string) []broadcastSummary {
		t.Helper()
		response := serve(mux, http.MethodGet, SegmentedPushPath, nil, token, "", "")
		var page struct {
			Items []broadcastSummary `json:"items"`
		}
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &page) != nil || page.Items == nil ||
			strings.Contains(response.Body.String(), eligible) || strings.Contains(response.Body.String(), declined) {
			t.Fatalf("invalid or unredacted broadcast history: %d %s", response.Code, response.Body.String())
		}
		return page.Items
	}
	targets := func(id string) map[string]string {
		t.Helper()
		rows, err := root.Query(ctx, `SELECT d.subject_id,t.delivery_id::text FROM notification.segmented_push_targets t
                         JOIN notification.deliveries d ON d.id=t.delivery_id AND d.tenant_id=t.tenant_id
                         WHERE t.tenant_id=$1 AND t.broadcast_id=$2`, tenant, id)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		result := map[string]string{}
		for rows.Next() {
			var subject, delivery string
			if err := rows.Scan(&subject, &delivery); err != nil {
				t.Fatal(err)
			}
			result[subject] = delivery
		}
		if rows.Err() != nil {
			t.Fatal(rows.Err())
		}
		return result
	}
	drain := func() {
		t.Helper()
		for index := 0; index < 3; index++ {
			ok, err := repo.QueueNextSegmentedPush(ctx, service)
			if err != nil || ok != (index < 2) {
				t.Fatalf("unexpected queue inventory at %d: %t %v", index, ok, err)
			}
		}
	}
	assertStatusAndCode(t, serve(mux, http.MethodGet, SegmentedPushPath, nil, ng, "", ""), 404, "BROADCASTS_NOT_FOUND")
	audienceList := serve(mux, http.MethodGet, BroadcastAudiencesPath, nil, one, "", "")
	if audienceList.Code != 200 || !strings.Contains(audienceList.Body.String(), "Verified local audience") ||
		strings.Contains(audienceList.Body.String(), eligible) {
		t.Fatalf("invalid audience projection: %d %s", audienceList.Code, audienceList.Body.String())
	}
	firstID := uuid.NewString()
	pending := publish(firstID, 1)
	if len(history(two)) != 0 {
		t.Fatal("pending approval exposed a sendable broadcast")
	}
	assertStatusAndCode(t, approve(pending, one), 409, "ADMIN_FOUR_EYES_REQUIRED")
	assertStatusAndCode(t, approve(pending, other), 404, "ADMIN_CHANGE_NOT_FOUND")
	exec(`UPDATE configuration.audience_groups SET membership_revision=2 WHERE id=$1`, group)
	assertStatusAndCode(t, approve(pending, two), 409, "ADMIN_CHANGE_STALE")
	approved := publish(firstID, 2)
	r := approve(approved, two)
	if r.Code != 200 || approve(approved, two).Body.String() != r.Body.String() {
		t.Fatalf("valid approval or replay failed: %s", r.Body.String())
	}
	summary := history(two)
	if len(summary) != 1 || summary[0].MemberCount != 2 || summary[0].Targets != 2 || len(history(other)) != 0 {
		t.Fatal("snapshot or tenant bound failed", summary)
	}
	if ok, err := repo.QueueNextSegmentedPush(ctx, service); err != nil || ok {
		t.Fatal("disabled worker queued a broadcast", err)
	}
	repo.EnableSegmentedPush()
	drain()
	deliveries := targets(firstID)
	if len(deliveries) != 2 || deliveries[excluded] != "" {
		t.Fatal("worker expanded the approved targeting snapshot")
	}
	for subject, id := range deliveries {
		if err := service.Process(ctx, tenant, id); err != nil {
			t.Fatal(err)
		}
		d, err := repo.Delivery(ctx, tenant, id)
		if err != nil || subject == eligible && d.Status != notification.DeliverySent ||
			subject == declined && d.Status != notification.DeliverySuppressed {
			t.Fatal("incorrect consent outcome", d.Status, err)
		}
	}
	if transport.calls != 1 {
		t.Fatal("ineligible push reached the fake provider")
	}
	exec(`UPDATE notification.segmented_push_targets SET delivery_id=NULL,attempt_after=clock_timestamp()
          WHERE tenant_id=$1 AND broadcast_id=$2 AND endpoint_id=$3`, tenant, firstID, devices[eligible])
	if ok, err := repo.QueueNextSegmentedPush(ctx, service); err != nil || !ok || targets(firstID)[eligible] != deliveries[eligible] {
		t.Fatal("queue acknowledgment loss expanded deliveries", err)
	}

	cancelledID := uuid.NewString()
	if r = approve(publish(cancelledID, 2), two); r.Code != 200 {
		t.Fatal(r.Body.String())
	}
	drain()
	cancel := submit(adminops.ActionCancelSegmentedPush, cancelledID, map[string]any{})
	if r = approve(cancel, two); r.Code != 200 {
		t.Fatal(r.Body.String())
	}
	cancelled := targets(cancelledID)[eligible]
	if err := service.Process(ctx, tenant, cancelled); err != nil {
		t.Fatal(err)
	}
	if d, err := repo.Delivery(ctx, tenant, cancelled); err != nil || d.Status != notification.DeliverySuppressed || transport.calls != 1 {
		t.Fatal("cancelled broadcast reached the provider", d.Status, err)
	}

	lostID := uuid.NewString()
	if r = approve(publish(lostID, 2), two); r.Code != 200 {
		t.Fatal(r.Body.String())
	}
	drain()
	lost := targets(lostID)[eligible]
	transport.lost = true
	_ = service.Process(ctx, tenant, lost)
	if d, err := repo.Delivery(ctx, tenant, lost); err != nil || d.Status != notification.DeliveryFailed || d.LastErrorCode != "PROVIDER_RESULT_UNKNOWN" {
		t.Fatal("ambiguous transport became retryable", d.Status, d.LastErrorCode, err)
	}
	_ = service.Process(ctx, tenant, lost)
	if transport.calls != 2 {
		t.Fatal("ambiguous push was sent twice")
	}
	if got := history(two); len(got) != 3 || got[0].Unknown != 1 || !got[1].Cancelled || got[2].Accepted != 1 {
		t.Fatal("history does not reflect actual scoped outcomes", got)
	}
	futureID := uuid.NewString()
	future := submit(adminops.ActionScheduleSegmentedPush, futureID, map[string]any{
		"audience_id": group, "audience_revision": 1, "membership_revision": 2,
		"subject": "Local market update", "body": "New products in your neighbourhood",
		"scheduled_at": time.Now().UTC().Add(time.Hour).Truncate(time.Second).Format(time.RFC3339),
	})
	if r := approve(future, two); r.Code != 200 {
		t.Fatal(r.Body.String())
	}
	if ok, err := repo.QueueNextSegmentedPush(ctx, service); err != nil || ok {
		t.Fatal("future broadcast was queued early", err)
	}

	detachedID := uuid.NewString()
	if r := approve(publish(detachedID, 2), two); r.Code != 200 {
		t.Fatal(r.Body.String())
	}
	if _, err := service.UnregisterDevice(ctx, tenant, eligible, "native-device-"+eligible); err != nil {
		t.Fatal(err)
	}
	drain()
	if got := history(two); got[0].ID != detachedID || got[0].Targets != 2 || got[0].Suppressed != 2 || got[0].Pending != 0 {
		t.Fatal("revoked endpoint was not accounted for without dispatch", got[0])
	}

}
