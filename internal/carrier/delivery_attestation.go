package carrier

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DeliveryAttester independently verifies carrier callbacks. Its connection
// must use the isolated carrier callback role, without ordinary fulfillment
// or ordering write privileges. The stored witness can be used after restart
// without receiving or revalidating a stale provider callback.
type DeliveryAttester struct {
	pool        *pgxpool.Pool
	authorities map[authorityKey]Authority
	now         func() time.Time
}

func NewDeliveryAttester(config Config, pool *pgxpool.Pool, clock func() time.Time) (*DeliveryAttester, error) {
	if !config.Enabled {
		return &DeliveryAttester{}, nil
	}
	if pool == nil || len(config.Authorities) == 0 || len(config.Authorities) > 32 {
		return nil, ErrUnavailable
	}
	accounts, err := configuredAuthorities(config.Authorities)
	if err != nil {
		return nil, err
	}
	if clock == nil {
		clock = time.Now
	}
	return &DeliveryAttester{pool: pool, authorities: accounts, now: clock}, nil
}

func (a *DeliveryAttester) Ready(ctx context.Context) error {
	if a.pool == nil {
		return nil
	}
	return a.readyForProcedure(ctx, LegacyCallbackProcedure)
}

func (a *DeliveryAttester) readyForProcedure(ctx context.Context, procedure string) error {
	var ready bool
	const probe = `SELECT COALESCE(current_user='planext4u_carrier_callback_runtime'
		AND has_function_privilege(to_regprocedure($1),'EXECUTE')
		AND NOT has_table_privilege(to_regclass('fulfillment.carrier_signed_delivery_attestations'),'SELECT,INSERT,UPDATE,DELETE,TRUNCATE')
		AND NOT has_table_privilege(to_regclass('fulfillment.carrier_product_events'),'SELECT,INSERT,UPDATE,DELETE,TRUNCATE')
		AND (SELECT count(*)=2 FROM pg_trigger t JOIN (VALUES
			('carrier_product_events','carrier_product_event_fence','enforce_carrier_product_event'),
			('carrier_signed_delivery_attestations','carrier_signed_delivery_attestation_immutable','reject_carrier_product_history_mutation')
		) expected(table_name,trigger_name,function_name) ON t.tgname=expected.trigger_name
			AND t.tgrelid=to_regclass('fulfillment.'||expected.table_name)
			AND t.tgfoid=to_regprocedure('fulfillment.'||expected.function_name||'()')
		WHERE t.tgenabled='A' AND NOT t.tgisinternal),false)`
	if err := a.pool.QueryRow(ctx, probe, procedure).Scan(&ready); err != nil || !ready {
		return ErrUnavailable
	}
	return nil
}

func (a *DeliveryAttester) AttestDelivered(ctx context.Context, callback SignedCallback) error {
	if a.pool == nil {
		return ErrDisabled
	}
	account := a.authorities[authorityKey{callback.AuthorityID, callback.GenerationID}]
	event, occurred, signed, err := authenticateCallback(account, callback, a.now().UTC().Truncate(time.Microsecond))
	if err != nil {
		return err
	}
	if event.Stage != StageDelivered {
		return ErrInvalid
	}
	bodyDigest := sha256.Sum256(callback.Body)
	authenticationDigest := sha256.Sum256([]byte(callback.Signature))
	tx, err := a.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return databaseError(err)
	}
	defer tx.Rollback(ctx)
	const attest = `SELECT fulfillment.attest_signed_carrier_product_delivery($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`
	var accepted bool
	if err := tx.QueryRow(ctx, attest, account.TenantID, account.Country, event.BindingID, callback.AuthorityID,
		callback.GenerationID, event.ConsignmentReference, event.EventID, event.Sequence, occurred, signed,
		hex.EncodeToString(bodyDigest[:]), event.ProofReference, event.ProofSHA256, hex.EncodeToString(authenticationDigest[:])).Scan(&accepted); err != nil {
		return databaseError(err)
	}
	if !accepted {
		return ErrNotFound
	}
	if err := tx.Commit(ctx); err != nil {
		return databaseError(err)
	}
	return nil
}
