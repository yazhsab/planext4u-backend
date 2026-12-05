//go:build integration

package accountexport_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	ae "github.com/yazhsab/planext4u-backend/internal/accountexport"
	"github.com/yazhsab/planext4u-backend/internal/exportartifact"
	"github.com/yazhsab/planext4u-backend/internal/gateway"
	"github.com/yazhsab/planext4u-backend/internal/identity"
	"github.com/yazhsab/planext4u-backend/internal/migrations"
)

type broker struct {
	mu               sync.Mutex
	actor            ae.Actor
	authErr, pageErr error
	calls            int
	hook             func()
	datasets         []ae.Dataset
}

func (b *broker) Datasets() []ae.Dataset { return b.datasets }
func (b *broker) Authorize(context.Context, string) (ae.Actor, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.actor, b.authErr
}
func (b *broker) Page(_ context.Context, _ string, r ae.SourceRequest) (ae.SourcePage, error) {
	b.mu.Lock()
	b.calls++
	e := b.pageErr
	hook := b.hook
	b.mu.Unlock()
	if hook != nil {
		hook()
	}
	if e != nil {
		return ae.SourcePage{}, e
	}
	return ae.SourcePage{Dataset: r.Dataset, SchemaVersion: "1", CutoffAt: r.CutoffAt, ObservedAt: time.Now().UTC(), Records: []json.RawMessage{json.RawMessage(`{"display_name":"Strictly synthetic owner"}`)}, Complete: true}, nil
}

type lostStore struct {
	ae.ArtifactStore
	mu                sync.Mutex
	losePut, loseSeal bool
}

func (s *lostStore) PutChunk(c context.Context, a ae.ArtifactScope, b ae.Chunk) (ae.ChunkReceipt, error) {
	r, e := s.ArtifactStore.PutChunk(c, a, b)
	s.mu.Lock()
	defer s.mu.Unlock()
	if e == nil && s.losePut {
		s.losePut = false
		return r, ae.ErrUnavailable
	}
	return r, e
}
func (s *lostStore) Seal(c context.Context, a ae.ArtifactScope, m ae.Manifest, t time.Time) (ae.ArtifactInfo, error) {
	r, e := s.ArtifactStore.Seal(c, a, m, t)
	s.mu.Lock()
	defer s.mu.Unlock()
	if e == nil && s.loseSeal {
		s.loseSeal = false
		return r, ae.ErrUnavailable
	}
	return r, e
}

type fixture struct {
	ctx        context.Context
	root, pool *pgxpool.Pool
	service    *ae.Service
	store      *exportartifact.Store
	loss       *lostStore
	broker     *broker
	actor      ae.Actor
	options    ae.Options
}

