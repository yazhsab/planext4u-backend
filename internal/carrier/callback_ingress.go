package carrier

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	CallbackRole            = "planext4u_carrier_callback_runtime"
	CallbackProcedure       = "fulfillment.apply_signed_carrier_product_callback(uuid,text,uuid,text,uuid,text,text,bigint,text,timestamptz,timestamptz,text,text,text,text)"
	LegacyCallbackProcedure = "fulfillment.attest_signed_carrier_product_delivery(uuid,text,uuid,text,uuid,text,text,bigint,timestamptz,timestamptz,text,text,text,text)"
)

func (a *DeliveryAttester) IngressReady(ctx context.Context) error {
	if a.pool == nil || a.readyForProcedure(ctx, CallbackProcedure) != nil {
		return ErrUnavailable
	}
	const query = `SELECT COALESCE(NOT has_function_privilege(to_regprocedure($2),'EXECUTE')
		AND NOT has_any_column_privilege('planext4u_fulfillment_runtime',to_regclass('fulfillment.carrier_product_bindings'),'INSERT')
		AND NOT has_any_column_privilege('planext4u_fulfillment_runtime',to_regclass('fulfillment.carrier_product_events'),'INSERT')
		AND NOT has_function_privilege('planext4u_fulfillment_runtime',to_regprocedure($1),'EXECUTE')
		AND (SELECT count(*)=2 FROM pg_trigger t JOIN (VALUES
			('carrier_product_events','carrier_isolated_event_writer','require_isolated_carrier_event_writer'),
			('carrier_product_bindings','carrier_authorized_binding_writer','require_authorized_carrier_binding_writer')
		) expected(table_name,trigger_name,function_name) ON t.tgname=expected.trigger_name
			AND t.tgrelid=to_regclass('fulfillment.'||expected.table_name)
			AND t.tgfoid=to_regprocedure('fulfillment.'||expected.function_name||'()')
		WHERE t.tgenabled='A' AND NOT t.tgisinternal),false)`
	var ready bool
	if err := a.pool.QueryRow(ctx, query, CallbackProcedure, LegacyCallbackProcedure).Scan(&ready); err != nil || !ready {
		return ErrUnavailable
	}
	return nil
}

func (a *DeliveryAttester) RecordCallback(ctx context.Context, callback SignedCallback) (Status, error) {
	if a.pool == nil {
		return Status{}, ErrDisabled
	}
	account := a.authorities[authorityKey{callback.AuthorityID, callback.GenerationID}]
	event, occurred, signed, err := authenticateCallback(account, callback, a.now().UTC().Truncate(time.Microsecond))
	if err != nil {
		return Status{}, err
	}
	bodyDigest, authenticationDigest := sha256.Sum256(callback.Body), sha256.Sum256([]byte(callback.Signature))
	tx, err := a.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return Status{}, databaseError(err)
	}
	defer tx.Rollback(ctx)
	const apply = `SELECT observed_at,replayed FROM fulfillment.apply_signed_carrier_product_callback(
		$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,NULLIF($13,''),NULLIF($14,''),$15)`
	var observed time.Time
	var replayed bool
	if err := tx.QueryRow(ctx, apply, account.TenantID, account.Country, event.BindingID,
		callback.AuthorityID, callback.GenerationID, event.ConsignmentReference, event.EventID, event.Sequence,
		event.Stage, occurred, signed, hex.EncodeToString(bodyDigest[:]), event.ProofReference, event.ProofSHA256,
		hex.EncodeToString(authenticationDigest[:])).Scan(&observed, &replayed); err != nil {
		return Status{}, databaseError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Status{}, databaseError(err)
	}
	return observedStatus(event.BindingID, event.Stage, observed, replayed), nil
}
