package accountexport

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Options struct {
	JobTTL, LeaseTTL, RetryDelay time.Duration
	CursorKey                    []byte
	MaxActiveJobs                int
}
type Service struct {
	pool     *pgxpool.Pool
	store    ArtifactStore
	cipher   DelegationCipher
	broker   Broker
	options  Options
	datasets []Dataset
}
type datasetState struct {
	Cursor   string         `json:"cursor"`
	Complete bool           `json:"complete"`
	Chunks   []ChunkReceipt `json:"chunks"`
}
type storedJob struct {
	Job
	Scope      Scope
	Session    string
	Revision   int64
	Cipher     []byte
	Required   []Dataset
	Progress   map[string]datasetState
	Lease      string
	LeaseUntil *time.Time
	Attempts   int
	Now        time.Time
}

const jobColumns = `id::text,tenant_id,country,identity_id,status,created_at,updated_at,cutoff_at,expires_at,required_datasets,progress,credential_cipher,credential_session_id,credential_revision,COALESCE(lease_token::text,''),lease_until,attempts,error_code,artifact,clock_timestamp()`

type query interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func NewService(pool *pgxpool.Pool, store ArtifactStore, cipher DelegationCipher, broker Broker, o Options) (*Service, error) {
	if pool == nil || store == nil || cipher == nil || broker == nil || o.JobTTL < time.Second || o.JobTTL > 30*24*time.Hour || o.LeaseTTL < time.Second || o.LeaseTTL > 5*time.Minute || o.RetryDelay < time.Second || o.RetryDelay > time.Hour || len(o.CursorKey) < 32 || o.MaxActiveJobs < 1 || o.MaxActiveJobs > 5 {
		return nil, ErrInvalid
	}
	ds := broker.Datasets()
	if len(ds) == 0 || len(ds) > 128 {
		return nil, ErrInvalid
	}
	seen := map[string]bool{}
	for _, d := range ds {
		if !validDataset(d) || seen[d.ID] {
			return nil, ErrInvalid
		}
		seen[d.ID] = true
	}
	sortDatasets(ds)
	o.CursorKey = append([]byte(nil), o.CursorKey...)
	return &Service{pool: pool, store: store, cipher: cipher, broker: broker, options: o, datasets: cloneDatasets(ds)}, nil
}
func cloneDatasets(d []Dataset) []Dataset {
	raw, _ := json.Marshal(d)
	var out []Dataset
	_ = json.Unmarshal(raw, &out)
	return out
}
func sortDatasets(d []Dataset) { sort.Slice(d, func(i, j int) bool { return d[i].ID < d[j].ID }) }
func (s *Service) Ready(ctx context.Context) error {
	if s == nil {
		return ErrUnavailable
	}
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	var batch pgx.Batch
	for _, name := range []string{"account_export_jobs", "account_export_commands", "account_export_events"} {
		batch.Queue("SELECT * FROM identity." + name + " LIMIT 0")
	}
	var ok bool
	batch.Queue(`SELECT has_function_privilege(current_user,'identity.account_export_session_current(text,text,text,text)','EXECUTE') AND has_table_privilege(current_user,'identity.account_export_jobs','INSERT') AND has_table_privilege(current_user,'identity.account_export_commands','INSERT') AND has_table_privilege(current_user,'identity.account_export_events','INSERT') AND (SELECT bool_and(has_column_privilege(current_user,'identity.account_export_jobs',column_name,'UPDATE')) FROM unnest(ARRAY['status','progress','credential_cipher','credential_session_id','credential_revision','lease_token','lease_until','attempts','next_attempt_at','error_code','artifact','artifact_cleaned_at','updated_at']::text[]) AS column_name)`).
		QueryRow(func(row pgx.Row) error { return row.Scan(&ok) })
	if err := tx.SendBatch(ctx, &batch).Close(); err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("account export database privileges: %w", ErrUnavailable)
	}
	if e = tx.Commit(ctx); e != nil {
		return e
	}
	if e = s.store.Ready(ctx); e != nil {
		return fmt.Errorf("account export artifact storage: %w", e)
	}
	return nil
}
func checkCurrent(ctx context.Context, q query, a Actor) error {
	if !validActor(a) {
		return ErrForbidden
	}
	var ok bool
	if e := q.QueryRow(ctx, `SELECT identity.account_export_session_current($1,$2,$3,$4)`, a.TenantID, a.Country, a.SubjectID, a.SessionID).Scan(&ok); e != nil {
		return e
	}
	if !ok {
		return ErrAuthRequired
	}
	return nil
}
func scanJob(row pgx.Row) (storedJob, error) {
	var j storedJob
	var ds, pr, art []byte
	e := row.Scan(&j.ID, &j.Scope.TenantID, &j.Scope.Country, &j.Scope.SubjectID, &j.Status, &j.CreatedAt, &j.UpdatedAt, &j.CutoffAt, &j.ExpiresAt, &ds, &pr, &j.Cipher, &j.Session, &j.Revision, &j.Lease, &j.LeaseUntil, &j.Attempts, &j.ErrorCode, &art, &j.Now)
	if errors.Is(e, pgx.ErrNoRows) {
		return j, ErrNotFound
	}
	if e != nil {
		return j, e
	}
	if json.Unmarshal(ds, &j.Required) != nil || json.Unmarshal(pr, &j.Progress) != nil {
		return j, ErrUnavailable
	}
	if len(art) > 0 && string(art) != "null" {
		if e = json.Unmarshal(art, &j.Artifact); e != nil {
			return j, e
		}
	}
	return j, nil
}
func publicJob(j storedJob) Job {
	out := j.Job
	out.Consistency = Consistency
	out.Datasets = make([]DatasetProgress, 0, len(j.Required))
	for _, d := range j.Required {
		st := j.Progress[d.ID]
		p := DatasetProgress{ID: d.ID, SchemaVersion: d.SchemaVersion, Status: "PENDING", PageCount: int64(len(st.Chunks))}
		if p.PageCount > 0 {
			p.Status = "COLLECTING"
		}
		if st.Complete {
			p.Status = "COMPLETE"
		}
		for _, c := range st.Chunks {
			p.RecordCount += c.RecordCount
		}
		out.Datasets = append(out.Datasets, p)
	}
	if !j.Now.Before(j.ExpiresAt) {
		out.Status = Expired
		out.ErrorCode = "EXPORT_EXPIRED"
		out.Artifact = nil
	}
	out.CanResume = out.Status == AuthRequired
	out.CanDownload = out.Status == Ready && out.Artifact != nil
	if !out.CanDownload {
		out.Artifact = nil
	}
	return out
}
func (s *Service) ownerJob(ctx context.Context, tx pgx.Tx, a Actor, id string) (storedJob, error) {
	if _, e := uuid.Parse(id); e != nil {
		return storedJob{}, ErrNotFound
	}
	return scanJob(tx.QueryRow(ctx, `SELECT `+jobColumns+` FROM identity.account_export_jobs WHERE id=$1 AND tenant_id=$2 AND country=$3 AND identity_id=$4`, id, a.TenantID, a.Country, a.SubjectID))
}
func (s *Service) Get(ctx context.Context, a Actor, id string) (Job, error) {
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return Job{}, e
	}
	defer tx.Rollback(ctx)
	if e = checkCurrent(ctx, tx, a); e != nil {
		return Job{}, e
	}
	j, e := s.ownerJob(ctx, tx, a, id)
	if e != nil {
		return Job{}, e
	}
	if e = checkCurrent(ctx, tx, a); e != nil {
		return Job{}, e
	}
	if e = tx.Commit(ctx); e != nil {
		return Job{}, e
	}
	return publicJob(j), nil
}
func commandFP(operation, id string) string {
	h := sha256.Sum256([]byte(Purpose + "\n" + operation + "\n" + id))
	return hex.EncodeToString(h[:])
}
func commandLock(ctx context.Context, tx pgx.Tx, a Actor, op, key string) error {
	_, e := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "account-export:"+a.TenantID+":"+a.Country+":"+a.SubjectID+":"+op+":"+key)
	return e
}
func validKey(k string) bool { return len(k) >= 16 && len(k) <= 128 && safeID.MatchString(k) }
func (s *Service) receipt(ctx context.Context, tx pgx.Tx, a Actor, op, key, fp string) (Job, bool, error) {
	var id, saved string
	e := tx.QueryRow(ctx, `SELECT job_id::text,request_fingerprint FROM identity.account_export_commands WHERE tenant_id=$1 AND country=$2 AND identity_id=$3 AND operation=$4 AND idempotency_key=$5`, a.TenantID, a.Country, a.SubjectID, op, key).Scan(&id, &saved)
	if errors.Is(e, pgx.ErrNoRows) {
		return Job{}, false, nil
	}
	if e != nil {
		return Job{}, false, e
	}
	if saved != fp {
		return Job{}, false, ErrConflict
	}
	j, e := s.ownerJob(ctx, tx, a, id)
	return publicJob(j), true, e
}
func (s *Service) command(ctx context.Context, a Actor, key, purpose, op, id, token string) (Job, error) {
	if !validActor(a) || !validKey(key) || purpose != Purpose {
		return Job{}, ErrInvalid
	}
	if op == "RESUME" {
		if _, e := uuid.Parse(id); e != nil {
			return Job{}, ErrNotFound
		}
	}
	fp := commandFP(op, id)
	// Receipt replay precedes remote I/O, so an acknowledged command remains
	// recoverable during a source outage or after its original credential expires.
	lookup := func() (Job, bool, error) {
		tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		if e != nil {
			return Job{}, false, e
		}
		defer tx.Rollback(ctx)
		if e = checkCurrent(ctx, tx, a); e != nil {
			return Job{}, false, e
		}
		if e = commandLock(ctx, tx, a, op, key); e != nil {
			return Job{}, false, e
		}
		j, ok, e := s.receipt(ctx, tx, a, op, key, fp)
		if e != nil {
			return Job{}, false, e
		}
		if e = tx.Commit(ctx); e != nil {
			return Job{}, false, e
		}
		return j, ok, nil
	}
	if j, ok, e := lookup(); e != nil || ok {
		return j, e
	}
	actual, e := s.broker.Authorize(ctx, token)
	if e != nil {
		return Job{}, e
	}
	if !sameActor(a, actual) {
		return Job{}, ErrForbidden
	}
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return Job{}, e
	}
	defer tx.Rollback(ctx)
	if e = checkCurrent(ctx, tx, a); e != nil {
		return Job{}, e
	}
	if e = commandLock(ctx, tx, a, op, key); e != nil {
		return Job{}, e
	}
	if j, ok, e := s.receipt(ctx, tx, a, op, key, fp); e != nil || ok {
		if e == nil {
			e = tx.Commit(ctx)
		}
		return j, e
	}
	var now time.Time
	if e = tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); e != nil {
		return Job{}, e
	}
	revision := int64(1)
	if op == "CREATE" {
		if _, e = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "account-export-owner:"+a.TenantID+":"+a.Country+":"+a.SubjectID); e != nil {
			return Job{}, e
		}
		var count int
		if e = tx.QueryRow(ctx, `SELECT count(*) FROM identity.account_export_jobs WHERE tenant_id=$1 AND country=$2 AND identity_id=$3 AND expires_at>clock_timestamp() AND(status<>'EXPIRED' OR artifact_cleaned_at IS NULL)`, a.TenantID, a.Country, a.SubjectID).Scan(&count); e != nil {
			return Job{}, e
		}
		if count >= s.options.MaxActiveJobs {
			return Job{}, ErrUnavailable
		}
		if e = tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); e != nil {
			return Job{}, e
		}
		id = uuid.NewString()
	} else {
		// Different resume keys still serialize on the same durable job. The
		// current status and database time are read after this row lock waits.
		if _, e = tx.Exec(ctx, `SELECT id FROM identity.account_export_jobs WHERE id=$1 AND tenant_id=$2 AND country=$3 AND identity_id=$4 FOR UPDATE`, id, a.TenantID, a.Country, a.SubjectID); e != nil {
			return Job{}, e
		}
		j, e := s.ownerJob(ctx, tx, a, id)
		if e != nil {
			return Job{}, e
		}
		if e = tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); e != nil {
			return Job{}, e
		}
		if !now.Before(j.ExpiresAt) || j.Status != AuthRequired {
			// A competing resume may have already moved the same owned job.
			// Acknowledge this exact command as an observation, without replacing
			// credentials, progress or original bounds. The caller can safely
			// clear only this key after a lost acknowledgement, even if the job
			// is now complete, failed or expired.
			_, e = tx.Exec(ctx, `INSERT INTO identity.account_export_commands(tenant_id,country,identity_id,operation,idempotency_key,request_fingerprint,job_id,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, a.TenantID, a.Country, a.SubjectID, op, key, fp, id, now)
			if e != nil {
				return Job{}, e
			}
			if e = event(ctx, tx, id, "RESUME_OBSERVED", ""); e != nil {
				return Job{}, e
			}
			if e = checkCurrent(ctx, tx, a); e != nil {
				return Job{}, e
			}
			j.Now = now
			if e = tx.Commit(ctx); e != nil {
				return Job{}, e
			}
			return publicJob(j), nil
		}
		revision = j.Revision + 1
	}
	cipher, e := s.cipher.SealDelegation(ctx, ArtifactScope{Scope: a.Scope, JobID: id}, a.SessionID, revision, []byte(token))
	if e != nil {
		return Job{}, e
	}
	if op == "CREATE" {
		ds, _ := json.Marshal(s.datasets)
		_, e = tx.Exec(ctx, `INSERT INTO identity.account_export_jobs(id,tenant_id,country,identity_id,create_key,request_fingerprint,status,required_datasets,credential_cipher,credential_session_id,credential_revision,next_attempt_at,created_at,updated_at,cutoff_at,expires_at) VALUES($1,$2,$3,$4,$5,$6,'QUEUED',$7,$8,$9,1,$10,$10,$10,$10,$11)`, id, a.TenantID, a.Country, a.SubjectID, key, fp, ds, cipher, a.SessionID, now, now.Add(s.options.JobTTL))
	} else {
		_, e = tx.Exec(ctx, `UPDATE identity.account_export_jobs SET status='QUEUED',credential_cipher=$2,credential_session_id=$3,credential_revision=$4,lease_token=NULL,lease_until=NULL,error_code='',next_attempt_at=$5,updated_at=$5 WHERE id=$1`, id, cipher, a.SessionID, revision, now)
	}
	if e != nil {
		return Job{}, e
	}
	_, e = tx.Exec(ctx, `INSERT INTO identity.account_export_commands(tenant_id,country,identity_id,operation,idempotency_key,request_fingerprint,job_id,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, a.TenantID, a.Country, a.SubjectID, op, key, fp, id, now)
	if e != nil {
		return Job{}, e
	}
	if e = event(ctx, tx, id, op, ""); e != nil {
		return Job{}, e
	}
	j, e := s.ownerJob(ctx, tx, a, id)
	if e != nil {
		return Job{}, e
	}
	if e = checkCurrent(ctx, tx, a); e != nil {
		return Job{}, e
	}
	if e = tx.Commit(ctx); e != nil {
		return Job{}, e
	}
	return publicJob(j), nil
}
func (s *Service) Create(ctx context.Context, a Actor, key string, r CreateRequest, token string) (Job, error) {
	return s.command(ctx, a, key, r.Purpose, "CREATE", "", token)
}
func (s *Service) Resume(ctx context.Context, a Actor, id, key string, r ResumeRequest, token string) (Job, error) {
	return s.command(ctx, a, key, r.Purpose, "RESUME", id, token)
}
func event(ctx context.Context, tx pgx.Tx, id, kind, code string) error {
	_, e := tx.Exec(ctx, `INSERT INTO identity.account_export_events(id,job_id,kind,error_code,created_at) VALUES($1,$2,$3,$4,clock_timestamp())`, uuid.NewString(), id, kind, code)
	return e
}

type listCursor struct {
	Scope Scope     `json:"scope"`
	At    time.Time `json:"at"`
	ID    string    `json:"id"`
}

func (s *Service) encodeCursor(c listCursor) string {
	b, _ := json.Marshal(c)
	mac := hmac.New(sha256.New, s.options.CursorKey)
	mac.Write(b)
	return base64.RawURLEncoding.EncodeToString(b) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
func (s *Service) decodeCursor(v string, a Actor) (listCursor, error) {
	var c listCursor
	parts := strings.Split(v, ".")
	if len(parts) != 2 || len(v) > 2048 {
		return c, ErrInvalid
	}
	b, e := base64.RawURLEncoding.DecodeString(parts[0])
	if e != nil {
		return c, ErrInvalid
	}
	sig, e := base64.RawURLEncoding.DecodeString(parts[1])
	if e != nil {
		return c, ErrInvalid
	}
	mac := hmac.New(sha256.New, s.options.CursorKey)
	mac.Write(b)
	if !hmac.Equal(sig, mac.Sum(nil)) || json.Unmarshal(b, &c) != nil || c.Scope != a.Scope {
		return c, ErrInvalid
	}
	return c, nil
}
func (s *Service) List(ctx context.Context, a Actor, after string, limit int) (JobPage, error) {
	out := JobPage{Items: []Job{}}
	if limit < 1 || limit > 50 {
		return out, ErrInvalid
	}
	var c listCursor
	var e error
	if after != "" {
		c, e = s.decodeCursor(after, a)
		if e != nil {
			return out, e
		}
	}
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return out, e
	}
	defer tx.Rollback(ctx)
	if e = checkCurrent(ctx, tx, a); e != nil {
		return out, e
	}
	sql := `SELECT ` + jobColumns + ` FROM identity.account_export_jobs WHERE tenant_id=$1 AND country=$2 AND identity_id=$3`
	args := []any{a.TenantID, a.Country, a.SubjectID}
	if after != "" {
		sql += ` AND (created_at,id)<($4,$5::uuid)`
		args = append(args, c.At, c.ID)
	}
	sql += fmt.Sprintf(` ORDER BY created_at DESC,id DESC LIMIT $%d`, len(args)+1)
	args = append(args, limit+1)
	rows, e := tx.Query(ctx, sql, args...)
	if e != nil {
		return out, e
	}
	defer rows.Close()
	for rows.Next() {
		j, e := scanJob(rows)
		if e != nil {
			return out, e
		}
		if len(out.Items) == limit {
			last := out.Items[len(out.Items)-1]
			out.NextCursor = s.encodeCursor(listCursor{a.Scope, last.CreatedAt, last.ID})
			break
		}
		out.Items = append(out.Items, publicJob(j))
	}
	rows.Close()
	if e = rows.Err(); e != nil {
		return out, e
	}
	if e = checkCurrent(ctx, tx, a); e != nil {
		return out, e
	}
	return out, tx.Commit(ctx)
}
