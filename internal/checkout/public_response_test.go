package checkout

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/qcommerce"
)

func TestCustomerHTTPRedactsRoutingAuthorityWithoutMutatingDurableSnapshots(t *testing.T) {
	r := &qcommerce.Route{Fingerprint: "private-source-fingerprint", Facility: qcommerce.Facility{ID: "private-facility", Name: "Central market hub", RiderIDs: []string{"private-dedicated-rider"}, EvidenceReference: "private-visit-evidence", Coordinates: commercialgeo.Coordinates{Latitude: 12345678}}, CommercialDecisions: []commercialgeo.Decision{{Fingerprint: "private-geography-proof"}}, Riders: []qcommerce.RiderAuthority{{RiderID: "private-dedicated-rider", Revision: 42}}}
	q := Quote{FulfillmentMode: FulfillmentQCommerce, QCommerceRoute: r, GeographyDecisions: r.CommercialDecisions}
	o := order.Order{ID: "public-order", Snapshot: order.CheckoutSnapshot{FulfillmentMode: "Q_COMMERCE", QCommerceRoute: r}}
	for _, v := range []any{q, PlaceResult{Quote: q, Order: o}, o, []order.Order{o}, map[string]any{"items": []order.Order{o}}, CancellationResult{Order: o}, ReturnResult{Order: o}} {
		writer := httptest.NewRecorder()
		writeJSON(writer, 200, v, false)
		body := writer.Body.String()
		for _, secret := range []string{"qcommerce_route", "geography_decisions", "private-", "rider_ids", "evidence_reference", "latitude_microdegrees", "source_fingerprint"} {
			if strings.Contains(body, secret) {
				t.Fatalf("public response leaked %s: %s", secret, body)
			}
		}
		if !strings.Contains(body, "Central market hub") {
			t.Fatalf("missing user-facing fulfillment label: %s", body)
		}
	}
	raw, e := json.Marshal(PlaceResult{Quote: q, Order: o})
	if e != nil {
		t.Fatal(e)
	}
	for _, secret := range []string{"private-dedicated-rider", "private-visit-evidence", "qcommerce_route", "geography_decisions"} {
		if !strings.Contains(string(raw), secret) {
			t.Fatalf("durable authority was redacted: %s", secret)
		}
	}
	if q.QCommerceRoute != r || o.Snapshot.QCommerceRoute != r || len(r.Riders) != 1 {
		t.Fatal("public projection mutated its source")
	}
}
