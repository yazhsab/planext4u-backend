package accountexport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func (s *Service) claim(ctx context.Context) (storedJob, bool, error) {
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return storedJob{}, false, e
	}
	defer tx.Rollback(ctx)
	j, e := scanJob(tx.QueryRow(ctx, `SELECT `+jobColumns+` FROM identity.account_export_jobs WHERE status IN('QUEUED','RUNNING','RETRY_WAIT') AND expires_at>clock_timestamp() AND COALESCE(next_attempt_at,created_at)<=clock_timestamp() AND (lease_until IS NULL OR lease_until<=clock_timestamp()) ORDER BY COALESCE(next_attempt_at,created_at),id FOR UPDATE SKIP LOCKED LIMIT 1`))
	if errors.Is(e, ErrNotFound) {
		return j, false, nil
	}
	if e != nil {
		return j, false, e
	}
	j.Lease = uuid.NewString()
	until := j.Now.Add(s.options.LeaseTTL)
	j.LeaseUntil = &until
	j.Attempts++
	_, e = tx.Exec(ctx, `UPDATE identity.account_export_jobs SET status='RUNNING',lease_token=$2,lease_until=$3,attempts=attempts+1,updated_at=clock_timestamp() WHERE id=$1`, j.ID, j.Lease, until)
	if e != nil {
		return j, false, e
	}
	return j, true, tx.Commit(ctx)
}

