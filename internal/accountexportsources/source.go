// Package accountexportsources implements read-only, explicit owner projections.
// It never serializes database rows or private service snapshots wholesale.
package accountexportsources

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	ae "github.com/yazhsab/planext4u-backend/internal/accountexport"
)

// Transform runs inside the source owner's read-only transaction. Decryption
// stays in the owner service; no key, ciphertext, or signed URL crosses here.
type Transform func(context.Context, pgx.Tx, ae.Actor, []json.RawMessage) ([]json.RawMessage, error)
type Options struct {
	Group          string
	CursorKey      []byte
	Transforms     map[string]Transform
	TransformReady map[string]func(context.Context) error
}
type Source struct {
	pool           *pgxpool.Pool
	group          string
	aead           cipher.AEAD
	definitions    map[string]definition
	transforms     map[string]Transform
	transformReady map[string]func(context.Context) error
}
type column struct {
	name, typ, expr string
	optional        bool
}
type definition struct {
	dataset                    ae.Dataset
	role, from, where, at, key string
	columns                    []column
	transform                  bool
}
type cursor struct {
	Version                int      `json:"v"`
	Scope                  ae.Scope `json:"scope"`
	JobID, Dataset, Cutoff string
	At                     time.Time
	Key                    string
}

func NewSource(pool *pgxpool.Pool, options Options) (*Source, error) {
	if pool == nil || len(options.CursorKey) != 32 {
		return nil, ae.ErrInvalid
	}
	defs := definitions(options.Group)
	if len(defs) == 0 {
		return nil, ae.ErrInvalid
	}
	block, err := aes.NewCipher(append([]byte(nil), options.CursorKey...))
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	s := &Source{pool: pool, group: options.Group, aead: aead, definitions: map[string]definition{}, transforms: map[string]Transform{}, transformReady: map[string]func(context.Context) error{}}
	for _, d := range defs {
		s.definitions[d.dataset.ID] = d
	}
	for k, v := range options.Transforms {
		s.transforms[k] = v
	}
	for k, v := range options.TransformReady {
		s.transformReady[k] = v
	}
	return s, nil
}
func (s *Source) Group() string          { return s.group }
func (s *Source) Datasets() []ae.Dataset { return Registry(s.group) }
func (s *Source) Ready(ctx context.Context) error {
	if ctx == nil {
		return ae.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for _, check := range s.readinessChecks() {
		if err := check(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (s *Source) readinessChecks() []func(context.Context) error {
	var checks []func(context.Context) error
	var roles []string
	byRole := map[string][]definition{}
	for _, d := range definitions(s.group) {
		if d.transform {
			checks = append(checks, func(ctx context.Context) error {
				if s.transforms[d.dataset.ID] == nil || s.transformReady[d.dataset.ID] == nil {
					return fmt.Errorf("%w: owner decryption for %s", ae.ErrUnavailable, d.dataset.ID)
				}
				return s.transformReady[d.dataset.ID](ctx)
			})
		}
		if _, seen := byRole[d.role]; !seen {
			roles = append(roles, d.role)
		}
		byRole[d.role] = append(byRole[d.role], d)
	}
	for _, role := range roles {
		defs := byRole[role]
		checks = append(checks, func(ctx context.Context) error {
			if err := s.readyAsRole(ctx, role, defs); err != nil {
				return fmt.Errorf("export source role %s readiness: %w", role, err)
			}
			return nil
		})
	}
	return checks
}

func (s *Source) readyAsRole(ctx context.Context, role string, defs []definition) error {
	// Set the restricted role before pgx prepares the projection batch. Start
	// the read-only transaction and set its transaction-local role together.
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{
		BeginQuery: "BEGIN ISOLATION LEVEL READ COMMITTED READ ONLY; SET LOCAL ROLE " + pgx.Identifier{role}.Sanitize(),
	})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	const probeID = "00000000-0000-0000-0000-000000000000"
	var batch pgx.Batch
	batch.Queue("SELECT identity.account_export_session_current($1,$2,$3,$4)", probeID, "IN", probeID, probeID).
		QueryRow(func(row pgx.Row) error {
			var allowed bool
			return row.Scan(&allowed)
		})
	for _, d := range defs {
		batch.Queue("SELECT "+d.projection()+" FROM "+d.from+" WHERE false AND ("+d.where+") LIMIT 0", probeID, "IN", probeID).
			Query(func(rows pgx.Rows) error {
				rows.Close()
				if err := rows.Err(); err != nil {
					return fmt.Errorf("projection %s: %w", d.dataset.ID, err)
				}
				return nil
			})
	}
	if err := tx.SendBatch(ctx, &batch).Close(); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (d definition) projection() string {
	parts := make([]string, 0, len(d.columns)*2)
	for _, c := range d.columns {
		parts = append(parts, "'"+c.name+"'", c.expr)
	}
	return "jsonb_build_object(" + strings.Join(parts, ",") + ")"
}
func validActor(a ae.Actor) bool {
	for _, v := range []string{a.TenantID, a.SubjectID, a.SessionID} {
		if len(v) < 1 || len(v) > 128 || strings.TrimSpace(v) != v || strings.ContainsAny(v, "\r\n\t") {
			return false
		}
	}
	if a.Country != "IN" && a.Country != "NG" {
		return false
	}
	for _, r := range a.Roles {
		if strings.EqualFold(strings.TrimSpace(r), "GUEST") {
			return false
		}
	}
	return true
}
func (s *Source) Page(ctx context.Context, actor ae.Actor, request ae.SourceRequest) (ae.SourcePage, error) {
	out := ae.SourcePage{}
	if ctx == nil {
		return out, ae.ErrInvalid
	}
	if !validActor(actor) {
		return out, ae.ErrAuthRequired
	}
	d, ok := s.definitions[request.Dataset]
	if !ok {
		return out, ae.ErrNotFound
	}
	if _, err := uuid.Parse(request.JobID); err != nil || request.Limit < 1 || request.Limit > ae.MaxPageRecords || request.CutoffAt.IsZero() || request.CutoffAt.Year() < 2000 {
		return out, ae.ErrInvalid
	}
	c := cursor{Version: 1, Scope: actor.Scope, JobID: request.JobID, Dataset: request.Dataset, Cutoff: request.CutoffAt.UTC().Format(time.RFC3339Nano), At: time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)}
	if request.Cursor != "" {
		if err := s.openCursor(request.Cursor, &c); err != nil {
			return out, err
		}
		if c.Version != 1 || c.Scope != actor.Scope || c.JobID != request.JobID || c.Dataset != request.Dataset || c.Cutoff != request.CutoffAt.UTC().Format(time.RFC3339Nano) {
			return out, ae.ErrInvalid
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, "SET LOCAL ROLE "+d.role); err != nil {
		return out, err
	}
	if _, err = tx.Exec(ctx, "SET LOCAL statement_timeout='3500ms'"); err != nil {
		return out, err
	}
	check := func() error {
		var allowed bool
		if err := tx.QueryRow(ctx, "SELECT identity.account_export_session_current($1,$2,$3,$4)", actor.TenantID, actor.Country, actor.SubjectID, actor.SessionID).Scan(&allowed); err != nil {
			return err
		}
		if !allowed {
			return ae.ErrAuthRequired
		}
		return nil
	}
	if err = check(); err != nil {
		return out, err
	}
	var observed time.Time
	if err = tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&observed); err != nil {
		return out, err
	}
	if request.CutoffAt.After(observed.Add(time.Second)) {
		return out, ae.ErrInvalid
	}
	at := d.at
	if at == "" {
		at = "'1970-01-01T00:00:00Z'::timestamptz"
	}
	cutoff := ""
	if d.at != "" {
		cutoff = " AND " + d.at + "<=$4"
	} else {
		cutoff = " AND $4::timestamptz IS NOT NULL"
	}
	query := "WITH export_rows AS MATERIALIZED (SELECT " + at + " AS _at, " + d.key + "::text AS _key, " + d.projection() + " AS _record FROM " + d.from + " WHERE (" + d.where + ")" + cutoff + " AND (" + at + ", " + d.key + "::text COLLATE \"C\")>($5::timestamptz,$6::text COLLATE \"C\") ORDER BY " + at + ", " + d.key + "::text COLLATE \"C\" LIMIT $7) SELECT _at,_key,CASE WHEN octet_length(_record::text)>1048576 THEN NULL ELSE _record END FROM export_rows ORDER BY _at,_key COLLATE \"C\""
	rows, err := tx.Query(ctx, query, actor.TenantID, actor.Country, actor.SubjectID, request.CutoffAt, c.At, c.Key, request.Limit+1)
	if err != nil {
		return out, err
	}
	records := make([]json.RawMessage, 0, request.Limit)
	more := false
	pageBytes := 0
	for rows.Next() {
		var at time.Time
		var key string
		var record json.RawMessage
		if err = rows.Scan(&at, &key, &record); err != nil {
			rows.Close()
			return out, err
		}
		if len(records) == request.Limit {
			more = true
			break
		}
		if len(record) == 0 {
			rows.Close()
			return out, ae.ErrTooLarge
		}
		pageBytes += len(record)
		if pageBytes > int(ae.MaxPageBytes) {
			rows.Close()
			return out, ae.ErrTooLarge
		}

		records = append(records, append(json.RawMessage(nil), record...))
		c.At = at
		c.Key = key
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return out, err
	}
	if d.transform {
		transform := s.transforms[d.dataset.ID]
		if transform == nil {
			return out, ae.ErrUnavailable
		}
		count := len(records)
		records, err = transform(ctx, tx, actor, records)
		if err != nil {
			return out, err
		}
		if len(records) != count {
			return out, fmt.Errorf("%w: owner transform changed source membership", ae.ErrUnavailable)
		}
	}
	for _, record := range records {
		if err = validateRecord(d.dataset, record); err != nil {
			return out, err
		}
	}
	if err = check(); err != nil {
		return out, err
	}
	if err = tx.Commit(ctx); err != nil {
		return out, err
	}
	out = ae.SourcePage{Dataset: d.dataset.ID, SchemaVersion: d.dataset.SchemaVersion, CutoffAt: request.CutoffAt.UTC(), ObservedAt: observed.UTC(), Records: records, Complete: !more}
	if more {
		out.NextCursor, err = s.sealCursor(c)
		if err != nil {
			return ae.SourcePage{}, err
		}
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return ae.SourcePage{}, err
	}
	if len(encoded) > int(ae.MaxPageBytes) {
		return ae.SourcePage{}, ae.ErrTooLarge
	}
	return out, nil
}
func validateRecord(dataset ae.Dataset, raw json.RawMessage) error {
	var value map[string]json.RawMessage
	if err := json.Unmarshal(raw, &value); err != nil || value == nil {
		return ae.ErrUnavailable
	}
	if len(value) != len(dataset.Fields) {
		return fmt.Errorf("%w: dataset field mismatch", ae.ErrUnavailable)
	}
	for _, f := range dataset.Fields {
		v, ok := value[f.Name]
		if !ok || (!f.Optional && string(v) == "null") {
			return fmt.Errorf("%w: dataset field %s", ae.ErrUnavailable, f.Name)
		}
		if string(v) == "null" {
			continue
		}
		valid := false
		switch f.Type {
		case "string":
			var s string
			valid = json.Unmarshal(v, &s) == nil
		case "timestamp":
			var s string
			if json.Unmarshal(v, &s) == nil {
				_, err := time.Parse(time.RFC3339Nano, s)
				valid = err == nil
			}
		case "integer":
			var n json.Number
			decoder := json.NewDecoder(strings.NewReader(string(v)))
			decoder.UseNumber()
			if len(v) > 0 && (v[0] == '-' || v[0] >= '0' && v[0] <= '9') && decoder.Decode(&n) == nil {
				_, err := n.Int64()
				valid = err == nil
			}
		case "number":
			var n float64
			valid = json.Unmarshal(v, &n) == nil && !math.IsNaN(n) && !math.IsInf(n, 0)
		case "boolean":
			var b bool
			valid = json.Unmarshal(v, &b) == nil
		case "string-array":
			var a []json.RawMessage
			valid = json.Unmarshal(v, &a) == nil && a != nil
			for _, item := range a {
				var text string
				if len(item) == 0 || item[0] != '"' || json.Unmarshal(item, &text) != nil {
					valid = false
					break
				}
			}
		default:
			return fmt.Errorf("%w: unsupported dataset type", ae.ErrUnavailable)
		}
		if !valid {
			return fmt.Errorf("%w: dataset field type %s", ae.ErrUnavailable, f.Name)
		}
	}
	return nil
}
func (s *Source) sealCursor(c cursor) (string, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err = io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(s.aead.Seal(nonce, nonce, raw, []byte("p4u-account-export-source-cursor-v1:"+s.group)))
	if len(encoded) > 2048 {
		return "", ae.ErrTooLarge
	}
	return encoded, nil
}
func (s *Source) openCursor(encoded string, c *cursor) error {
	if len(encoded) > 2048 {
		return ae.ErrInvalid
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(raw) < s.aead.NonceSize() {
		return ae.ErrInvalid
	}
	plain, err := s.aead.Open(nil, raw[:s.aead.NonceSize()], raw[s.aead.NonceSize():], []byte("p4u-account-export-source-cursor-v1:"+s.group))
	if err != nil {
		return ae.ErrInvalid
	}
	if err = json.Unmarshal(plain, c); err != nil {
		return ae.ErrInvalid
	}
	return nil
}
