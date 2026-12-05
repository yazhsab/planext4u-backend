package identity

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"
)

func TestDeletionScheduleCancellationIsOwnedStableAndAudited(t *testing.T) {
	t.Parallel()
	f := newServiceFixture(t)
	a := f.exchange(t, "deletion-owner", "device-deletion-owner")
	b := f.exchange(t, "deletion-other", "device-deletion-other")
	ctx := context.Background()
	trusted := trustedFor(a)
	empty, err := f.service.DeletionStatus(ctx, trusted)
	if err != nil || empty.Request != nil {
		t.Fatal(empty, err)
	}
	d, err := f.service.RequestDeletion(ctx, trusted, "first reason")
	if err != nil {
		t.Fatal(err)
	}
	f.clock.value = f.clock.value.Add(time.Hour)
	replay, err := f.service.RequestDeletion(ctx, trusted, "different reason")
	if err != nil || replay.ID != d.ID || replay.EffectiveAt != d.EffectiveAt || replay.Reason != "different reason" {
		t.Fatal("schedule replay changed original authority", replay, err)
	}
	d = replay
	status, err := f.service.DeletionStatus(ctx, trusted)
	if err != nil || status.Request == nil || *status.Request != d {
		t.Fatal(status, err)
	}
	if _, err = f.service.CancelDeletion(ctx, trustedFor(b), d.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("cross-account cancellation", err)
	}
	cancelled, err := f.service.CancelDeletion(ctx, trusted, d.ID)
	if err != nil || cancelled.Status != "CANCELLED" || cancelled.EffectiveAt != d.EffectiveAt {
		t.Fatal(cancelled, err)
	}
	again, err := f.service.CancelDeletion(ctx, trusted, d.ID)
	if err != nil || again != cancelled {
		t.Fatal(again, err)
	}
	events := f.repository.AuditEvents()
	requested, cancel := 0, 0
	for _, e := range events {
		if e.Type == "ACCOUNT_DELETION_REQUESTED" {
			requested++
		}
		if e.Type == "ACCOUNT_DELETION_CANCELLED" {
			cancel++
		}
	}
	if requested != 1 || cancel != 1 {
		t.Fatal("replays duplicated audit", requested, cancel)
	}
	next, err := f.service.RequestDeletion(ctx, trusted, "")
	if err != nil || next.ID == d.ID || !next.EffectiveAt.After(d.EffectiveAt) {
		t.Fatal("new explicit request", next, err)
	}
	oldReplay, err := f.service.CancelDeletion(ctx, trusted, d.ID)
	if err != nil || oldReplay != cancelled {
		t.Fatal("old cancellation changed new request", oldReplay, err)
	}
}
func TestDeletionCancellationCannotReviveDueCompletedExpiredOrRevokedSessions(t *testing.T) {
	for _, state := range []string{"due", "completed", "expired", "revoked", "wrong-country", "wrong-tenant"} {
		t.Run(state, func(t *testing.T) {
			f := newServiceFixture(t)
			a := f.exchange(t, "deletion-deny-"+state, "device-delete")
			ctx := context.Background()
			tr := trustedFor(a)
			d, err := f.service.RequestDeletion(ctx, tr, "")
			if err != nil {
				t.Fatal(err)
			}
			switch state {
			case "due":
				f.clock.value = d.EffectiveAt
			case "completed":
				f.repository.mu.Lock()
				d.Status = "COMPLETED"
				f.repository.deletions[a.IdentityID] = d
				f.repository.mu.Unlock()
			case "expired":
				f.clock.value = a.Tokens.RefreshExpiresAt
			case "revoked":
				if err = f.repository.RevokeSession(ctx, a.IdentityID, a.Session.ID, f.clock.Now()); err != nil {
					t.Fatal(err)
				}
			case "wrong-country":
				tr.Country = "NG"
			case "wrong-tenant":
				tr.TenantID = "another-tenant"
			}
			if _, err = f.service.CancelDeletion(ctx, tr, d.ID); err == nil {
				t.Fatal("invalid source revived")
			}
			f.repository.mu.RLock()
			got := f.repository.deletions[a.IdentityID]
			f.repository.mu.RUnlock()
			if got.Status == "CANCELLED" {
				t.Fatal("denial mutated schedule")
			}
		})
	}
}
func TestConcurrentDeletionCancellationHasOneReceipt(t *testing.T) {
	f := newServiceFixture(t)
	a := f.exchange(t, "deletion-concurrent", "device-delete")
	ctx := context.Background()
	tr := trustedFor(a)
	d, err := f.service.RequestDeletion(ctx, tr, "")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, e := f.service.CancelDeletion(ctx, tr, d.ID)
			if e == nil && v.Status != "CANCELLED" {
				e = errors.New("not cancelled")
			}
			errs <- e
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
	n := 0
	for _, e := range f.repository.AuditEvents() {
		if e.Type == "ACCOUNT_DELETION_CANCELLED" {
			n++
		}
	}
	if n != 1 {
		t.Fatal(n)
	}
}
func TestDeletionLifecycleHTTPRequiresExplicitCancellationAndRejectsForeignAuthority(t *testing.T) {
	f := newServiceFixture(t)
	a := f.exchange(t, "deletion-http", "device-delete")
	h, _ := NewHandler(f.service, nil)
	headers := trustedHeaders(a)
	empty := identityRequest(h, http.MethodGet, "/v1/me/deletion-requests", "", headers)
	if empty.Code != 200 || empty.Body.String() != "{\"request\":null}\n" {
		t.Fatal(empty.Code, empty.Body.String())
	}
	d, err := f.service.RequestDeletion(context.Background(), trustedFor(a), "")
	if err != nil {
		t.Fatal(err)
	}
	path := "/v1/me/deletion-requests/" + d.ID + "/cancel"
	for _, body := range []string{`{}`, `{"confirmation":"DELETE MY ACCOUNT"}`, `{"confirmation":"CANCEL ACCOUNT DELETION","identity_id":"other"}`} {
		v := identityRequest(h, http.MethodPost, path, body, headers)
		if v.Code != 422 {
			t.Fatal(v.Code, v.Body.String())
		}
	}
	v := identityRequest(h, http.MethodPost, path, `{"confirmation":"CANCEL ACCOUNT DELETION"}`, headers)
	var cancelled DeletionRequest
	if err = json.Unmarshal(v.Body.Bytes(), &cancelled); v.Code != 200 || err != nil || cancelled.Status != "CANCELLED" {
		t.Fatal(v.Code, v.Body.String(), err)
	}
	q := identityRequest(h, http.MethodGet, "/v1/me/deletion-requests?identity_id=other", "", headers)
	if q.Code != 422 {
		t.Fatal(q.Code)
	}
}
