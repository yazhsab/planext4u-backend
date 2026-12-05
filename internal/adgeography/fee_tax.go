package adgeography

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5"
)

func feeTaxReady(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) error {
	var available bool
	if err := db.QueryRow(ctx, `SELECT to_regprocedure('configuration.advertising_fee_tax_ready()') IS NOT NULL
 AND COALESCE(has_function_privilege(current_user,to_regprocedure('configuration.advertising_fee_tax_ready()'),'EXECUTE'),false)
 AND COALESCE(has_function_privilege(current_user,to_regprocedure('configuration.advertising_fee_tax_facts(uuid,text,text)'),'EXECUTE'),false)`).Scan(&available); err != nil {
		return err
	}
	if !available {
		return ErrForbidden
	}
	if err := db.QueryRow(ctx, `SELECT current_user='planext4u_admin_runtime' AND configuration.advertising_fee_tax_ready()`).Scan(&available); err != nil {
		return err
	}
	if !available {
		return ErrForbidden
	}
	return nil
}

// A historical exact replay may return its immutable receipt after a newer
// fee revision. It must still reject damaged owner history and never restores
// that older allocation's currentness or authorizes a new payout.
func feeTaxHistoryHealthy(ctx context.Context, tx pgx.Tx, r Request) error {
	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT configuration.advertising_fee_tax_facts($1,$2,$3)`, r.TenantID, r.Country, r.OriginalChangeID).Scan(&raw); err != nil {
		return err
	}
	if len(raw) == 0 {
		return nil
	}
	var facts struct {
		Unsupported bool `json:"unsupported"`
	}
	if json.Unmarshal(raw, &facts) != nil || facts.Unsupported {
		return ErrEvidence
	}
	return nil
}
