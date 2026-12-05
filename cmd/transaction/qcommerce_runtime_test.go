package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type dispatchLoopWork struct {
	ready, codes, offered, notified bool
	cancel                          context.CancelFunc
}

func (w *dispatchLoopWork) ProcessReady(context.Context, int) (int, error) {
	w.ready = true
	return 1, nil
}
func (w *dispatchLoopWork) ProcessCustomerOTPNotifications(context.Context, int) (int, error) {
	w.codes = w.ready
	return 1, nil
}
func (w *dispatchLoopWork) ProcessOffers(context.Context, int) (int, error) {
	w.offered = w.ready && w.codes
	return 1, nil
}
func (w *dispatchLoopWork) ProcessQCommerceOfferNotifications(context.Context, fulfillment.QCommerceOfferSink, int) (int, error) {
	w.notified = w.offered
	w.cancel()
	return 1, nil
}
func TestDispatchLoopPublishesRiderWorkBeforeNotifying(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	w := &dispatchLoopWork{cancel: cancel}
	qcommerceDispatchLoop(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), w, w, nil, time.Hour)
	if !w.notified {
		t.Fatal("created delivery never became an available rider offer")
	}
}

func TestQCommerceKeyRingOptionalAndRotationRequiresExactKeys(t *testing.T) {
	lookup := func(path string) func(string) (string, bool) {
		return func(key string) (string, bool) { return path, key == "QCOMMERCE_OTP_KEYRING_FILE" }
	}
	options, err := loadQCommerceOTPOptions(lookup(""), nil)
	if err != nil || len(options.Keys) != 0 || options.CustomerSink != nil {
		t.Fatal("missing key ring implied availability", err)
	}
	path := filepath.Join(t.TempDir(), "delivery.keys")
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	for _, input := range []any{
		map[string]any{"current_key_id": "key-current-001", "keys": map[string]string{"key-current-001": key, "key-previous-001": key}},
		map[string]any{"current_key_id": "key-missing-001", "keys": map[string]string{"key-current-001": key}},
		map[string]any{"current_key_id": "key-current-001", "keys": map[string]string{"key-current-001": "not-base64"}},
		map[string]any{"current_key_id": "short", "keys": map[string]string{"short": key}},
	} {
		raw, _ := json.Marshal(input)
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		value := input.(map[string]any)
		options, err = loadQCommerceOTPOptions(lookup(path), nil)
		valid := value["current_key_id"] == "key-current-001" && len(value["keys"].(map[string]string)) == 2
		if valid && (err != nil || len(options.Keys) != 2) || !valid && err == nil {
			t.Fatalf("key ring validation mismatch valid=%v err=%v", valid, err)
		}
	}
}
