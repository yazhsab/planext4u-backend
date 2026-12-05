package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"
)

type unavailableHomeRepository struct{ Repository }

func (unavailableHomeRepository) Categories(context.Context, string, string) ([]Category, error) {
	return nil, errors.New("projection unavailable")
}
func (unavailableHomeRepository) Items(context.Context, string, string) ([]Item, error) {
	return nil, errors.New("projection unavailable")
}

func TestDegradedHomeUsesEmptyArraysRequiredByMobileContract(t *testing.T) {
	t.Parallel()
	base, _ := NewMemoryRepository(syntheticCategories(), nil)
	service, _ := NewService(unavailableHomeRepository{base}, nil, time.Minute, time.Now)
	handler, _ := NewHandler(service)
	request := httptest.NewRequest("GET", "/v1/home", nil)
	request.Header.Set("X-Planext4u-Tenant", "tenant-synthetic")
	request.Header.Set("X-Planext4u-Country", "IN")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	var result map[string]any
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &result) != nil {
		t.Fatalf("degraded home response: %d %s", response.Code, response.Body.String())
	}
	for _, key := range []string{"categories", "featured_items", "recommendations", "leaderboard", "help_shortcuts"} {
		if _, ok := result[key].([]any); !ok {
			t.Errorf("%s must be an array even when projections are unavailable: %s", key, response.Body.String())
		}
	}
}
