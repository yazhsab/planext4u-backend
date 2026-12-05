package carrier

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestCarrierDefaultsOff(t *testing.T) {
	service, err := New(Config{}, nil, nil, nil)
	if err != nil || service.Ready(context.Background()) != nil {
		t.Fatalf("disabled carrier should not require dependencies: %v", err)
	}
	if _, err := service.Bind(context.Background(), CustodyRequest{}); !errors.Is(err, ErrDisabled) {
		t.Fatal("disabled binding must fail closed")
	}
	if _, err := service.ApplyCallback(context.Background(), SignedCallback{}); !errors.Is(err, ErrDisabled) {
		t.Fatal("disabled callback must fail closed")
	}
	if _, err := service.ReadStatus(context.Background(), ShipmentScope{}); !errors.Is(err, ErrDisabled) {
		t.Fatal("disabled read must fail closed")
	}
	response := httptest.NewRecorder()
	service.CallbackHandler().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/internal/carrier/callbacks/test/generation", nil))
	if response.Code != http.StatusNotFound || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("disabled route should be unavailable")
	}
}

func TestCarrierCallbackRequiresCanonicalBoundedProof(t *testing.T) {
	at := time.Date(2026, 11, 7, 5, 0, 1, 123450000, time.UTC).Format(time.RFC3339Nano)
	event := Event{BindingID: uuid.NewString(), ConsignmentReference: "consignment-one", EventID: "event-two",
		Sequence: 2, Stage: StageDelivered, OccurredAt: at, ProofReference: "proof-one", ProofSHA256: strings.Repeat("a", 64)}
	encode := func(event Event) string {
		t.Helper()
		body, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	canonical := encode(event)
	if result, actual, valid := parseEvent([]byte(canonical)); !valid || result != event || actual.Format(time.RFC3339Nano) != at {
		t.Fatal("canonical event was rejected")
	}
	for label, body := range map[string]string{
		"duplicate":         strings.Replace(canonical, `"sequence":2`, `"sequence":1,"sequence":2`, 1),
		"unknown":           strings.Replace(canonical, `"sequence":2`, `"other":2,"sequence":2`, 1),
		"whitespace":        canonical + "\n",
		"overprecision":     strings.Replace(canonical, at, "2026-11-07T05:00:01.1234567Z", 1),
		"noncanonical zone": strings.Replace(canonical, at, "2026-11-07T05:00:01.12345+00:00", 1),
		"missing proof":     strings.Replace(canonical, event.ProofReference, "", 1),
		"unexpected proof":  strings.Replace(canonical, StageDelivered, StageCustodyAccepted, 1),
	} {
		t.Run(label, func(t *testing.T) {
			if _, _, valid := parseEvent([]byte(body)); valid {
				t.Fatal("accepted ambiguous carrier event")
			}
		})
	}
}