func newFixture(t *testing.T, ctx context.Context, root *pgxpool.Pool, raw string, ttl time.Duration) *fixture {
	t.Helper()
	f := &fixture{ctx: ctx, root: root, actor: ae.Actor{Scope: ae.Scope{TenantID: uuid.NewString(), Country: "IN", SubjectID: uuid.NewString()}, SessionID: uuid.NewString()}}
	cfg, e := pgxpool.ParseConfig(raw)
	if e != nil {
		t.Fatal(e)
	}
	cfg.MaxConns = 1
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, e := c.Exec(ctx, "SET ROLE planext4u_identity_runtime")
		return e
	}
	f.pool, e = pgxpool.NewWithConfig(ctx, cfg)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(f.pool.Close)
	_, e = root.Exec(ctx, `INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)VALUES($1,$2,'synthetic',$1,clock_timestamp())`, f.actor.SubjectID, f.actor.TenantID)
	if e != nil {
		t.Fatal(e)
	}
	_, e = root.Exec(ctx, `INSERT INTO identity.sessions(id,identity_id,tenant_id,country,device_id,device_reference,authenticated_at,last_seen_at,refresh_expires_at)VALUES($3,$1,$2,'IN','synthetic-device','synthetic-reference',clock_timestamp(),clock_timestamp(),clock_timestamp()+interval '1 hour')`, f.actor.SubjectID, f.actor.TenantID, f.actor.SessionID)
	if e != nil {
		t.Fatal(e)
	}
	key := bytes.Repeat([]byte{7}, 32)
	storeDir := t.TempDir()
	if e = os.Chmod(storeDir, 0700); e != nil {
		t.Fatal(e)
	}
	f.store, e = exportartifact.New(storeDir, map[int][]byte{1: key}, 1)
	if e != nil {
		t.Fatal("artifact constructor", e)
	}
	t.Cleanup(func() { f.store.Close() })
	cipher, e := exportartifact.NewCipher(map[int][]byte{1: key}, 1)
	if e != nil {
		t.Fatal(e)
	}
	f.loss = &lostStore{ArtifactStore: f.store}
	f.broker = &broker{actor: f.actor, datasets: []ae.Dataset{{ID: "identity.profile", SchemaVersion: "1", Scope: "tenant-account", Membership: "current-retained-state", Fields: []ae.Field{{Name: "display_name", Type: "string"}}, ExcludedFields: []ae.ExcludedField{{Name: "provider_subject", Reason: "credential identifier excluded"}}}}}
	f.options = ae.Options{JobTTL: ttl, LeaseTTL: 30 * time.Second, RetryDelay: time.Second, CursorKey: key, MaxActiveJobs: 5}
	f.service, e = ae.NewService(f.pool, f.loss, cipher, f.broker, f.options)
	if e != nil {
		t.Fatal(e)
	}
	if e = f.service.Ready(ctx); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, _ = f.pool.Exec(cleanup, `UPDATE identity.account_export_jobs SET next_attempt_at=clock_timestamp()+interval '1 day' WHERE tenant_id=$1`, f.actor.TenantID)
	})
	return f
}
func (f *fixture) create(t *testing.T) ae.Job {
	t.Helper()
	j, e := f.service.Create(f.ctx, f.actor, uuid.NewString(), ae.CreateRequest{Purpose: ae.Purpose}, "synthetic-original-bearer")
	if e != nil {
		t.Fatal(e)
	}
	return j
}
func (f *fixture) due(t *testing.T, id string) {
	t.Helper()
	if _, e := f.pool.Exec(f.ctx, `UPDATE identity.account_export_jobs SET next_attempt_at=clock_timestamp() WHERE id=$1`, id); e != nil {
		t.Fatal(e)
	}
}
func (f *fixture) step(t *testing.T) {
	t.Helper()
	ok, e := f.service.ProcessOnce(f.ctx)
	if e != nil || !ok {
		t.Fatal(ok, e)
	}
}
func exportDatabase(t *testing.T, environment string) (context.Context, *pgxpool.Pool, string) {
	t.Helper()
	raw := os.Getenv(environment)
	if raw == "" {
		t.Skip(environment + " is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	root, e := pgxpool.New(ctx, raw)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(root.Close)
	migrationRoot := os.Getenv("P4U_MIGRATIONS_TEST_ROOT")
	if migrationRoot == "" {
		migrationRoot = "../../migrations"
	}
	all, e := migrations.Discover(migrationRoot)
	if e != nil {
		t.Fatal(e)
	}
	conn, e := root.Acquire(ctx)
	if e != nil {
		t.Fatal(e)
	}
	runner, _ := migrations.NewRunner(conn.Conn())
	e = runner.Up(ctx, all, "all")
	conn.Release()
	if e != nil {
		t.Fatal(e)
	}
	return ctx, root, raw
}
func TestPostgresAccountExportJobsAreScopedCompleteEncryptedAndRestartSafe(t *testing.T) {
	ctx, root, raw := exportDatabase(t, "ACCOUNT_EXPORT_JOBS_DATABASE_TEST_URL")
	var e error
	t.Run("concurrent-command-and-put-seal-lost-ack", func(t *testing.T) {
		f := newFixture(t, ctx, root, raw, time.Hour)
		key := uuid.NewString()
		var wg sync.WaitGroup
		ids := make(chan string, 8)
		errs := make(chan error, 8)
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				j, e := f.service.Create(ctx, f.actor, key, ae.CreateRequest{Purpose: ae.Purpose}, "synthetic-original-bearer")
				ids <- j.ID
				errs <- e
			}()
		}
		wg.Wait()
		close(ids)
		close(errs)
		for e := range errs {
			if e != nil {
				t.Fatal(e)
			}
		}
		id := ""
		for v := range ids {
			if id != "" && id != v {
				t.Fatal("duplicated export", id, v)
			}
			id = v
		}
		var count int
		if e = root.QueryRow(ctx, `SELECT count(*) FROM identity.account_export_jobs WHERE tenant_id=$1`, f.actor.TenantID).Scan(&count); e != nil || count != 1 {
			t.Fatal(count, e)
		}
		var cipher []byte
		if e = root.QueryRow(ctx, `SELECT credential_cipher FROM identity.account_export_jobs WHERE id=$1`, id).Scan(&cipher); e != nil || bytes.Contains(cipher, []byte("synthetic-original-bearer")) {
			t.Fatal("plaintext delegated credential", e)
		}
		f.loss.losePut = true
		f.step(t)
		j, e := f.service.Get(ctx, f.actor, id)
		if e != nil || j.Status != ae.RetryWait {
			t.Fatal(j, e)
		}
		f.due(t, id)
		f.step(t)
		f.broker.mu.Lock()
		calls := f.broker.calls
		f.broker.mu.Unlock()
		if calls != 1 {
			t.Fatal("stored original page refetched after lost ACK", calls)
		}
		f.loss.loseSeal = true
		f.step(t)
		f.due(t, id)
		f.step(t)
		j, e = f.service.Get(ctx, f.actor, id)
		if e != nil || j.Status != ae.Ready || !j.CanDownload || j.CanResume || j.Artifact == nil {
			t.Fatal(j, e)
		}
		reader, info, e := f.service.Download(ctx, f.actor, id)
		if e != nil {
			t.Fatal(e)
		}
		body, e := io.ReadAll(reader)
		reader.Close()
		hash := sha256.Sum256(body)
		if e != nil || int64(len(body)) != info.ByteLength || hex.EncodeToString(hash[:]) != info.SHA256 {
			t.Fatal("download mismatch", e)
		}
		zipr, e := zip.NewReader(bytes.NewReader(body), int64(len(body)))
		if e != nil {
			t.Fatal(e)
		}
		for _, entry := range zipr.File {
			r, e := entry.Open()
			if e != nil {
				t.Fatal(e)
			}
			b, _ := io.ReadAll(r)
			r.Close()
			if bytes.Contains(b, []byte("synthetic-original-bearer")) || bytes.Contains(b, []byte("request_cursor")) || bytes.Contains(b, []byte("next_cursor")) {
				t.Fatal("private transport proof leaked")
			}
		}
		f.broker.mu.Lock()
		f.broker.authErr = ae.ErrUnavailable
		f.broker.mu.Unlock()
		replayed, e := f.service.Create(ctx, f.actor, key, ae.CreateRequest{Purpose: ae.Purpose}, "unavailable-new-token")
		if e != nil || replayed.ID != id {
			t.Fatal("receipt replay depended on remote source", replayed, e)
		}
		foreign := f.actor
		foreign.Country = "NG"
		if _, e = f.service.Get(ctx, foreign, id); !errors.Is(e, ae.ErrAuthRequired) {
			t.Fatal("foreign session country accepted", e)
		}
		if _, e = root.Exec(ctx, `UPDATE identity.sessions SET revoked_at=clock_timestamp() WHERE id=$1`, f.actor.SessionID); e != nil {
			t.Fatal(e)
		}
		if _, e = f.service.Get(ctx, f.actor, id); !errors.Is(e, ae.ErrAuthRequired) {
			t.Fatal("revoked session read", e)
		}
	})
	t.Run("auth-required-resume-original-bounds-and-no-partial-ready", func(t *testing.T) {
		f := newFixture(t, ctx, root, raw, time.Hour)
		j := f.create(t)
		f.broker.mu.Lock()
		f.broker.authErr = ae.ErrAuthRequired
		f.broker.mu.Unlock()
		f.step(t)
		paused, e := f.service.Get(ctx, f.actor, j.ID)
		if e != nil || paused.Status != ae.AuthRequired || !paused.CanResume || paused.CanDownload {
			t.Fatal(paused, e)
		}
		newSession := uuid.NewString()
		if _, e = root.Exec(ctx, `INSERT INTO identity.sessions(id,identity_id,tenant_id,country,device_id,device_reference,authenticated_at,last_seen_at,refresh_expires_at)VALUES($1,$2,$3,'IN','synthetic-device','synthetic-reference',clock_timestamp(),clock_timestamp(),clock_timestamp()+interval '1 hour')`, newSession, f.actor.SubjectID, f.actor.TenantID); e != nil {
			t.Fatal(e)
		}
		f.actor.SessionID = newSession
		f.broker.mu.Lock()
		f.broker.actor = f.actor
		f.broker.authErr = nil
		f.broker.pageErr = ae.ErrUnavailable
		f.broker.mu.Unlock()
		key := uuid.NewString()
		resumed, e := f.service.Resume(ctx, f.actor, j.ID, key, ae.ResumeRequest{Purpose: ae.Purpose}, "synthetic-renewed-bearer")
		if e != nil || !resumed.CutoffAt.Equal(j.CutoffAt) || !resumed.ExpiresAt.Equal(j.ExpiresAt) {
			t.Fatal(resumed, e)
		}
		f.step(t)
		pending, e := f.service.Get(ctx, f.actor, j.ID)
		if e != nil || pending.Status != ae.RetryWait || pending.CanDownload || pending.Artifact != nil {
			t.Fatal("partial archive became ready", pending, e)
		}
		if _, _, e = f.service.Download(ctx, f.actor, j.ID); !errors.Is(e, ae.ErrNotReady) {
			t.Fatal(e)
		}

		var originalCipher []byte
		var revision int64
		if e = root.QueryRow(ctx, `SELECT credential_cipher,credential_revision FROM identity.account_export_jobs WHERE id=$1`, j.ID).Scan(&originalCipher, &revision); e != nil {
			t.Fatal(e)
		}
		noOp, e := f.service.Resume(ctx, f.actor, j.ID, uuid.NewString(), ae.ResumeRequest{Purpose: ae.Purpose}, "synthetic-renewed-bearer")
		if e != nil || noOp.ID != j.ID || noOp.Status != ae.RetryWait {
			t.Fatal(noOp, e)
		}
		var sameCipher []byte
		var sameRevision int64
		if e = root.QueryRow(ctx, `SELECT credential_cipher,credential_revision FROM identity.account_export_jobs WHERE id=$1`, j.ID).Scan(&sameCipher, &sameRevision); e != nil || sameRevision != revision || !bytes.Equal(originalCipher, sameCipher) {
			t.Fatal("no-op resume replaced credentials", e)
		}
		f.broker.mu.Lock()
		f.broker.authErr = ae.ErrUnavailable
		f.broker.mu.Unlock()
		again, e := f.service.Resume(ctx, f.actor, j.ID, key, ae.ResumeRequest{Purpose: ae.Purpose}, "different-expired-token")
		if e != nil || again.ID != j.ID {
			t.Fatal("resume ACK replay failed", again, e)
		}
	})
	t.Run("lock-wait-crosses-db-expiry-and-durable-cleanup", func(t *testing.T) {
		f := newFixture(t, ctx, root, raw, 2*time.Second)
		j := f.create(t)
		entered, release := make(chan struct{}), make(chan struct{})
		f.broker.hook = func() { close(entered); <-release }
		done := make(chan error, 1)
		go func() { _, e := f.service.ProcessOnce(ctx); done <- e }()
		select {
		case <-entered:
		case err := <-done:
			t.Fatal("worker did not enter expected source", err)
		}
		lock, e := root.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer lock.Rollback(ctx)
		if _, e = lock.Exec(ctx, `SELECT id FROM identity.account_export_jobs WHERE id=$1 FOR UPDATE`, j.ID); e != nil {
			t.Fatal(e)
		}
		close(release)
		// Observe the actual row-lock waiter and the database clock, not host sleep.
		for {
			var waiting bool
			if e = root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%account_export_jobs WHERE id=%FOR UPDATE%')`).Scan(&waiting); e != nil {
				t.Fatal(e)
			}
			if waiting {
				break
			}
			select {
			case e := <-done:
				t.Fatal("worker did not wait", e)
			case <-time.After(5 * time.Millisecond):
			}
		}
		for {
			var crossed bool
			if e = root.QueryRow(ctx, `SELECT clock_timestamp()>=$1`, j.ExpiresAt).Scan(&crossed); e != nil {
				t.Fatal(e)
			}
			if crossed {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if e = lock.Commit(ctx); e != nil {
			t.Fatal(e)
		}
		if e = <-done; !errors.Is(e, ae.ErrExpired) {
			t.Fatal("expired waiter committed", e)
		}
		expired, e := f.service.Get(ctx, f.actor, j.ID)
		if e != nil || expired.Status != ae.Expired || expired.CanDownload {
			t.Fatal(expired, e)
		}
		ok, e := f.service.CleanupOnce(ctx)
		if e != nil || !ok {
			t.Fatal(ok, e)
		}
		if _, e = f.store.PutChunk(ctx, ae.ArtifactScope{Scope: f.actor.Scope, JobID: j.ID}, ae.Chunk{Key: ae.ChunkKey{Dataset: "identity.profile", Index: 99}, Metadata: ae.ChunkMetadata{SchemaVersion: "1", CutoffAt: j.CutoffAt, ObservedAt: j.CutoffAt, Complete: true}, Records: []json.RawMessage{json.RawMessage(`{"display_name":"Strictly synthetic owner"}`)}}); !errors.Is(e, ae.ErrExpired) {
			t.Fatal("late artifact recreated after deletion", e)
		}

		terminalKey := uuid.NewString()
		observed, e := f.service.Resume(ctx, f.actor, j.ID, terminalKey, ae.ResumeRequest{Purpose: ae.Purpose}, "synthetic-original-bearer")
		if e != nil || observed.Status != ae.Expired || observed.CanResume || observed.CanDownload {
			t.Fatal("expired resume was not explicitly acknowledged", observed, e)
		}
		f.broker.mu.Lock()
		f.broker.authErr = ae.ErrUnavailable
		f.broker.mu.Unlock()
		observed, e = f.service.Resume(ctx, f.actor, j.ID, terminalKey, ae.ResumeRequest{Purpose: ae.Purpose}, "new-unavailable-bearer")
		if e != nil || observed.Status != ae.Expired {
			t.Fatal("expired receipt replay failed", observed, e)
		}
		var cipher []byte
		if e = root.QueryRow(ctx, `SELECT credential_cipher FROM identity.account_export_jobs WHERE id=$1`, j.ID).Scan(&cipher); e != nil || len(cipher) != 0 {
			t.Fatal("expired credential retained", e)
		}
	})

	t.Run("http-current-jwt-download-and-foreign-owner", func(t *testing.T) {
		f := newFixture(t, ctx, root, raw, time.Hour)
		key, e := rsa.GenerateKey(rand.Reader, 2048)
		if e != nil {
			t.Fatal(e)
		}
		issuer, e := identity.NewJWTIssuer(identity.JWTIssuerConfig{Issuer: "https://export.synthetic.invalid", Audience: "export-local-test", KeyID: "synthetic", Key: key, AccessTTL: time.Minute})
		if e != nil {
			t.Fatal(e)
		}
		token, _, e := issuer.Issue(identity.Principal{Subject: f.actor.SubjectID, TenantID: f.actor.TenantID, Country: f.actor.Country, Session: f.actor.SessionID, Roles: []identity.Role{identity.RoleCustomer}, AuthTime: time.Now()})
		if e != nil {
			t.Fatal(e)
		}
		verifier, e := gateway.NewJWTVerifier(gateway.JWTVerifierConfig{Issuer: "https://export.synthetic.invalid", Audience: "export-local-test", Keys: map[string]*rsa.PublicKey{"synthetic": &key.PublicKey}})
		if e != nil {
			t.Fatal(e)
		}
		handler, e := ae.NewHandler(f.service, verifier)
		if e != nil {
			t.Fatal(e)
		}
		call := func(method, path, body string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(method, path, strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer "+token)
			r.Header.Set("Idempotency-Key", "synthetic-export-command-001")
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Planext4u-Subject", "forged-other-owner")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			return w
		}
		w := call(http.MethodPost, "/v1/me/data-export-jobs", `{"purpose":"ACCOUNT_DATA_EXPORT"}`)
		if w.Code != 202 {
			t.Fatal(w.Code, w.Body.String())
		}
		var j ae.Job
		if json.Unmarshal(w.Body.Bytes(), &j) != nil {
			t.Fatal("job response")
		}
		f.step(t)
		f.step(t)
		w = call(http.MethodGet, "/v1/me/data-export-jobs/"+j.ID+"/download", "")
		if w.Code != 200 || w.Header().Get("Content-Type") != "application/zip" || w.Header().Get("Content-Length") != strconv.Itoa(w.Body.Len()) || w.Header().Get("Content-Encoding") != "" || !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment;") {
			t.Fatal(w.Code, w.Header())
		}
		if bytes.Contains(w.Body.Bytes(), []byte(token)) {
			t.Fatal("credential in archive")
		}
		foreign := newFixture(t, ctx, root, raw, time.Hour)
		if _, e = f.service.Get(ctx, foreign.actor, j.ID); !errors.Is(e, ae.ErrNotFound) {
			t.Fatal("foreign job disclosed", e)
		}
		page, e := f.service.List(ctx, f.actor, "", 1)
		if e != nil || len(page.Items) != 1 {
			t.Fatal(page, e)
		}
		if w = call(http.MethodPost, "/v1/me/data-export-jobs", `{"purpose":"OTHER"}`); w.Code != 400 {
			t.Fatal(w.Code)
		}
		bad := httptest.NewRequest(http.MethodGet, "/v1/me/data-export-jobs/"+j.ID, nil)
		bad.Header.Set("X-Planext4u-Subject", f.actor.SubjectID)
		bad.Header.Set("X-Planext4u-Session", f.actor.SessionID)
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, bad)
		if out.Code != 401 {
			t.Fatal("forged trusted header authenticated", out.Code)
		}
	})
	t.Run("session-expiry-after-job-row-wait-never-publishes-progress", func(t *testing.T) {
		f := newFixture(t, ctx, root, raw, time.Hour)
		if _, e := root.Exec(ctx, `UPDATE identity.sessions SET refresh_expires_at=clock_timestamp()+interval '2 seconds' WHERE id=$1`, f.actor.SessionID); e != nil {
			t.Fatal(e)
		}
		j := f.create(t)
		entered, release := make(chan struct{}), make(chan struct{})
		f.broker.hook = func() { close(entered); <-release }
		done := make(chan error, 1)
		go func() { _, e := f.service.ProcessOnce(ctx); done <- e }()
		select {
		case <-entered:
		case err := <-done:
			t.Fatal("worker did not enter expected source", err)
		}
		lock, e := root.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer lock.Rollback(ctx)
		if _, e = lock.Exec(ctx, `SELECT id FROM identity.account_export_jobs WHERE id=$1 FOR UPDATE`, j.ID); e != nil {
			t.Fatal(e)
		}
		close(release)
		for {
			var waiting bool
			if e = root.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%account_export_jobs WHERE id=%FOR UPDATE%')`).Scan(&waiting); e != nil {
				t.Fatal(e)
			}
			if waiting {
				break
			}
			select {
			case e := <-done:
				t.Fatal("no row lock wait", e)
			case <-time.After(5 * time.Millisecond):
			}
		}
		for {
			var crossed bool
			if e = root.QueryRow(ctx, `SELECT clock_timestamp()>=refresh_expires_at FROM identity.sessions WHERE id=$1`, f.actor.SessionID).Scan(&crossed); e != nil {
				t.Fatal(e)
			}
			if crossed {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if e = lock.Commit(ctx); e != nil {
			t.Fatal(e)
		}
		if e = <-done; e != nil {
			t.Fatal(e)
		}
		var status string
		var credential []byte
		var progress string
		if e = root.QueryRow(ctx, `SELECT status,credential_cipher,progress::text FROM identity.account_export_jobs WHERE id=$1`, j.ID).Scan(&status, &credential, &progress); e != nil || status != "AUTH_REQUIRED" || len(credential) > 0 || progress != "{}" {
			t.Fatal("expired source authority posted progress", status, progress, e)
		}
	})

	t.Run("oversize-fails-without-ready-or-delegated-credential", func(t *testing.T) {
		f := newFixture(t, ctx, root, raw, time.Hour)
		j := f.create(t)
		f.broker.mu.Lock()
		f.broker.pageErr = ae.ErrTooLarge
		f.broker.mu.Unlock()
		f.step(t)
		failed, e := f.service.Get(ctx, f.actor, j.ID)
		if e != nil || failed.Status != ae.Failed || failed.ErrorCode != "EXPORT_TOO_LARGE" || failed.Artifact != nil || failed.CanDownload || failed.CanResume {
			t.Fatal(failed, e)
		}

		observed, e := f.service.Resume(ctx, f.actor, j.ID, uuid.NewString(), ae.ResumeRequest{Purpose: ae.Purpose}, "synthetic-original-bearer")
		if e != nil || observed.Status != ae.Failed || observed.CanResume {
			t.Fatal("failed resume was not acknowledged as no-op", observed, e)
		}
		var credential []byte
		if e = root.QueryRow(ctx, `SELECT credential_cipher FROM identity.account_export_jobs WHERE id=$1`, j.ID).Scan(&credential); e != nil || len(credential) > 0 {
			t.Fatal("terminal credential retained", e)
		}
	})
	t.Run("expired-lease-stale-worker-cannot-replace-new-progress", func(t *testing.T) {
		f := newFixture(t, ctx, root, raw, time.Hour)
		cipher, e := exportartifact.NewCipher(map[int][]byte{1: bytes.Repeat([]byte{7}, 32)}, 1)
		if e != nil {
			t.Fatal(e)
		}
		f.options.LeaseTTL = time.Second
		f.service, e = ae.NewService(f.pool, f.loss, cipher, f.broker, f.options)
		if e != nil {
			t.Fatal(e)
		}
		j := f.create(t)
		entered, release := make(chan struct{}), make(chan struct{})
		var calls atomic.Int64
		f.broker.hook = func() {
			if calls.Add(1) == 1 {
				close(entered)
				<-release
			}
		}
		done := make(chan error, 1)
		go func() { _, e := f.service.ProcessOnce(ctx); done <- e }()
		select {
		case <-entered:
		case e := <-done:
			t.Fatal("first lease did not read source", e)
		}
		for {
			var crossed bool
			if e = root.QueryRow(ctx, `SELECT clock_timestamp()>=lease_until FROM identity.account_export_jobs WHERE id=$1`, j.ID).Scan(&crossed); e != nil {
				t.Fatal(e)
			}
			if crossed {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		f.step(t)
		close(release)
		if e = <-done; e != nil {
			t.Fatal(e)
		}
		after, e := f.service.Get(ctx, f.actor, j.ID)
		if e != nil || len(after.Datasets) != 1 || after.Datasets[0].PageCount != 1 || after.Datasets[0].Status != "COMPLETE" {
			t.Fatal("stale worker replaced current progress", after, e)
		}
		f.step(t)
		after, e = f.service.Get(ctx, f.actor, j.ID)
		if e != nil || after.Status != ae.Ready {
			t.Fatal(after, e)
		}
	})
	t.Run("runtime-cannot-rebind-history-or-read-foreign-identity", func(t *testing.T) {
		f := newFixture(t, ctx, root, raw, time.Hour)
		j := f.create(t)
		if _, e = f.pool.Exec(ctx, `UPDATE identity.account_export_jobs SET expires_at=expires_at+interval '1 day' WHERE id=$1`, j.ID); e == nil {
			t.Fatal("runtime extended immutable bounds")
		}
		if _, e = f.pool.Exec(ctx, `DELETE FROM identity.account_export_commands WHERE job_id=$1`, j.ID); e == nil {
			t.Fatal("runtime erased command receipt")
		}
		if _, e = root.Exec(ctx, `REVOKE EXECUTE ON FUNCTION identity.account_export_session_current(text,text,text,text) FROM planext4u_identity_runtime`); e != nil {
			t.Fatal(e)
		}
		defer root.Exec(ctx, `GRANT EXECUTE ON FUNCTION identity.account_export_session_current(text,text,text,text) TO planext4u_identity_runtime`)
		if e = f.service.Ready(ctx); e == nil {
			t.Fatal("missing authority grant READY")
		}
	})
}
