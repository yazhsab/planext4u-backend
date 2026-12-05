//go:build integration

package localverticals

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

type homePrivacySigner struct {
	calls        int
	beforeReturn func()
}

func (p *homePrivacySigner) ResolvePrivateRead(_ context.Context, c media.PrivateReadClaims) (media.PrivatePresentation, error) {
	p.calls++
	if p.beforeReturn != nil {
		p.beforeReturn()
	}
	return media.PrivatePresentation{URL: "https://private.invalid/owned-home-image"}, nil
}

type homePrivacyValuation struct {
	calls        int
	beforeReturn func()
}

func (p *homePrivacyValuation) Estimate(context.Context, ValuationRequest) (ValuationResult, error) {
	p.calls++
	if p.beforeReturn != nil {
		p.beforeReturn()
	}
	return ValuationResult{}, errors.New("synthetic provider outage")
}

func TestPostgresHomeOwnerPrivacyHidesDueOwnersAndRechecksMediaAndInteractionWaits(t *testing.T) {
	ctx, root := integrationfixture.Database(t, "HOME_OWNER_PRIVACY_DATABASE_TEST_URL")
	cfg := root.Config().Copy()
	cfg.MaxConns = 1
	cfg.MinConns = 0
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, `SET ROLE planext4u_local_verticals_runtime`)
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	now := time.Now().UTC()
	s, err := NewPostgresService(pool, func() time.Time { return now }, []byte("12345678901234567890123456789012"))
	if err != nil {
		t.Fatal(err)
	}
	s.SetMediaValidator(domainTestMediaAuthority{})
	if err = s.EnableHomeOwnerPrivacy(ctx); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := root.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	tenant := uuid.NewString()
	actor := func() Actor {
		t.Helper()
		id := uuid.NewString()
		exec(`INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)VALUES($1,$2,'synthetic',$1,clock_timestamp())`, id, tenant)
		exec(`INSERT INTO identity.identity_roles(identity_id,role,granted_at)VALUES($1,'CUSTOMER',clock_timestamp())`, id)
		return Actor{TenantID: tenant, Country: "IN", Subject: id, Roles: []string{"CUSTOMER"}}
	}
	buyer := actor()
	verifier := uuid.NewString()
	asset := uuid.NewString()
	exec(`INSERT INTO local_verticals.policies(tenant_id,country,version,currency,estimator_version,review_terms,classified_lifetime_seconds,feature_lifetime_seconds,report_review_threshold,updated_at)VALUES($1,'IN','synthetic-home-privacy','INR','unconfigured',ARRAY['synthetic'],2592000,604800,5,$2)`, tenant, now)
	home := func(owner Actor) HomeListing {
		t.Helper()
		exec(`INSERT INTO local_verticals.owner_verifications(tenant_id,country,owner_identity_id,status,evidence_reference,verified_by_identity_id,verified_at,valid_until)VALUES($1,'IN',$2,'VERIFIED','synthetic-owner-evidence',$3,$4,$4::timestamptz+interval '1 day')ON CONFLICT(tenant_id,country,owner_identity_id)DO NOTHING`, tenant, owner.Subject, verifier, now)
		v, _, err := s.CreateHome(owner, uuid.NewString(), HomeListingRequest{Title: "Synthetic private owner home", PropertyType: "VILLA", Purpose: "SALE", Locality: "Chennai", Latitude: 13.08, Longitude: 80.27, AreaSqFt: 1000, Bedrooms: 2, Price: Money{AmountMinor: 100000, Currency: "INR"}, MediaAssetIDs: []string{asset}})
		if err != nil {
			t.Fatal(err)
		}
		v, _, err = s.PublishHome(owner, uuid.NewString(), v.ID, v.Revision)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	deletion := func(owner Actor, state string, due time.Time) {
		t.Helper()
		exec(`INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)VALUES($1,$2,$3,$4,$5)`, uuid.NewString(), owner.Subject, state, due.Add(-time.Hour), due)
	}
	t.Run("future and cancelled remain visible due completed disabled and wrong scope deny", func(t *testing.T) {
		for _, state := range []string{"NONE", "FUTURE", "CANCELLED", "DUE", "COMPLETED", "DISABLED"} {
			owner := actor()
			h := home(owner)
			switch state {
			case "FUTURE":
				deletion(owner, "SCHEDULED", time.Now().Add(time.Hour))
			case "CANCELLED":
				deletion(owner, "CANCELLED", time.Now().Add(-time.Second))
			case "DUE":
				deletion(owner, "SCHEDULED", time.Now().Add(-time.Second))
			case "COMPLETED":
				deletion(owner, "COMPLETED", time.Now().Add(time.Hour))
			case "DISABLED":
				exec(`UPDATE identity.identities SET disabled_at=clock_timestamp()WHERE id=$1`, owner.Subject)
			}
			denied := state == "DUE" || state == "COMPLETED" || state == "DISABLED"
			_, e := s.Home(buyer, h.ID)
			if denied && !errors.Is(e, ErrNotFound) || !denied && e != nil {
				t.Fatal(state, e)
			}
			if denied {
				if _, _, e = s.Inquire(buyer, uuid.NewString(), h.ID, "Synthetic inquiry"); !errors.Is(e, ErrNotFound) {
					t.Fatal(state, e)
				}
				if _, _, e = s.ScheduleVisit(buyer, uuid.NewString(), h.ID, now.Add(2*time.Hour)); !errors.Is(e, ErrNotFound) {
					t.Fatal(state, e)
				}
			}
		}
		other := buyer
		other.TenantID = uuid.NewString()
		if _, e := s.Home(other, uuid.NewString()); !errors.Is(e, ErrNotFound) {
			t.Fatal(e)
		}
	})
	t.Run("owner filtering occurs before limit without raw identity privileges", func(t *testing.T) {
		hidden := actor()
		for range 8 {
			home(hidden)
		}
		deletion(hidden, "SCHEDULED", time.Now().Add(-time.Second))
		page, e := s.SearchHomes(buyer, HomeSearch{Limit: 1})
		if e != nil || len(page.Items) != 1 {
			t.Fatal(page, e)
		}
		for _, v := range page.Items {
			if v.OwnerID == hidden.Subject {
				t.Fatal("deleted owner leaked")
			}
		}
		var value string
		if e = pool.QueryRow(ctx, `SELECT provider_subject FROM identity.identities LIMIT 1`).Scan(&value); e == nil {
			t.Fatal("raw identity privilege widened")
		}
	})
	t.Run("known ID media refuses newly due owner before and after signer", func(t *testing.T) {
		owner := actor()
		h := home(owner)
		probe := &homePrivacySigner{}
		s.SetPrivateReadResolver(probe)
		if _, e := s.ResolveHomeMedia(buyer, h.ID, asset); e != nil || probe.calls != 1 {
			t.Fatal(e, probe.calls)
		}
		probe.beforeReturn = func() {
			exec(`UPDATE identity.identities SET disabled_at=clock_timestamp() WHERE id=$1`, owner.Subject)
		}
		v, e := s.ResolveHomeMedia(buyer, h.ID, asset)
		if !errors.Is(e, ErrNotFound) || v.URL != "" || probe.calls != 2 {
			t.Fatal("late signed URL escaped", v, e, probe.calls)
		}
		if _, e = s.ResolveHomeMedia(buyer, h.ID, asset); !errors.Is(e, ErrNotFound) || probe.calls != 2 {
			t.Fatal("signer called for denied owner", e, probe.calls)
		}
	})
	t.Run("valuation callback cannot publish a result for a newly disabled owner", func(t *testing.T) {
		owner := actor()
		h := home(owner)
		probe := &homePrivacyValuation{beforeReturn: func() {
			exec(`UPDATE identity.identities SET disabled_at=clock_timestamp() WHERE id=$1`, owner.Subject)
		}}
		s.SetValuationProvider(probe)
		if _, e := s.EstimateHome(buyer, h.ID); !errors.Is(e, ErrNotFound) || probe.calls != 1 {
			t.Fatal("late valuation escaped", e, probe.calls)
		}
		if _, e := s.EstimateHome(buyer, h.ID); !errors.Is(e, ErrNotFound) || probe.calls != 1 {
			t.Fatal("provider called for denied owner", e, probe.calls)
		}
	})
	t.Run("interaction waits recheck database deletion before creating or replaying", func(t *testing.T) {
		owner := actor()
		h := home(owner)
		key := uuid.NewString()
		first, _, e := s.Inquire(buyer, key, h.ID, "Original owned inquiry")
		if e != nil {
			t.Fatal(e)
		}
		lock, e := root.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer lock.Rollback(ctx)
		if _, e = lock.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('commercialgeo:'||$1,0))`, tenant); e != nil {
			t.Fatal(e)
		}
		var pid int32
		if e = pool.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); e != nil {
			t.Fatal(e)
		}
		done := make(chan error, 1)
		go func() { _, _, e := s.Inquire(buyer, key, h.ID, "Original owned inquiry"); done <- e }()
		blocked := false
		until := time.Now().Add(time.Second)
		for time.Now().Before(until) {
			var event *string
			root.QueryRow(ctx, `SELECT wait_event FROM pg_stat_activity WHERE pid=$1`, pid).Scan(&event)
			if event != nil && *event == "advisory" {
				blocked = true
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if !blocked {
			t.Fatal("expected held source wait")
		}
		if _, e = lock.Exec(ctx, `INSERT INTO identity.account_deletion_requests(id,identity_id,status,requested_at,effective_at)VALUES($1,$2,'COMPLETED',clock_timestamp()-interval '1 hour',clock_timestamp()+interval '1 hour')`, uuid.NewString(), owner.Subject); e != nil {
			t.Fatal(e)
		}
		if e = lock.Commit(ctx); e != nil {
			t.Fatal(e)
		}
		if e = <-done; !errors.Is(e, ErrNotFound) {
			t.Fatal("stale replay escaped current owner", e)
		}
		var n int
		root.QueryRow(ctx, `SELECT count(*)FROM local_verticals.home_inquiries WHERE id=$1`, first.ID).Scan(&n)
		if n != 1 {
			t.Fatal("historical record erased or duplicated", n)
		}
	})
	t.Run("replay command waits recheck the observed database deletion deadline", func(t *testing.T) {
		for _, kind := range []string{"inquiry", "visit"} {
			t.Run(kind, func(t *testing.T) {
				owner := actor()
				h := home(owner)
				key := uuid.NewString()
				operation, table := "home-inquiry:"+h.ID, "local_verticals.home_inquiries"
				call := func() (string, error) {
					v, _, err := s.Inquire(buyer, key, h.ID, "Original replay across deletion deadline")
					return v.ID, err
				}
				if kind == "visit" {
					operation, table = "home-visit:"+h.ID, "local_verticals.home_visits"
					scheduled := now.Add(4 * time.Hour)
					call = func() (string, error) {
						v, _, err := s.ScheduleVisit(buyer, key, h.ID, scheduled)
						return v.ID, err
					}
				}
				original, err := call()
				if err != nil {
					t.Fatal(err)
				}
				lock, err := root.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer lock.Rollback(ctx)
				if err = localCommandLock(ctx, lock, buyer, operation, key); err != nil {
					t.Fatal(err)
				}
				var blockerPID, waiterPID int32
				if err = lock.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); err != nil {
					t.Fatal(err)
				}
				if err = pool.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&waiterPID); err != nil {
					t.Fatal(err)
				}
				var deadline time.Time
				if err = root.QueryRow(ctx, `SELECT clock_timestamp()+interval '2 seconds'`).Scan(&deadline); err != nil {
					t.Fatal(err)
				}
				deletion(owner, "SCHEDULED", deadline)
				type result struct {
					id  string
					err error
				}
				done := make(chan result, 1)
				go func() { id, err := call(); done <- result{id, err} }()
				blocked := false
				until := time.Now().Add(5 * time.Second)
				for time.Now().Before(until) {
					if err = root.QueryRow(ctx, `SELECT wait_event='advisory' AND $2=ANY(pg_blocking_pids(pid)) AND query LIKE '%pg_advisory_xact_lock(hashtextextended%' FROM pg_stat_activity WHERE pid=$1`, waiterPID, blockerPID).Scan(&blocked); err != nil {
						t.Fatal(err)
					}
					if blocked {
						break
					}
					time.Sleep(5 * time.Millisecond)
				}
				if !blocked {
					t.Fatal("expected replay to wait on its exact command lock")
				}
				var databaseNow time.Time
				if err = root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&databaseNow); err != nil {
					t.Fatal(err)
				}
				if !databaseNow.Before(deadline) {
					t.Fatal("replay did not reach its command wait before deletion became effective")
				}
				// The identity writer committed before the call. Only database time
				// makes deletion effective while the command lock remains held.
				until = time.Now().Add(5 * time.Second)
				for databaseNow.Before(deadline.Add(40*time.Millisecond)) && time.Now().Before(until) {
					time.Sleep(5 * time.Millisecond)
					if err = root.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&databaseNow); err != nil {
						t.Fatal(err)
					}
				}
				if databaseNow.Before(deadline.Add(40 * time.Millisecond)) {
					t.Fatal("database did not cross the original deletion deadline")
				}
				if err = lock.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				select {
				case got := <-done:
					if !errors.Is(got.err, ErrNotFound) || got.id != "" {
						t.Fatal("replay escaped deletion after command wait", got.id, got.err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("replay did not finish after command lock release")
				}
				var total, retained int
				if err = root.QueryRow(ctx, `SELECT count(*),count(*)FILTER(WHERE id=$2) FROM `+table+` WHERE listing_id=$1`, h.ID, original).Scan(&total, &retained); err != nil {
					t.Fatal(err)
				}
				if total != 1 || retained != 1 {
					t.Fatal("historical interaction erased or duplicated", total, retained)
				}
			})
		}
	})
	t.Run("authority grant outage fails readiness and never opens legacy path", func(t *testing.T) {
		owner := actor()
		h := home(owner)
		exec(`REVOKE EXECUTE ON FUNCTION identity.classified_subject_is_active(text,text,text)FROM planext4u_local_verticals_runtime`)
		defer exec(`GRANT EXECUTE ON FUNCTION identity.classified_subject_is_active(text,text,text)TO planext4u_local_verticals_runtime`)
		if e := s.Ready(ctx); e == nil {
			t.Fatal("missing privacy source looked ready")
		}
		if _, e := s.Home(buyer, h.ID); e == nil {
			t.Fatal("detail fallback")
		}
		if _, e := s.SearchHomes(buyer, HomeSearch{Limit: 1}); e == nil {
			t.Fatal("search fallback")
		}
	})
}
