package fulfillment

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRiderOffDutyOffersAreEmptyWithoutGrantingTaskAuthority(t *testing.T) {
	service, _ := fulfillmentFixture(t)
	rider := approvedRiderFixture(t, service, "rider-offduty-offers")
	admin := fulfillmentActor("ops-admin-001", "OPS_ADMIN", true)
	task, err := service.SeedTask(admin, fulfillmentTaskSeed("delivery-offduty-offers", "order-offduty-offers"))
	if err != nil {
		t.Fatal(err)
	}
	task, _, err = service.OfferTask(admin, "dispatch-offduty-offers", task.ID, task.Revision)
	if err != nil {
		t.Fatal(err)
	}
	handler, _ := NewHandler(service)
	assertEmpty := func() {
		t.Helper()
		values, err := service.Offers(rider)
		if err != nil || values == nil || len(values) != 0 {
			t.Fatalf("off-duty offers=%#v err=%v", values, err)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, fulfillmentRequest(http.MethodGet, "/v1/rider/offers", nil, rider.Subject, "RIDER", false))
		if response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != `{"items":[]}` {
			t.Fatalf("off-duty HTTP response: %d %s", response.Code, response.Body.String())
		}
		if _, _, err := service.AcceptOffer(rider, "cannot-accept-while-offduty", task.ID, task.Revision); !errors.Is(err, ErrForbidden) {
			t.Fatalf("off-duty acceptance=%v", err)
		}
	}
	assertEmpty()
	if _, err := service.Duty(rider); !errors.Is(err, ErrNotFound) {
		t.Fatalf("offer read created duty: %v", err)
	}
	duty, _, err := service.StartDuty(rider, "duty-start-offduty-offers", "600001")
	if err != nil {
		t.Fatal(err)
	}
	if offers, err := service.Offers(rider); err != nil || len(offers) != 1 || offers[0].ID != task.ID {
		t.Fatalf("active offers=%#v err=%v", offers, err)
	}
	if _, _, err = service.EndDuty(rider, "duty-end-offduty-offers", duty.Revision); err != nil {
		t.Fatal(err)
	}
	assertEmpty()
	for _, status := range []RiderStatus{RiderKYCReview, RiderSuspended} {
		service.riders[rider.Subject].Status = status
		if _, err := service.Offers(rider); !errors.Is(err, ErrForbidden) {
			t.Fatalf("unapproved status=%s offers error=%v", status, err)
		}
	}
	service.riders[rider.Subject].Status = RiderApproved
	for _, actor := range []Actor{
		{TenantID: "other-tenant", Country: rider.Country, Subject: rider.Subject, Roles: []string{"RIDER"}},
		{TenantID: rider.TenantID, Country: "GB", Subject: rider.Subject, Roles: []string{"RIDER"}},
		fulfillmentActor("unregistered-rider", "RIDER", false),
		fulfillmentActor(rider.Subject, "CUSTOMER", false),
	} {
		if _, err := service.Offers(actor); !errors.Is(err, ErrForbidden) {
			t.Fatalf("unauthorized actor=%#v error=%v", actor, err)
		}
	}
}
