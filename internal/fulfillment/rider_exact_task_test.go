package fulfillment

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRiderTaskExactFilterPreservesScopeAndDefault(t *testing.T) {
	service, _ := fulfillmentFixture(t)
	rider := approvedRiderFixture(t, service, "rider-exact-tasks")
	if _, _, err := service.StartDuty(rider, "exact-tasks-start-duty", "600001"); err != nil {
		t.Fatal(err)
	}
	dispatch := fulfillmentActor("dispatch-exact-tasks", "DISPATCH", true)
	const first = "ac3bc150-d4af-4be5-9816-629d793520ad"
	const second = "0d2efb7a-79bb-4bdb-9dc1-f44c5621df4d"
	for i, id := range []string{first, second} {
		seed := fulfillmentTaskSeed(id, "order-exact-tasks-"+id)
		assigned, err := service.SeedTask(dispatch, seed)
		if err != nil {
			t.Fatal(err)
		}
		assigned, _, err = service.OfferTask(dispatch, "exact-tasks-offer-"+id, assigned.ID, assigned.Revision)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = service.AcceptOffer(rider, "exact-tasks-assign-"+id, assigned.ID, assigned.Revision); err != nil {
			t.Fatalf("assign fixture %d: %v", i, err)
		}
	}
	handler, err := NewHandler(service)
	if err != nil {
		t.Fatal(err)
	}
	get := func(query, tenant, country, subject, role string) *httptest.ResponseRecorder {
		t.Helper()
		request := fulfillmentRequest(http.MethodGet, "/v1/rider/tasks"+query, nil, subject, role, false)
		request.Header.Set("X-Planext4u-Tenant", tenant)
		request.Header.Set("X-Planext4u-Country", country)
		result := httptest.NewRecorder()
		handler.ServeHTTP(result, request)
		return result
	}
	items := func(result *httptest.ResponseRecorder) []DeliveryTask {
		t.Helper()
		var response struct{ Items []DeliveryTask }
		if err := json.Unmarshal(result.Body.Bytes(), &response); err != nil || result.Code != http.StatusOK || response.Items == nil {
			t.Fatalf("invalid task envelope: %d %s %v", result.Code, result.Body.String(), err)
		}
		return response.Items
	}

	if got := items(get("?task_id="+first, rider.TenantID, rider.Country, rider.Subject, "RIDER")); len(got) != 1 || got[0].ID != first || got[0].Status != "ASSIGNED" {
		t.Fatalf("exact task scope returned %+v", got)
	}
	if got := items(get("", rider.TenantID, rider.Country, rider.Subject, "RIDER")); len(got) != 2 {
		t.Fatalf("default rider list changed: %d items", len(got))
	}
	if got := items(get("", rider.TenantID, rider.Country, dispatch.Subject, "DISPATCH")); len(got) != 2 {
		t.Fatalf("default dispatch list changed: %d items", len(got))
	}
	if denied := get("?task_id="+first, rider.TenantID, rider.Country, dispatch.Subject, "DISPATCH"); denied.Code != http.StatusForbidden {
		t.Fatalf("nonrider exact filter returned %d", denied.Code)
	}
	for _, tc := range []struct{ tenant, country, rider string }{
		{rider.TenantID, rider.Country, "rider-other-exact-tasks"},
		{rider.TenantID, "NG", rider.Subject},
		{"tenant-other-exact-tasks", rider.Country, rider.Subject},
	} {
		if got := items(get("?task_id="+first, tc.tenant, tc.country, tc.rider, "RIDER")); len(got) != 0 {
			t.Fatal("exact query leaked out-of-scope task")
		}
	}
	if got := items(get("?task_id=1e24880d-37d2-488a-a987-7615ec6d37c7", rider.TenantID, rider.Country, rider.Subject, "RIDER")); len(got) != 0 {
		t.Fatal("absent task returned an item")
	}
	for _, query := range []string{"?task_id=", "?task_id=wrong", "?task_id=%ZZ", "?task_id=" + first + "&task_id=" + second, "?task_id=" + strings.ToUpper(first), "?task_id=00000000-0000-0000-0000-000000000000"} {
		if result := get(query, rider.TenantID, rider.Country, rider.Subject, "RIDER"); result.Code != http.StatusUnprocessableEntity ||
			!strings.Contains(result.Body.String(), "FULFILLMENT_REQUEST_INVALID") {
			t.Fatalf("invalid filter %q returned %d %s", query, result.Code, result.Body.String())
		}
	}
}
