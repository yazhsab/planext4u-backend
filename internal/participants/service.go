package participants

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Service struct {
	pool  *pgxpool.Pool
	clock func() time.Time
}

func NewService(pool *pgxpool.Pool, clock func() time.Time) (*Service, error) {
	if pool == nil || clock == nil {
		return nil, ErrInvalid
	}
	return &Service{pool, clock}, nil
}
func (s *Service) Ready(ctx context.Context) error {
	var ready bool
	if err := s.pool.QueryRow(ctx, `SELECT to_regclass('identity.participant_profiles') IS NOT NULL AND to_regclass('identity.participant_status_events') IS NOT NULL AND to_regclass('identity.participant_commands') IS NOT NULL AND to_regprocedure('identity.participant_is_operational(text,text,text)') IS NOT NULL`).Scan(&ready); err != nil {
		return err
	}
	if !ready {
		return ErrUnavailable
	}
	if err := s.pool.QueryRow(ctx, `SELECT has_function_privilege(current_user,'identity.participant_is_operational(text,text,text)','EXECUTE') AND has_schema_privilege(current_user,'identity','USAGE')`).Scan(&ready); err != nil {
		return err
	}
	if !ready {
		return ErrUnavailable
	}
	return nil
}

var identifier = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
var country = regexp.MustCompile(`^[A-Z]{2}$`)
var key = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)