// ProcessOnce holds no owner connection during source HTTP, encryption or file
// I/O. Lease+credential revision fencing prevents a stale worker from replacing
// a resumed job's credential or publishing an expired archive.
func (s *Service) ProcessOnce(ctx context.Context) (bool, error) {
	j, ok, e := s.claim(ctx)
	if e != nil || !ok {
		return ok, e
	}
	scope := ArtifactScope{Scope: j.Scope, JobID: j.ID}
	raw, e := s.cipher.OpenDelegation(ctx, scope, j.Session, j.Revision, j.Cipher)
	if e != nil {
		return true, s.failAttempt(ctx, j, e)
	}
	token := string(raw)
	defer func() {
		for i := range raw {
			raw[i] = 0
		}
	}()
	actor, e := s.broker.Authorize(ctx, token)
	if e != nil {
		return true, s.failAttempt(ctx, j, e)
	}
	if actor.Scope != j.Scope || actor.SessionID != j.Session {
		return true, s.failAttempt(ctx, j, ErrAuthRequired)
	}
	for _, d := range j.Required {
		totalPages := 0
		var totalBytes int64
		for _, v := range j.Progress {
			totalPages += len(v.Chunks)
			for _, c := range v.Chunks {
				totalBytes += c.ByteLength
			}
		}
		if totalPages > 4096 || totalBytes > 512<<20 {
			return true, s.failAttempt(ctx, j, ErrTooLarge)
		}
		st := j.Progress[d.ID]
		if st.Complete {
			continue
		}
		if totalPages >= 4096 {
			return true, s.failAttempt(ctx, j, ErrTooLarge)
		}
		key := ChunkKey{Dataset: d.ID, Index: int64(len(st.Chunks))}
		receipt, found, e := s.store.LookupChunk(ctx, scope, key)
		if e != nil {
			return true, s.failAttempt(ctx, j, e)
		}
		if !found {
			page, e := s.broker.Page(ctx, token, SourceRequest{JobID: j.ID, Dataset: d.ID, CutoffAt: j.CutoffAt, Cursor: st.Cursor, Limit: MaxPageRecords})
			if e != nil {
				return true, s.failAttempt(ctx, j, e)
			}
			if e = validatePage(d, j.CutoffAt, st, page); e != nil {
				return true, s.failAttempt(ctx, j, e)
			}
			receipt, e = s.store.PutChunk(ctx, scope, Chunk{Key: key, Metadata: ChunkMetadata{SchemaVersion: d.SchemaVersion, RequestCursor: st.Cursor, NextCursor: page.NextCursor, CutoffAt: j.CutoffAt, ObservedAt: page.ObservedAt, Complete: page.Complete}, Records: page.Records})
			if e != nil {
				return true, s.failAttempt(ctx, j, e)
			}
		}
		if e = validateReceipt(d, j.CutoffAt, st, key, receipt); e != nil {
			return true, s.failAttempt(ctx, j, e)
		}
		st.Cursor = receipt.Metadata.NextCursor
		st.Complete = receipt.Metadata.Complete
		st.Chunks = append(st.Chunks, receipt)
		j.Progress[d.ID] = st
		return true, s.commitProgress(ctx, j, actor, nil)
	}
	// Current delegated session is checked again after all pages and immediately
	// before sealing; the final DB gate still applies after storage returns.
	actor, e = s.broker.Authorize(ctx, token)
	if e != nil || actor.Scope != j.Scope || actor.SessionID != j.Session {
		if e == nil {
			e = ErrAuthRequired
		}
		return true, s.failAttempt(ctx, j, e)
	}
	manifest := Manifest{FormatVersion: FormatVersion, Scope: scope, CreatedAt: j.CreatedAt, CutoffAt: j.CutoffAt, Consistency: Consistency, Datasets: j.Required, Chunks: []ChunkReceipt{}}
	for _, d := range j.Required {
		manifest.Chunks = append(manifest.Chunks, j.Progress[d.ID].Chunks...)
	}
	info, e := s.store.Seal(ctx, scope, manifest, j.ExpiresAt)
	if e != nil {
		return true, s.failAttempt(ctx, j, e)
	}
	if !validArtifact(info, j.ExpiresAt) {
		return true, s.failAttempt(ctx, j, ErrArtifactConflict)
	}
	actor, e = s.broker.Authorize(ctx, token)
	if e != nil || actor.Scope != j.Scope || actor.SessionID != j.Session {
		if e == nil {
			e = ErrAuthRequired
		}
		return true, s.failAttempt(ctx, j, e)
	}
	return true, s.commitProgress(ctx, j, actor, &info)
}
func validatePage(d Dataset, cutoff time.Time, st datasetState, p SourcePage) error {
	if p.Dataset != d.ID || p.SchemaVersion != d.SchemaVersion || !p.CutoffAt.Equal(cutoff) || p.ObservedAt.IsZero() || len(p.Records) > MaxPageRecords || len(p.NextCursor) > 2048 || p.Complete != (p.NextCursor == "") {
		return ErrArtifactConflict
	}
	if !p.Complete && (p.NextCursor == st.Cursor || len(p.Records) == 0) {
		return ErrArtifactConflict
	}
	for _, c := range st.Chunks {
		if p.NextCursor != "" && p.NextCursor == c.Metadata.RequestCursor {
			return ErrArtifactConflict
		}
	}
	body, e := json.Marshal(p)
	if e != nil || int64(len(body)) > MaxPageBytes {
		return ErrTooLarge
	}
	for _, r := range p.Records {
		var obj map[string]json.RawMessage
		if json.Unmarshal(r, &obj) != nil || obj == nil {
			return ErrArtifactConflict
		}
		allowed := map[string]bool{}
		for _, f := range d.Fields {
			allowed[f.Name] = true
			if !f.Optional {
				if _, ok := obj[f.Name]; !ok {
					return ErrArtifactConflict
				}
			}
		}
		for k := range obj {
			if !allowed[k] {
				return ErrArtifactConflict
			}
		}
	}
	return nil
}
func validateReceipt(d Dataset, cutoff time.Time, st datasetState, key ChunkKey, r ChunkReceipt) error {
	m := r.Metadata
	if r.Key != key || m.SchemaVersion != d.SchemaVersion || !m.CutoffAt.Equal(cutoff) || m.RequestCursor != st.Cursor || m.ObservedAt.IsZero() || m.Complete != (m.NextCursor == "") || len(m.NextCursor) > 2048 || r.RecordCount < 0 || r.RecordCount > MaxPageRecords || r.ByteLength < 0 || r.ByteLength > MaxPageBytes+8192 || len(r.SHA256) != 64 {
		return ErrArtifactConflict
	}
	if !m.Complete && (m.NextCursor == st.Cursor || r.RecordCount == 0) {
		return ErrArtifactConflict
	}
	for _, c := range st.Chunks {
		if m.NextCursor != "" && m.NextCursor == c.Metadata.RequestCursor {
			return ErrArtifactConflict
		}
	}
	return nil
}
func validArtifact(a ArtifactInfo, expires time.Time) bool {
	return len(a.SHA256) == 64 && len(a.ManifestSHA256) == 64 && a.ByteLength > 0 && a.ByteLength <= MaxArtifactBytes && a.ContentType == ArtifactContentType && a.FileName != "" && len(a.FileName) < 128 && safeID.MatchString(a.FileName) && a.ExpiresAt.Equal(expires)
}
func (s *Service) lockLease(ctx context.Context, tx pgx.Tx, j storedJob) (storedJob, error) {
	current, e := scanJob(tx.QueryRow(ctx, `SELECT `+jobColumns+` FROM identity.account_export_jobs WHERE id=$1 FOR UPDATE`, j.ID))
	if e != nil {
		return current, e
	}
	if e = tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&current.Now); e != nil {
		return current, e
	}
	if current.Lease != j.Lease || current.Revision != j.Revision || current.LeaseUntil == nil || !current.Now.Before(*current.LeaseUntil) {
		return current, ErrConflict
	}
	if !current.Now.Before(current.ExpiresAt) {
		return current, ErrExpired
	}
	return current, nil
}
func (s *Service) commitProgress(ctx context.Context, j storedJob, a Actor, info *ArtifactInfo) error {
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if e = checkCurrent(ctx, tx, a); e != nil {
		return s.releaseAfterRollback(ctx, tx, j, e)
	}
	if _, e = s.lockLease(ctx, tx, j); e != nil {
		return e
	}
	if e = checkCurrent(ctx, tx, a); e != nil {
		return s.releaseAfterRollback(ctx, tx, j, e)
	}
	progress, _ := json.Marshal(j.Progress)
	status := Queued
	var artifact any
	if info != nil {
		status = Ready
		b, _ := json.Marshal(info)
		artifact = b
	}
	_, e = tx.Exec(ctx, `UPDATE identity.account_export_jobs SET status=$2,progress=$3,artifact=COALESCE($4::jsonb,artifact),credential_cipher=CASE WHEN $2='READY' THEN NULL ELSE credential_cipher END,lease_token=NULL,lease_until=NULL,next_attempt_at=clock_timestamp(),updated_at=clock_timestamp(),error_code='' WHERE id=$1`, j.ID, status, progress, artifact)
	if e != nil {
		return e
	}
	if info != nil {
		if e = event(ctx, tx, j.ID, "READY", ""); e != nil {
			return e
		}
	}
	return tx.Commit(ctx)
}
func (s *Service) releaseAfterRollback(ctx context.Context, tx pgx.Tx, j storedJob, e error) error {
	_ = tx.Rollback(ctx)
	return s.failAttempt(ctx, j, e)
}
func (s *Service) failAttempt(ctx context.Context, j storedJob, cause error) error {
	// A cancelled request still leaves a durable leased job. Best-effort release
	// uses a bounded independent context; an outage safely falls back to expiry.
	finalCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	tx, e := s.pool.BeginTx(finalCtx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return e
	}
	defer tx.Rollback(finalCtx)
	current, e := s.lockLease(finalCtx, tx, j)
	if errors.Is(e, ErrConflict) {
		return nil
	}
	if errors.Is(e, ErrExpired) {
		return nil
	}
	if e != nil {
		return e
	}
	status := RetryWait
	code := "EXPORT_SOURCE_UNAVAILABLE"
	clear := false
	if authFailure(cause) {
		status = AuthRequired
		code = "EXPORT_AUTH_REQUIRED"
		clear = true
	} else if errors.Is(cause, ErrTooLarge) {
		status = Failed
		code = "EXPORT_TOO_LARGE"
		clear = true
	} else if errors.Is(cause, ErrArtifactConflict) || errors.Is(cause, ErrInvalid) {
		status = Failed
		code = "EXPORT_SOURCE_INVALID"
		clear = true
	}
	_, e = tx.Exec(finalCtx, `UPDATE identity.account_export_jobs SET status=$2,error_code=$3,credential_cipher=CASE WHEN $4 THEN NULL ELSE credential_cipher END,lease_token=NULL,lease_until=NULL,next_attempt_at=$5,updated_at=clock_timestamp() WHERE id=$1`, j.ID, status, code, clear, current.Now.Add(s.options.RetryDelay))
	if e != nil {
		return e
	}
	if e = event(finalCtx, tx, j.ID, string(status), code); e != nil {
		return e
	}
	return tx.Commit(finalCtx)
}

