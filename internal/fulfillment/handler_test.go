package fulfillment

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestRiderDutyHTTPBindsCommandsAndPreservesExactReplay(t *testing.T) {
	service, now := fulfillmentFixture(t)
	service.SetRequireExactDuty(true)
	rider := approvedRiderFixture(t, service, "rider-http-exact-duty")
	first, _, err := service.StartDuty(rider, "start-first-exact-duty", "600001")
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(service)
	if err != nil {
		t.Fatal(err)
	}
	location, err := json.Marshal(LocationUpdate{Sequence: 1, Point: Point{Latitude: 13.08, Longitude: 80.27}, AccuracyM: 12, CapturedAt: *now})
	if err != nil {
		t.Fatal(err)
	}
	post := func(path, key string, body []byte, status int, code string) *httptest.ResponseRecorder {
		t.Helper()
		request := fulfillmentRequest(http.MethodPost, path, body, rider.Subject, "RIDER", false)
		request.Header.Set("Idempotency-Key", key)
		request.Header.Set("If-Match", `"1"`)
		result := httptest.NewRecorder()
		handler.ServeHTTP(result, request)
		if result.Code != status || (code != "" && !bytes.Contains(result.Body.Bytes(), []byte(`"`+code+`"`))) {
			t.Fatalf("POST %s returned %d, want %d %s: %s", path, result.Code, status, code, result.Body.String())
		}
		return result
	}
	dutyPath := "/v1/rider/duties/" + first.ID
	post("/v1/rider/location", "unbound-rider-location", location, http.StatusUnprocessableEntity, dutyRequiredCode)
	post("/v1/rider/duty/end", "unbound-rider-end-duty", nil, http.StatusUnprocessableEntity, dutyRequiredCode)
	post(dutyPath+"/location", "first-duty-location-1", location, http.StatusOK, "")
	ended := post(dutyPath+"/end", "first-duty-end-command", nil, http.StatusOK, "")
	post(dutyPath+"/location", "ended-first-duty-location", location, http.StatusNotFound, "FULFILLMENT_NOT_FOUND")
	*now = now.Add(time.Second)
	second, _, err := service.StartDuty(rider, "start-second-exact-duty", "600001")
	if err != nil || second.ID == first.ID || second.Revision != first.Revision {
		t.Fatalf("second duty = %+v, error = %v", second, err)
	}
	post(dutyPath+"/location", "late-first-duty-location", location, http.StatusConflict, "FULFILLMENT_REVISION_CONFLICT")
	post(dutyPath+"/end", "late-first-duty-end", nil, http.StatusConflict, "FULFILLMENT_REVISION_CONFLICT")
	replay := post(dutyPath+"/end", "first-duty-end-command", nil, http.StatusOK, "")
	if replay.Header().Get("Idempotency-Replayed") != "true" || !bytes.Equal(replay.Body.Bytes(), ended.Body.Bytes()) {
		t.Fatalf("duty replay status = %d, headers = %v, body = %s", replay.Code, replay.Header(), replay.Body.String())
	}
	active, err := service.Duty(rider)
	if err != nil || active.ID != second.ID {
		t.Fatalf("active duty = %+v, error = %v", active, err)
	}
}

func TestBEP4008FulfillmentHTTPStrictPayloadRevisionAndMFA(t *testing.T) {
	service, _ := fulfillmentFixture(t)
	handler, err := NewHandler(service)
	if err != nil {
		t.Fatal(err)
	}
	request := fulfillmentRequest(http.MethodPost, "/v1/rider/applications", []byte(`{"full_name":"HTTP Rider","phone_masked":"******1234","vehicle_type":"MOTORBIKE","vehicle_number":"TN01AB1234","documents":[{"kind":"DRIVER_LICENSE","asset_id":"asset-http-license"},{"kind":"IDENTITY","asset_id":"asset-http-identity"}],"bank_reference":"bankref_http0001","zones":["600001"],"is_admin":true}`), "rider-http-001", "RIDER", false)
	request.Header.Set("Idempotency-Key", "http-rider-register-01")
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, request)
	if result.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unknown field status=%d body=%s", result.Code, result.Body.String())
	}
	request = fulfillmentRequest(http.MethodGet, "/v1/operations/regions/region-chennai/dashboard", nil, "ops-http-001", "OPS_ADMIN", false)
	result = httptest.NewRecorder()
	handler.ServeHTTP(result, request)
	if result.Code != http.StatusForbidden || !bytes.Contains(result.Body.Bytes(), []byte("FULFILLMENT_MFA_REQUIRED")) {
		t.Fatalf("MFA status=%d body=%s", result.Code, result.Body.String())
	}
}

