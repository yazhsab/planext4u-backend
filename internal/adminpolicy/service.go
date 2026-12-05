package adminpolicy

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

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Service struct {
	pool                                  *pgxpool.Pool
	clock                                 func() time.Time
	erasureRegistryEnabled                bool
	notificationPreferenceErasureEnabled  bool
	savedAddressErasureEnabled            bool
	privateMediaErasureEnabled            bool
	readyIdentityDocumentErasureEnabled   bool
	unusedDeliverySignatureErasureEnabled bool
	boundDeliverySignatureErasureEnabled  bool
	boundSignatureRecoveryEnabled         bool
	unusedDeliveryPhotoTombstoneEnabled   bool
	boundDeliveryPhotoErasureEnabled      bool
	boundPhotoRecoveryEnabled             bool
}

func NewService(pool *pgxpool.Pool, clock func() time.Time) (*Service, error) {
	if pool == nil || clock == nil {
		return nil, ErrInvalid
	}
	return &Service{pool: pool, clock: clock}, nil
}
func (s *Service) Ready(ctx context.Context) error {
	var ready bool
	err := s.pool.QueryRow(ctx, `SELECT to_regclass('configuration.admin_policy_revisions') IS NOT NULL AND to_regclass('configuration.admin_permission_cells') IS NOT NULL AND to_regclass('configuration.admin_role_bindings') IS NOT NULL AND to_regclass('configuration.admin_authorization_snapshots') IS NOT NULL AND to_regclass('configuration.admin_policy_commands') IS NOT NULL`).Scan(&ready)
	if err != nil {
		return err
	}
	if !ready {
		return ErrUnavailable
	}
	return nil
}
func identifier(v string) bool { return regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`).MatchString(v) }
func scope(tenant, country string) bool {
	return identifier(tenant) && tenant != "GLOBAL" && regexp.MustCompile(`^[A-Z]{2}$`).MatchString(country)
}
func decode(raw []byte, value any) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return len(raw) <= 65536 && d.Decode(value) == nil && d.Decode(new(any)) == io.EOF
}
func hash(value any) string {
	raw, _ := json.Marshal(value)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
func matrixLock(ctx context.Context, tx pgx.Tx, tenant, country string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "admin-policy:"+tenant+":"+country)
	return err
}

func readMatrix(ctx context.Context, tx pgx.Tx, tenant, country string) (global, local []Cell, revision, globalRevision int64, err error) {
	global, local = []Cell{}, []Cell{}
	rows, e := tx.Query(ctx, `SELECT tenant_id,country,revision FROM configuration.admin_policy_revisions WHERE (tenant_id='GLOBAL' AND country='*') OR (tenant_id=$1 AND country=$2)`, tenant, country)
	if e != nil {
		err = e
		return
	}
	for rows.Next() {
		var t, c string
		var r int64
		if e = rows.Scan(&t, &c, &r); e != nil {
			rows.Close()
			err = e
			return
		}
		if t == "GLOBAL" {
			globalRevision = r
		} else {
			revision = r
		}
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		err = e
		return
	}
	rows, e = tx.Query(ctx, `SELECT tenant_id,role,section,action,allowed FROM configuration.admin_permission_cells WHERE (tenant_id='GLOBAL' AND country='*') OR (tenant_id=$1 AND country=$2) ORDER BY role,section,action`, tenant, country)
	if e != nil {
		err = e
		return
	}
	for rows.Next() {
		var t string
		var c Cell
		if e = rows.Scan(&t, &c.Role, &c.Section, &c.Action, &c.Allowed); e != nil {
			rows.Close()
			err = e
			return
		}
		if !validRole(c.Role) || !contains(Sections, c.Section) || !contains(Actions, c.Action) {
			rows.Close()
			err = ErrInvalid
			return
		}
		if t == "GLOBAL" {
			global = append(global, c)
		} else {
			local = append(local, c)
		}
	}
	err = rows.Err()
	rows.Close()
	return
}

func evaluate(ctx context.Context, tx pgx.Tx, tenant, country, subject string, legacyRoles []string) (Access, error) {
	if !scope(tenant, country) || !identifier(subject) || len(legacyRoles) > 8 {
		return Access{}, ErrForbidden
	}
	roles := append([]string{}, legacyRoles...)
	managed := false
	err := tx.QueryRow(ctx, `SELECT roles FROM configuration.admin_role_bindings WHERE tenant_id=$1 AND country=$2 AND subject_id=$3`, tenant, country, subject).Scan(&roles)
	if err == nil {
		managed = true
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return Access{}, err
	}
	if len(roles) > 8 {
		return Access{}, ErrInvalid
	}
	seen := map[string]bool{}
	for _, role := range roles {
		if !knownRole(role) || seen[role] {
			return Access{}, ErrInvalid
		}
		seen[role] = true
	}
	global, local, rev, globalRev, err := readMatrix(ctx, tx, tenant, country)
	if err != nil {
		return Access{}, err
	}
	return compose(roles, managed, global, local, rev, globalRev), nil
}

func (s *Service) Evaluate(ctx context.Context, tenant, country, subject string, legacyRoles []string) (Access, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Access{}, err
	}
	defer tx.Rollback(ctx)
	a, err := evaluate(ctx, tx, tenant, country, subject, legacyRoles)
	if err != nil {
		return Access{}, err
	}
	return a, tx.Commit(ctx)
}

func (s *Service) Workspace(ctx context.Context, tenant, country string) (Workspace, error) {
	w := Workspace{Roles: append([]string{}, Roles...), Sections: append([]string{}, Sections...), Actions: append([]string{}, Actions...), Cells: []Cell{}, Bindings: []Binding{}, LegacyCompatibility: "Unmanaged legacy sessions retain their original capability ceiling. Explicit scoped bindings opt into PRD defaults; empty bindings revoke old sessions. Viewer grants never include mutations."}
	if !scope(tenant, country) {
		return w, ErrForbidden
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return w, err
	}
	defer tx.Rollback(ctx)
	global, local, rev, globalRev, err := readMatrix(ctx, tx, tenant, country)
	if err != nil {
		return w, err
	}
	w.Revision, w.GlobalRevision = rev, globalRev
	for _, role := range Roles {
		a := compose([]string{role}, true, global, local, rev, globalRev)
		for _, p := range a.Permissions {
			w.Cells = append(w.Cells, Cell{role, p.Section, p.Action, p.Allowed})
		}
	}
	rows, err := tx.Query(ctx, `SELECT subject_id,roles,revision,updated_at FROM configuration.admin_role_bindings WHERE tenant_id=$1 AND country=$2 ORDER BY subject_id LIMIT 1001`, tenant, country)
	if err != nil {
		return w, err
	}
	for rows.Next() {
		var b Binding
		if err = rows.Scan(&b.SubjectID, &b.Roles, &b.Revision, &b.UpdatedAt); err != nil {
			rows.Close()
			return w, err
		}
		if b.Roles == nil {
			b.Roles = []string{}
		}
		sort.Strings(b.Roles)
		w.Bindings = append(w.Bindings, b)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return w, err
	}
	if len(w.Bindings) > 1000 {
		return w, ErrInvalid
	}
	return w, tx.Commit(ctx)
}

func (s *Service) Apply(ctx context.Context, a Authorization, action, target string, raw []byte) error {
	if !scope(a.TenantID, a.Country) || !identifier(a.ChangeID) || len(a.ChangeID) < 8 || !identifier(a.RequestedBy) || !identifier(a.ApprovedBy) || a.RequestedBy == a.ApprovedBy || len(strings.TrimSpace(a.Reason)) < 8 || len(a.Reason) > 500 || len(raw) > 65536 {
		return ErrForbidden
	}
	fingerprint := hash(struct {
		Tenant, Country, Change, Requester, Approver, Reason string
		Action, Target                                       string
		Payload                                              json.RawMessage
	}{a.TenantID, a.Country, a.ChangeID, a.RequestedBy, a.ApprovedBy, a.Reason, action, target, raw})
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Global policy precedes local locks everywhere, avoiding cross-scope cycles.
	if err = matrixLock(ctx, tx, "GLOBAL", "*"); err != nil {
		return err
	}
	if err = matrixLock(ctx, tx, a.TenantID, a.Country); err != nil {
		return err
	}
	var previous, tenant, country string
	err = tx.QueryRow(ctx, `SELECT fingerprint,tenant_id,country FROM configuration.admin_policy_commands WHERE change_id=$1`, a.ChangeID).Scan(&previous, &tenant, &country)
	if err == nil {
		if previous != fingerprint || tenant != a.TenantID || country != a.Country {
			return ErrConflict
		}
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err = authorizeMutation(ctx, tx, a, action, target, raw); err != nil {
		return err
	}
	now := s.clock().UTC()
	switch action {
	case SetPermission:
		var input PermissionInput
		if !decode(raw, &input) || input.ExpectedRevision < 0 || !validRole(input.Role) || !contains(Sections, input.Section) || !contains(Actions, input.Action) || input.Allowed == nil {
			return ErrInvalid
		}
		if input.Role == Viewer && input.Action != Read && *input.Allowed || input.Role == SuperAdmin && !*input.Allowed {
			return ErrInvalid
		}
		t, c := a.TenantID, a.Country
		expectedTarget := "matrix:" + c
		if input.Global {
			t, c = "GLOBAL", "*"
			expectedTarget = "matrix:GLOBAL"
		}
		if target != expectedTarget {
			return ErrInvalid
		}
		var revision int64
		err = tx.QueryRow(ctx, `SELECT revision FROM configuration.admin_policy_revisions WHERE tenant_id=$1 AND country=$2`, t, c).Scan(&revision)
		if errors.Is(err, pgx.ErrNoRows) {
			revision = 0
		} else if err != nil {
			return err
		}
		if revision != input.ExpectedRevision {
			return ErrConflict
		}
		if revision == 0 {
			_, err = tx.Exec(ctx, `INSERT INTO configuration.admin_policy_revisions(tenant_id,country,revision) VALUES($1,$2,1)`, t, c)
		} else {
			_, err = tx.Exec(ctx, `UPDATE configuration.admin_policy_revisions SET revision=revision+1 WHERE tenant_id=$1 AND country=$2`, t, c)
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO configuration.admin_permission_cells(tenant_id,country,role,section,action,allowed,revision,change_id) VALUES($1,$2,$3,$4,$5,$6,$7,$8)
 ON CONFLICT(tenant_id,country,role,section,action) DO UPDATE SET allowed=excluded.allowed,revision=excluded.revision,change_id=excluded.change_id`, t, c, input.Role, input.Section, input.Action, *input.Allowed, revision+1, a.ChangeID)
	case SetAdminRoles:
		var input BindingInput
		if !decode(raw, &input) || input.Roles == nil || input.SubjectID != target || !identifier(target) || target == a.RequestedBy || target == a.ApprovedBy || input.ExpectedRevision < 0 || len(*input.Roles) > 8 {
			return ErrInvalid
		}
		seen := map[string]bool{}
		roles := append([]string{}, (*input.Roles)...)
		for _, role := range roles {
			if !validRole(role) || seen[role] {
				return ErrInvalid
			}
			seen[role] = true
		}
		sort.Strings(roles)
		var revision int64
		err = tx.QueryRow(ctx, `SELECT revision FROM configuration.admin_role_bindings WHERE tenant_id=$1 AND country=$2 AND subject_id=$3`, a.TenantID, a.Country, target).Scan(&revision)
		if errors.Is(err, pgx.ErrNoRows) {
			revision = 0
		} else if err != nil {
			return err
		}
		if revision != input.ExpectedRevision {
			return ErrConflict
		}
		_, err = tx.Exec(ctx, `INSERT INTO configuration.admin_role_bindings(tenant_id,country,subject_id,roles,revision,updated_at) VALUES($1,$2,$3,$4,$5,$6)
 ON CONFLICT(tenant_id,country,subject_id) DO UPDATE SET roles=excluded.roles,revision=excluded.revision,updated_at=excluded.updated_at`, a.TenantID, a.Country, target, roles, revision+1, now)
	default:
		return ErrInvalid
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO configuration.admin_policy_commands(change_id,tenant_id,country,requested_by,approved_by,fingerprint,action,target_id,reason,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, a.ChangeID, a.TenantID, a.Country, a.RequestedBy, a.ApprovedBy, fingerprint, action, target, a.Reason, now)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}
