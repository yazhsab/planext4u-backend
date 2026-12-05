package audiences

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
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
	err := s.pool.QueryRow(ctx, `SELECT to_regclass('configuration.audience_groups') IS NOT NULL AND to_regclass('configuration.audience_members') IS NOT NULL AND to_regclass('configuration.audience_membership_events') IS NOT NULL AND to_regclass('configuration.audience_runs') IS NOT NULL AND to_regclass('configuration.audience_commands') IS NOT NULL AND to_regclass('identity.participant_profiles') IS NOT NULL AND to_regclass('configuration.reporting_memberships') IS NOT NULL`).Scan(&ready)
	if err != nil {
		return err
	}
	if !ready {
		return ErrUnavailable
	}
	return nil
}

func (s *Service) Apply(ctx context.Context, a Authorization, action, target string, raw []byte) error {
	a.Reason = strings.TrimSpace(a.Reason)
	if !validScope(a.TenantID, a.Country) || !identifier.MatchString(a.RequestedBy) || !identifier.MatchString(a.ApprovedBy) || a.RequestedBy == a.ApprovedBy || !identifier.MatchString(a.ChangeID) || len(a.ChangeID) < 8 || !text(a.Reason, 500) || utf8.RuneCountInString(a.Reason) < 8 {
		return ErrForbidden
	}
	if !validID(target) || len(raw) > 65536 || !json.Valid(raw) {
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
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "audiences:"+a.TenantID+":"+a.Country); err != nil {
		return err
	}
	var previous, tenant, country string
	err = tx.QueryRow(ctx, `SELECT fingerprint,tenant_id::text,country FROM configuration.audience_commands WHERE change_id=$1`, a.ChangeID).Scan(&previous, &tenant, &country)
	if err == nil {
		if previous != fingerprint || tenant != a.TenantID || country != a.Country {
			return ErrConflict
		}
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	now := s.clock().UTC()
	switch action {
	case Create, Update:
		var input Input
		if !decode(raw, &input) || !validInput(input) || input.ID != target {
			return ErrInvalid
		}
		if err = validateReferences(ctx, tx, a.TenantID, a.Country, input.Rule); err != nil {
			return err
		}
		rule := []byte(`{}`)
		if input.Rule != nil {
			rule, _ = json.Marshal(input.Rule)
		}
		var next *time.Time
		if input.Kind == Dynamic && *input.Enabled {
			next = &now
		}
		if action == Create {
			if input.ExpectedRevision != 0 {
				return ErrConflict
			}
			computed := 0
			if input.Kind == Static {
				computed = 1
			}
			result, e := tx.Exec(ctx, `INSERT INTO configuration.audience_groups(id,tenant_id,country,name,kind,enabled,rule,schedule_seconds,revision,computed_revision,next_run_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,1,$9,$10,$11) ON CONFLICT DO NOTHING`, target, a.TenantID, a.Country, strings.TrimSpace(input.Name), input.Kind, *input.Enabled, rule, input.ScheduleSeconds, computed, next, now)
			err = e
			if e == nil && result.RowsAffected() != 1 {
				return ErrConflict
			}
		} else {
			result, e := tx.Exec(ctx, `UPDATE configuration.audience_groups SET name=$4,enabled=$5,rule=$6,schedule_seconds=$7,revision=revision+1,computed_revision=CASE WHEN kind='STATIC' THEN revision+1 ELSE computed_revision END,next_run_at=$8,last_error_code='',updated_at=$9 WHERE id=$3 AND tenant_id=$1 AND country=$2 AND revision=$10 AND kind=$11`, a.TenantID, a.Country, target, strings.TrimSpace(input.Name), *input.Enabled, rule, input.ScheduleSeconds, next, now, input.ExpectedRevision, input.Kind)
			err = e
			if e == nil && result.RowsAffected() != 1 {
				return ErrConflict
			}
		}
	case SetMembers:
		var input MembersInput
		if !decode(raw, &input) || input.AudienceID != target || input.ExpectedRevision < 1 || input.IdentityIDs == nil || len(input.IdentityIDs) > 1000 {
			return ErrInvalid
		}
		seen := map[string]bool{}
		for _, id := range input.IdentityIDs {
			if !identifier.MatchString(id) || seen[id] {
				return ErrInvalid
			}
			seen[id] = true
		}
		sort.Strings(input.IdentityIDs)
		g, e := readGroup(ctx, tx, a.TenantID, a.Country, target, true)
		if e != nil {
			return e
		}
		if g.Kind != Static || g.Revision != input.ExpectedRevision {
			return ErrConflict
		}
		var valid int
		if err = tx.QueryRow(ctx, `SELECT count(*) FROM identity.participant_profiles p JOIN identity.organization_subjects i ON i.id=p.identity_id AND i.tenant_id=p.tenant_id WHERE p.tenant_id=$1 AND p.country=$2 AND p.identity_id=ANY($3::text[]) AND i.disabled_at IS NULL`, a.TenantID, a.Country, input.IdentityIDs).Scan(&valid); err != nil {
			return err
		}
		if valid != len(input.IdentityIDs) {
			return ErrInvalid
		}
		if _, err = tx.Exec(ctx, `UPDATE configuration.audience_groups SET revision=revision+1,updated_at=$4 WHERE tenant_id=$1 AND country=$2 AND id=$3`, a.TenantID, a.Country, target, now); err != nil {
			return err
		}
		g.Revision++
		err = replaceMembers(ctx, tx, a.TenantID, a.Country, g, input.IdentityIDs, a.ChangeID, now)
	case Recompute:
		var input RevisionInput
		if !decode(raw, &input) || input.AudienceID != target || input.ExpectedRevision < 1 {
			return ErrInvalid
		}
		g, e := readGroup(ctx, tx, a.TenantID, a.Country, target, true)
		if e != nil {
			return e
		}
		if g.Kind != Dynamic || !g.Enabled || g.Revision != input.ExpectedRevision || g.Rule == nil {
			return ErrConflict
		}
		members, e := evaluate(ctx, tx, a.TenantID, a.Country, *g.Rule, now)
		if e != nil {
			return e
		}
		err = replaceMembers(ctx, tx, a.TenantID, a.Country, g, members, a.ChangeID, now)
	case Deactivate:
		var input RevisionInput
		if !decode(raw, &input) || input.AudienceID != target || input.ExpectedRevision < 1 {
			return ErrInvalid
		}
		result, e := tx.Exec(ctx, `UPDATE configuration.audience_groups SET enabled=false,revision=revision+1,next_run_at=NULL,updated_at=$4 WHERE tenant_id=$1 AND country=$2 AND id=$3 AND revision=$5`, a.TenantID, a.Country, target, now, input.ExpectedRevision)
		err = e
		if e == nil && result.RowsAffected() != 1 {
			return ErrConflict
		}
	default:
		return ErrInvalid
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO configuration.audience_commands(change_id,tenant_id,country,requested_by,approved_by,action,target_id,fingerprint,reason,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, a.ChangeID, a.TenantID, a.Country, a.RequestedBy, a.ApprovedBy, action, target, fingerprint, a.Reason, now)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func replaceMembers(ctx context.Context, tx pgx.Tx, tenant, country string, g Audience, members []string, change string, now time.Time) error {
	generation := g.MembershipRevision + 1
	// Differences and the replacement commit with the generation header, so a
	// crash cannot expose a partially removed or partially populated audience.
	added, err := tx.Exec(ctx, `INSERT INTO configuration.audience_membership_events(audience_id,tenant_id,country,generation,identity_id,action,computed_at,change_id) SELECT $1,$2,$3,$4,id,'ADDED',$5,$6 FROM unnest($7::text[]) id WHERE NOT EXISTS(SELECT 1 FROM configuration.audience_members m WHERE m.audience_id=$1 AND m.identity_id=id)`, g.ID, tenant, country, generation, now, change, members)
	if err != nil {
		return err
	}
	removed, err := tx.Exec(ctx, `INSERT INTO configuration.audience_membership_events(audience_id,tenant_id,country,generation,identity_id,action,computed_at,change_id) SELECT $1,$2,$3,$4,identity_id,'REMOVED',$5,$6 FROM configuration.audience_members WHERE audience_id=$1 AND NOT(identity_id=ANY($7::text[]))`, g.ID, tenant, country, generation, now, change, members)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM configuration.audience_members WHERE audience_id=$1 AND NOT(identity_id=ANY($2::text[]))`, g.ID, members); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO configuration.audience_members(audience_id,tenant_id,country,identity_id,added_at) SELECT $1,$2,$3,id,$4 FROM unnest($5::text[]) id ON CONFLICT DO NOTHING`, g.ID, tenant, country, now, members); err != nil {
		return err
	}
	var next *time.Time
	if g.Kind == Dynamic && g.Enabled {
		t := now.Add(time.Duration(g.ScheduleSeconds) * time.Second)
		next = &t
	}
	if _, err = tx.Exec(ctx, `UPDATE configuration.audience_groups SET membership_revision=$4,computed_revision=revision,last_computed_at=$5,next_run_at=$6,last_error_code='',updated_at=$5 WHERE tenant_id=$1 AND country=$2 AND id=$3`, tenant, country, g.ID, generation, now, next); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO configuration.audience_runs(id,audience_id,tenant_id,country,rule_revision,generation,status,member_count,added_count,removed_count,change_id,computed_at) VALUES($1,$2,$3,$4,$5,$6,'SUCCEEDED',$7,$8,$9,$10,$11)`, uuid.NewString(), g.ID, tenant, country, g.Revision, generation, len(members), added.RowsAffected(), removed.RowsAffected(), change, now)
	return err
}