func TestBEP4009FulfillmentHTTPChatRejectsRoleForgery(t *testing.T) {
	service, _ := fulfillmentFixture(t)
	admin := fulfillmentActor("ops-admin-001", "OPS_ADMIN", true)
	seed := fulfillmentTaskSeed("delivery-http-chat-01", "food-order-http-chat")
	if _, err := service.SeedTask(admin, seed); err != nil {
		t.Fatal(err)
	}
	handler, _ := NewHandler(service)
	request := fulfillmentRequest(http.MethodGet, "/v1/order-chats/"+seed.OrderID, nil, "attacker-http-chat", "RIDER", false)
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, request)
	if result.Code != http.StatusForbidden {
		t.Fatalf("chat actor scope status=%d body=%s", result.Code, result.Body.String())
	}
}

func TestBE005FulfillmentHTTPDeclinesOfferWithRevisionAndIdempotency(t *testing.T) {
	service, _ := fulfillmentFixture(t)
	admin := fulfillmentActor("ops-admin-001", "OPS_ADMIN", true)
	rider := approvedRiderFixture(t, service, "rider-http-decline")
	_, _, _ = service.StartDuty(rider, "duty-start-http-decline", "600001")
	task, _ := service.SeedTask(admin, fulfillmentTaskSeed("delivery-http-decline", "food-order-http-decline"))
	task, _, _ = service.OfferTask(admin, "dispatch-http-decline", task.ID, task.Revision)
	handler, _ := NewHandler(service)

	request := fulfillmentRequest(http.MethodPost, "/v1/rider/offers/"+task.ID+"/decline", []byte(`{"reason_code":"TOO_FAR"}`), rider.Subject, "RIDER", false)
	request.Header.Set("If-Match", `"2"`)
	request.Header.Set("Idempotency-Key", "rider-http-decline-command")
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, request)
	if result.Code != http.StatusCreated || !bytes.Contains(result.Body.Bytes(), []byte(`"reason_code":"TOO_FAR"`)) {
		t.Fatalf("decline status=%d body=%s", result.Code, result.Body.String())
	}

	request = fulfillmentRequest(http.MethodPost, "/v1/rider/offers/"+task.ID+"/decline", []byte(`{"reason_code":"TOO_FAR"}`), rider.Subject, "RIDER", false)
	request.Header.Set("If-Match", `"2"`)
	request.Header.Set("Idempotency-Key", "rider-http-decline-command")
	result = httptest.NewRecorder()
	handler.ServeHTTP(result, request)
	if result.Code != http.StatusCreated || result.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("decline replay status=%d headers=%v body=%s", result.Code, result.Header(), result.Body.String())
	}
}

func fulfillmentRequest(method, target string, body []byte, subject, role string, mfa bool) *http.Request {
	request := httptest.NewRequest(method, target, bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Planext4u-Tenant", "tenant-synthetic-001")
	request.Header.Set("X-Planext4u-Country", "IN")
	request.Header.Set("X-Planext4u-Subject", subject)
	request.Header.Set("X-Planext4u-Roles", role)
	request.Header.Set("X-Correlation-ID", "corr-synthetic-fulfillment")
	if mfa {
		request.Header.Set("X-Planext4u-MFA", "verified")
	}
	return request
}

func TestDeliverySourceOutageReturnsRetryableUnavailable(t *testing.T) {
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/dispatch/tasks", nil)
	(&Handler{}).problem(response, request, ErrSourceUnavailable)
	if response.Code != http.StatusServiceUnavailable || !bytes.Contains(response.Body.Bytes(), []byte(`"retryable":true`)) || !bytes.Contains(response.Body.Bytes(), []byte(`DELIVERY_SOURCE_UNAVAILABLE`)) {
		t.Fatalf("source outage response: %d %s", response.Code, response.Body.String())
	}
}

func TestPublicPayoutExecutionCannotAcceptAnOperatorSuccessBoolean(t *testing.T) {
	service, _ := fulfillmentFixture(t)
	handler, _ := NewHandler(service)
	request := fulfillmentRequest(http.MethodPost, "/v1/payouts/payout-unknown/execute", []byte(`{"provider_reference":"invented-bank-reference","success":true}`), "finance-operator", "FINANCE", true)
	request.Header.Set("If-Match", `"1"`)
	request.Header.Set("Idempotency-Key", "operator-must-not-mark-paid")
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, request)
	if result.Code != http.StatusGone || !bytes.Contains(result.Body.Bytes(), []byte("PAYOUT_PROVIDER_AUTHORITY_REQUIRED")) {
		t.Fatal(result.Code, result.Body.String())
	}
}
