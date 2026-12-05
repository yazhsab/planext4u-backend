//go:build integration

package audiences

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

func TestPostgresAudienceFailureReschedulesOnlyTheClaimedDueTime(t *testing.T) {
	ctx, owner := integrationfixture.Database(t, "AUDIENCES_DATABASE_TEST_URL")
	pool := integrationfixture.RuntimePool(t, ctx, owner, "planext4u_admin_runtime")
	now := time.Date(2026, 11, 7, 1, 0, 0, 0, time.UTC)
	service, err := NewService(pool, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	auth := Authorization{TenantID: uuid.NewString(), Country: "IN", ChangeID: uuid.NewString(),
		RequestedBy: uuid.NewString(), ApprovedBy: uuid.NewString(), Reason: "Scheduled failure authority fixture"}
	id, enabled := uuid.NewString(), true
	raw, err := json.Marshal(Input{ID: id, Name: "Active participants", Kind: Dynamic, Enabled: &enabled,
		Rule: &Rule{Statuses: []string{"ONLINE"}}, ScheduleSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Apply(ctx, auth, Create, id, raw); err != nil {
		t.Fatal(err)
	}
	read := func() Audience {
		t.Helper()
		group, err := readGroup(ctx, pool, auth.TenantID, auth.Country, id, false)
		if err != nil {
			t.Fatal(err)
		}
		return group
	}
	assertFailure := func(want int, retry time.Time) Audience {
		t.Helper()
		var count int
		err := owner.QueryRow(ctx, `SELECT count(*) FROM configuration.audience_runs
			WHERE tenant_id=$1 AND country=$2 AND audience_id=$3 AND status='FAILED'`,
			auth.TenantID, auth.Country, id).Scan(&count)
		if err != nil || count != want {
			t.Fatalf("failure audit rows = %d, want %d: %v", count, want, err)
		}
		group := read()
		if group.NextRunAt == nil || !group.NextRunAt.Equal(retry) || group.LastErrorCode != "EVALUATION_FAILED" {
			t.Fatalf("expected recorded failure and retry at %s, got %+v", retry, group)
		}
		return group
	}

	claimed := read()
	firstFailure := now.Add(time.Second)
	if err := service.recordFailure(ctx, auth.TenantID, auth.Country, claimed, firstFailure); err != nil {
		t.Fatal(err)
	}
	// These workers evaluated the same due group before the first failure
	// finished its reschedule. Even after that reschedule becomes due, their
	// old claims cannot append an event or postpone a later attempt.
	staleResults := make(chan error, 8)
	for i := range cap(staleResults) {
		go func() {
			lateFailure := firstFailure.Add(time.Minute + time.Duration(i)*time.Second)
			staleResults <- service.recordFailure(ctx, auth.TenantID, auth.Country, claimed, lateFailure)
		}()
	}
	for range cap(staleResults) {
		if err := <-staleResults; err != nil {
			t.Fatal(err)
		}
	}
	next := assertFailure(1, firstFailure.Add(time.Minute))
	if err := service.recordFailure(ctx, auth.TenantID, auth.Country, next, *next.NextRunAt); err != nil {
		t.Fatal(err)
	}
	assertFailure(2, firstFailure.Add(2*time.Minute))
}