// CleanupOnce affects only encrypted export artifacts and delegated credentials;
// it never erases a source record or changes a source's retention policy.
func (s *Service) CleanupOnce(ctx context.Context) (bool, error) {
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return false, e
	}
	defer tx.Rollback(ctx)
	// Retirement must remain possible even when unrelated progress or artifact
	// metadata cannot be decoded. Only stable scalar scope and lifecycle facts
	// are needed to revoke authority and tombstone generated files.
	var j storedJob
	e = tx.QueryRow(ctx, `SELECT id::text,tenant_id,country,identity_id,status,error_code,expires_at,clock_timestamp() FROM identity.account_export_jobs j
 WHERE artifact_cleaned_at IS NULL AND (
  status='EXPIRED' OR expires_at<=clock_timestamp() OR NOT EXISTS (
   SELECT 1 FROM identity.identities i WHERE i.id=j.identity_id AND i.tenant_id=j.tenant_id AND i.disabled_at IS NULL
    AND NOT EXISTS(SELECT 1 FROM identity.account_deletion_requests d WHERE d.identity_id=i.id
     AND(d.status='COMPLETED' OR d.status='SCHEDULED' AND d.effective_at<=clock_timestamp()))))
 ORDER BY expires_at,id FOR UPDATE OF j SKIP LOCKED LIMIT 1`).Scan(&j.ID, &j.Scope.TenantID, &j.Scope.Country, &j.Scope.SubjectID, &j.Status, &j.ErrorCode, &j.ExpiresAt, &j.Now)
	if errors.Is(e, pgx.ErrNoRows) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	reason := j.ErrorCode
	if j.Status != Expired {
		reason = "EXPORT_ACCOUNT_UNAVAILABLE"
		if !j.Now.Before(j.ExpiresAt) {
			reason = "EXPORT_EXPIRED"
		}
	}
	_, e = tx.Exec(ctx, `UPDATE identity.account_export_jobs SET status='EXPIRED',credential_cipher=NULL,lease_token=NULL,lease_until=NULL,error_code=$2,updated_at=clock_timestamp() WHERE id=$1`, j.ID, reason)
	if e != nil {
		return false, e
	}
	if j.Status != Expired {
		if e = event(ctx, tx, j.ID, "EXPIRED", reason); e != nil {
			return false, e
		}
	}
	if e = tx.Commit(ctx); e != nil {
		return false, e
	}
	if e = s.store.Delete(ctx, ArtifactScope{Scope: j.Scope, JobID: j.ID}); e != nil {
		return true, e
	}
	_, e = s.pool.Exec(ctx, `UPDATE identity.account_export_jobs SET artifact_cleaned_at=clock_timestamp(),artifact=NULL WHERE id=$1 AND status='EXPIRED'`, j.ID)
	return true, e
}

