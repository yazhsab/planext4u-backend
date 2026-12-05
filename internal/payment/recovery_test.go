package payment

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRecoveryDiscoveryIsScopedOpaqueReadOnlyAndRetainsOldPending(t *testing.T) {
	now := time.Date(2026, 11, 5, 10, 0, 0, 123456789, time.UTC)
	s, _ := NewService(func() time.Time { return now }, nil)
	a := Scope{TenantID: "tenant-a", Country: "IN", CustomerID: "customer-a"}
	b := Scope{TenantID: "tenant-a", Country: "IN", CustomerID: "customer-b"}
	if _, e := s.ListRecovery(context.Background(), a, RecoveryRequest{}); !errors.Is(e, ErrRecoveryUnavailable) {
		t.Fatal("unconfigured recovery enabled", e)
	}
	key := []byte(strings.Repeat("k", 32))
	if e := s.SetRecoveryCursorKey(key); e != nil {
		t.Fatal(e)
	}
	// Metadata fixtures exercise the pure read filter; no provider call occurs.
	for _, v := range []struct {
		id               string
		scope            Scope
		status           Status
		created, updated time.Time
	}{
		{"payment-pending-old", a, StatusAuthorisationPending, now.Add(-60 * 24 * time.Hour), now.Add(-60 * 24 * time.Hour)},
		{"payment-terminal-recent", a, StatusCaptured, now.Add(-2 * time.Hour), now},
		{"payment-terminal-old", a, StatusFailedFinal, now.Add(-30 * 24 * time.Hour), now.Add(-8 * 24 * time.Hour)},
		{"payment-current", a, StatusFailedRetryable, now, now},
		{"payment-foreign", b, StatusAuthorisationPending, now, now},
	} {
		s.payments[v.id] = Payment{ID: v.id, scope: v.scope, Status: v.status, CreatedAt: v.created, UpdatedAt: v.updated, payer: Payer{Email: "private@example.test"}, ClientHandoff: &ClientHandoff{AuthorizationURL: "https://private.invalid/redirect"}}
	}
	first, e := s.ListRecovery(context.Background(), a, RecoveryRequest{Limit: 1})
	if e != nil || len(first.Items) != 1 || first.Items[0].PaymentID != "payment-current" || first.NextCursor == "" {
		t.Fatal(first, e)
	}
	if first.TerminalSince != now.Add(-7*24*time.Hour) {
		t.Fatal("legacy discovery window", first.TerminalSince)
	}
	if strings.Contains(first.NextCursor, "payment") || strings.Contains(first.NextCursor, a.CustomerID) {
		t.Fatal("cursor discloses raw scope or pointer")
	}
	for _, foreign := range []Scope{b, {TenantID: "tenant-b", Country: a.Country, CustomerID: a.CustomerID}, {TenantID: a.TenantID, Country: "NG", CustomerID: a.CustomerID}} {
		if _, e = s.ListRecovery(context.Background(), foreign, RecoveryRequest{Cursor: first.NextCursor}); !errors.Is(e, ErrInvalidRequest) {
			t.Fatal("cursor crossed scope", e)
		}
	}
	other, _ := NewService(func() time.Time { return now }, nil)
	_ = other.SetRecoveryCursorKey(key)
	other.payments = s.payments
	rest, e := other.ListRecovery(context.Background(), a, RecoveryRequest{Cursor: first.NextCursor, Limit: 50})
	if e != nil || len(rest.Items) != 2 || rest.Items[1].PaymentID != "payment-pending-old" {
		t.Fatal("restart lost original position/old pending", rest, e)
	}
	raw, _ := json.Marshal(first)
	for _, secret := range []string{"email", "payer", "provider", "redirect", "private@example", "order_reference", "idempotency"} {
		if strings.Contains(string(raw), secret) {
			t.Fatal("private data escaped", secret)
		}
	}
	for _, r := range []RecoveryRequest{{Limit: -1}, {Limit: 51}, {Cursor: first.NextCursor + "x"}, {Cursor: strings.Repeat("a", 2049)}} {
		if _, e = s.ListRecovery(context.Background(), a, r); !errors.Is(e, ErrInvalidRequest) {
			t.Fatal("invalid pagination accepted", e)
		}
	}
	now = now.Add(16 * time.Minute)
	if _, e = s.ListRecovery(context.Background(), a, RecoveryRequest{Cursor: first.NextCursor}); !errors.Is(e, ErrInvalidRequest) {
		t.Fatal("expired cursor extended", e)
	}
}
func TestRecoveryCursorKeyIsExactRawProtectedAndNoSymlink(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "key")
	raw := []byte(" " + strings.Repeat("x", 30) + "\n")
	if e := os.WriteFile(path, raw, 0600); e != nil {
		t.Fatal(e)
	}
	got, e := ReadRecoveryCursorKey(path)
	if e != nil || string(got) != string(raw) {
		t.Fatal("raw key changed", e)
	}
	if e = os.Chmod(path, 0644); e != nil {
		t.Fatal(e)
	}
	if _, e = ReadRecoveryCursorKey(path); e == nil {
		t.Fatal("public key file accepted")
	}
	if e = os.Chmod(path, 0600); e != nil {
		t.Fatal(e)
	}
	link := filepath.Join(dir, "link")
	if e = os.Symlink(path, link); e != nil {
		t.Fatal(e)
	}
	if _, e = ReadRecoveryCursorKey(link); e == nil {
		t.Fatal("selected symlink accepted")
	}
	for _, size := range []int{0, 31, 33} {
		if e = os.WriteFile(path, []byte(strings.Repeat("k", size)), 0600); e != nil {
			t.Fatal(e)
		}
		if _, e = ReadRecoveryCursorKey(path); e == nil {
			t.Fatal("invalid key length", size)
		}
	}
}

func TestRecoveryStatusNeverConvertsUnknownOperationOrSignatureIntoTerminal(t *testing.T) {
	for _, v := range []struct {
		status    Status
		operation string
		want      RecoveryStatus
	}{
		{StatusCaptured, "INITIALIZING", RecoveryInitializing}, {StatusRefunded, "REFUNDING", RecoveryRefunding}, {StatusCaptured, "FUTURE_OPERATION", RecoveryUnknown}, {Status("FUTURE_STATE"), "READY", RecoveryUnknown}, {StatusSignatureInvalid, "READY", RecoveryStatus(StatusSignatureInvalid)},
	} {
		if got := recoveryStatus(v.status, v.operation); got != v.want {
			t.Fatal(v, got)
		}
	}
	if recoveryTerminal(StatusSignatureInvalid) || recoveryTerminal(StatusRefundFailed) {
		t.Fatal("unresolved state became final")
	}
}