func validScope(tenant, region string) bool {
	return identifier.MatchString(tenant) && country.MatchString(region)
}
func validText(v string, max int) bool {
	if !utf8.ValidString(v) || utf8.RuneCountInString(v) > max {
		return false
	}
	for _, r := range v {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}
func decode(raw []byte, out any) bool {
	if len(raw) > 65536 {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(out) == nil && d.Decode(new(any)) == io.EOF
}
func contains(values []string, v string) bool {
	for _, x := range values {
		if x == v {
			return true
		}
	}
	return false
}
func validInput(in *Input) bool {
	if !identifier.MatchString(in.IdentityID) || in.ExpectedRevision < 0 || len(in.Roles) < 1 || len(in.Roles) > len(Roles) || !contains(in.Roles, in.PrimaryRole) || len(in.Attributes) > 32 || len(in.Metrics) > 16 {
		return false
	}
	seen := map[string]bool{}
	for _, r := range in.Roles {
		if !contains(Roles, r) || seen[r] {
			return false
		}
		seen[r] = true
	}
	sort.Strings(in.Roles)
	for k, v := range in.Attributes {
		if !key.MatchString(k) || !validText(v, 160) {
			return false
		}
		for _, s := range []string{"password", "secret", "token", "bank", "ifsc", "account", "card"} {
			if strings.Contains(k, s) {
				return false
			}
		}
	}
	for k, v := range in.Metrics {
		if !key.MatchString(k) || v < 0 || v > 9007199254740991 {
			return false
		}
	}
	if in.Attributes == nil {
		in.Attributes = map[string]string{}
	}
	if in.Metrics == nil {
		in.Metrics = map[string]int64{}
	}
	return true
}

// Apply commits a governed mutation and immutable replay receipt together.
// The authenticated executor, not this payload, supplies the independent actors.
func (s *Service) Apply(ctx context.Context, a Authorization, action, target string, raw []byte) error {
	a.Reason = strings.TrimSpace(a.Reason)
	if !validScope(a.TenantID, a.Country) || !identifier.MatchString(a.RequestedBy) || !identifier.MatchString(a.ApprovedBy) || a.RequestedBy == a.ApprovedBy || !identifier.MatchString(a.ChangeID) || len(a.ChangeID) < 8 || !validText(a.Reason, 500) || utf8.RuneCountInString(a.Reason) < 8 {
		return ErrForbidden
	}
	if !identifier.MatchString(target) || len(raw) > 65536 || !json.Valid(raw) {
		return ErrInvalid
	}
	encoded, _ := json.Marshal(struct {
		Authorization  Authorization
		Action, Target string
		Payload        json.RawMessage
	}{a, action, target, raw})
	sum := sha256.Sum256(encoded)
	fingerprint := hex.EncodeToString(sum[:])
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Placement locks commercial geography before checking live eligibility.
	// Financial reservation/close uses the same franchise scope lock next.
	for _, lock := range []string{"commercialgeo:" + a.TenantID, "franchise:" + a.TenantID + ":" + a.Country, "participants:" + a.TenantID + ":" + a.Country} {
		if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, lock); err != nil {
			return err
		}
	}
	var previous, tenant, region string
	err = tx.QueryRow(ctx, `SELECT fingerprint,tenant_id,country FROM identity.participant_commands WHERE change_id=$1`, a.ChangeID).Scan(&previous, &tenant, &region)
	if err == nil {
		if previous != fingerprint || tenant != a.TenantID || region != a.Country {
			return ErrConflict
		}
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var disabled *time.Time
	if err = tx.QueryRow(ctx, `SELECT disabled_at FROM identity.organization_subjects WHERE tenant_id=$1 AND id=$2`, a.TenantID, target).Scan(&disabled); errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	now := s.clock().UTC()
	switch action {
	case Register, Update:
		var in Input
		if !decode(raw, &in) || !validInput(&in) || in.IdentityID != target {
			return ErrInvalid
		}
		if disabled != nil {
			return ErrForbidden
		}
		attributes, _ := json.Marshal(in.Attributes)
		metrics, _ := json.Marshal(in.Metrics)
		if action == Register {
			if in.ExpectedRevision != 0 {
				return ErrConflict
			}
			result, e := tx.Exec(ctx, `INSERT INTO identity.participant_profiles(tenant_id,country,identity_id,roles,primary_role,status,attributes,metrics,revision,enrolled_at,status_changed_at,updated_at) VALUES($1,$2,$3,$4,$5,'REGISTERED',$6,$7,1,$8,$8,$8) ON CONFLICT DO NOTHING`, a.TenantID, a.Country, target, in.Roles, in.PrimaryRole, attributes, metrics, now)
			if e != nil {
				return e
			}
			if result.RowsAffected() != 1 {
				return ErrConflict
			}
			_, err = tx.Exec(ctx, `INSERT INTO identity.participant_status_events(tenant_id,country,identity_id,revision,status,effective_at,change_id) VALUES($1,$2,$3,1,'REGISTERED',$4,$5)`, a.TenantID, a.Country, target, now, a.ChangeID)
		} else {
			result, e := tx.Exec(ctx, `UPDATE identity.participant_profiles SET roles=$4,primary_role=$5,attributes=$6,metrics=$7,revision=revision+1,updated_at=$8 WHERE tenant_id=$1 AND country=$2 AND identity_id=$3 AND revision=$9`, a.TenantID, a.Country, target, in.Roles, in.PrimaryRole, attributes, metrics, now, in.ExpectedRevision)
			err = e
			if e == nil && result.RowsAffected() != 1 {
				return ErrConflict
			}
		}
	case SetStatus:
		var in StatusInput
		if !decode(raw, &in) || in.IdentityID != target || in.ExpectedRevision < 1 || !contains(Statuses, in.Status) || !validText(in.VerificationReference, 160) {
			return ErrInvalid
		}
		var current string
		var revision int64
		var changedAt time.Time
		if err = tx.QueryRow(ctx, `SELECT status,revision,status_changed_at FROM identity.participant_profiles WHERE tenant_id=$1 AND country=$2 AND identity_id=$3`, a.TenantID, a.Country, target).Scan(&current, &revision, &changedAt); errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if revision != in.ExpectedRevision || current == in.Status || now.Before(changedAt) {
			return ErrConflict
		}
		if in.Status == Online && (current != Registered || disabled != nil || !identifier.MatchString(in.VerificationReference) || len(in.VerificationReference) < 8) {
			return ErrForbidden
		}
		if current == Rejected && in.Status != Registered {
			return ErrForbidden
		}
		_, err = tx.Exec(ctx, `UPDATE identity.participant_profiles SET status=$4,revision=revision+1,status_changed_at=$5,updated_at=$5 WHERE tenant_id=$1 AND country=$2 AND identity_id=$3`, a.TenantID, a.Country, target, in.Status, now)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO identity.participant_status_events(tenant_id,country,identity_id,revision,status,effective_at,verification_reference,change_id) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, a.TenantID, a.Country, target, revision+1, in.Status, now, in.VerificationReference, a.ChangeID)
	default:
		return ErrInvalid
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO identity.participant_commands(change_id,tenant_id,country,requested_by,approved_by,action,target_id,fingerprint,reason,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, a.ChangeID, a.TenantID, a.Country, a.RequestedBy, a.ApprovedBy, action, target, fingerprint, a.Reason, now)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Service) Eligible(ctx context.Context, tenant, region, subject string) (bool, error) {
	if !validScope(tenant, region) || !identifier.MatchString(subject) {
		return false, ErrInvalid
	}
	var eligible bool
	err := s.pool.QueryRow(ctx, `SELECT identity.participant_is_operational($1,$2,$3)`, tenant, region, subject).Scan(&eligible)
	return eligible, err
}

func (s *Service) Workspace(ctx context.Context, tenant, region string) (Workspace, error) {
	return s.List(ctx, tenant, region, "", 100)
}
func (s *Service) List(ctx context.Context, tenant, region, cursor string, limit int) (Workspace, error) {
	w := Workspace{Country: region, Roles: append([]string{}, Roles...), Statuses: append([]string{}, Statuses...), Items: []Profile{}, SnapshotAt: s.clock().UTC()}
	if !validScope(tenant, region) || cursor != "" && !identifier.MatchString(cursor) || limit < 1 || limit > 500 {
		return w, ErrInvalid
	}
	rows, err := s.pool.Query(ctx, `SELECT p.identity_id,p.roles,p.primary_role,p.status,p.attributes,p.metrics,p.revision,i.created_at,p.enrolled_at,p.status_changed_at,p.updated_at,(p.status='ONLINE' AND i.disabled_at IS NULL) FROM identity.participant_profiles p JOIN identity.organization_subjects i ON i.id=p.identity_id AND i.tenant_id=p.tenant_id WHERE p.tenant_id=$1 AND p.country=$2 AND p.identity_id>$3 ORDER BY p.identity_id LIMIT $4`, tenant, region, cursor, limit+1)
	if err != nil {
		return w, err
	}
	defer rows.Close()
	for rows.Next() {
		var p Profile
		var attributes, metrics []byte
		if err = rows.Scan(&p.IdentityID, &p.Roles, &p.PrimaryRole, &p.Status, &attributes, &metrics, &p.Revision, &p.JoinedAt, &p.EnrolledAt, &p.StatusChangedAt, &p.UpdatedAt, &p.OperationalAllowed); err != nil {
			return w, err
		}
		if json.Unmarshal(attributes, &p.Attributes) != nil || json.Unmarshal(metrics, &p.Metrics) != nil {
			return w, ErrUnavailable
		}
		w.Items = append(w.Items, p)
	}
	if err = rows.Err(); err != nil {
		return w, err
	}
	if len(w.Items) > limit {
		w.Items = w.Items[:limit]
		w.NextCursor = w.Items[limit-1].IdentityID
	}
	return w, nil
}
func (s *Service) History(ctx context.Context, tenant, region, subject string) ([]Event, error) {
	result := []Event{}
	if !validScope(tenant, region) || !identifier.MatchString(subject) {
		return result, ErrInvalid
	}
	rows, err := s.pool.Query(ctx, `SELECT revision,status,effective_at,verification_reference,change_id FROM identity.participant_status_events WHERE tenant_id=$1 AND country=$2 AND identity_id=$3 ORDER BY revision DESC LIMIT 1000`, tenant, region, subject)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var event Event
		if err = rows.Scan(&event.Revision, &event.Status, &event.EffectiveAt, &event.VerificationReference, &event.ChangeID); err != nil {
			return result, err
		}
		result = append(result, event)
	}
	return result, rows.Err()
}