type guardedReader struct {
	io.ReadCloser
	s    *Service
	a    Actor
	id   string
	ctx  context.Context
	info ArtifactInfo
}

func (r *guardedReader) Read(p []byte) (int, error) {
	ctx, cancel := context.WithTimeout(r.ctx, 3*time.Second)
	defer cancel()
	if e := r.s.checkDownload(ctx, r.a, r.id, r.info); e != nil {
		return 0, e
	}
	if len(p) > 64<<10 {
		p = p[:64<<10]
	}
	return r.ReadCloser.Read(p)
}
func (s *Service) Download(ctx context.Context, a Actor, id string) (io.ReadCloser, ArtifactInfo, error) {
	j, e := s.Get(ctx, a, id)
	if e != nil {
		return nil, ArtifactInfo{}, e
	}
	if j.Status == Expired {
		return nil, ArtifactInfo{}, ErrExpired
	}
	if !j.CanDownload || j.Artifact == nil {
		return nil, ArtifactInfo{}, ErrNotReady
	}
	reader, info, e := s.store.Open(ctx, ArtifactScope{Scope: a.Scope, JobID: id})
	if e != nil {
		return nil, ArtifactInfo{}, e
	}
	after, e := s.Get(ctx, a, id)
	if e != nil || !after.CanDownload || after.Artifact == nil || *after.Artifact != info || *j.Artifact != info {
		reader.Close()
		if e == nil {
			e = ErrExpired
		}
		return nil, ArtifactInfo{}, e
	}
	return &guardedReader{ReadCloser: reader, s: s, a: a, id: id, ctx: ctx, info: info}, info, nil
}

func (s *Service) checkDownload(ctx context.Context, a Actor, id string, info ArtifactInfo) error {
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if e = checkCurrent(ctx, tx, a); e != nil {
		return e
	}
	var allowed bool
	e = tx.QueryRow(ctx, `SELECT status='READY' AND expires_at>clock_timestamp() AND artifact->>'sha256'=$5 AND artifact->>'byte_length'=$6 FROM identity.account_export_jobs WHERE id=$1 AND tenant_id=$2 AND country=$3 AND identity_id=$4`, id, a.TenantID, a.Country, a.SubjectID, info.SHA256, fmt.Sprint(info.ByteLength)).Scan(&allowed)
	if e != nil {
		return e
	}
	if !allowed {
		return ErrExpired
	}
	return tx.Commit(ctx)
}
