//go:build linux || darwin

package main

import (
	"context"
	"net/netip"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// This draft accepts disposable databases only. A future production wrapper
// needs an independently verified external serving fence and restore target.
var scratchNameFormat = regexp.MustCompile(`^p4u_media_restore_[a-z0-9_]{1,42}$`)

func scratchDatabaseName(name string) bool { return scratchNameFormat.MatchString(name) }

type pgOwner struct{ connection *pgx.Conn }

func openScratchOwner(ctx context.Context, config restoreConfig) (*pgOwner, error) {
	data, err := readPrivateFile(config.databaseURLFile, 4096)
	if err != nil {
		return nil, errRestoreBlocked
	}
	defer clear(data)
	settings, err := pgx.ParseConfig(strings.TrimSpace(string(data)))
	if err != nil || settings.Database != config.databaseName || !scratchDatabaseName(settings.Database) ||
		!scratchHost(settings.Host) {
		return nil, errRestoreBlocked
	}
	for _, fallback := range settings.Fallbacks {
		if !scratchHost(fallback.Host) {
			return nil, errRestoreBlocked
		}
	}
	settings.ConnectTimeout = 5 * time.Second
	connection, err := pgx.ConnectConfig(ctx, settings)
	if err != nil {
		return nil, errRestoreBlocked
	}
	var database string
	if err := connection.QueryRow(ctx, `SELECT current_database()`).Scan(&database); err != nil || database != config.databaseName {
		_ = connection.Close(ctx)
		return nil, errRestoreBlocked
	}
	return &pgOwner{connection: connection}, nil
}

func scratchHost(host string) bool {
	address, err := netip.ParseAddr(host)
	return (err == nil && address.IsLoopback()) || filepath.IsAbs(host) && filepath.Clean(host) == host
}

func (owner *pgOwner) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = owner.connection.Close(ctx)
}

func (owner *pgOwner) query(ctx context.Context, target any, sql string, args ...any) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	tx, err := owner.connection.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return errRestoreBlocked
	}
	defer func() {
		rollback, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = tx.Rollback(rollback)
	}()
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE planext4u_media_owner; SET LOCAL lock_timeout='3s'; SET LOCAL statement_timeout='15s'`); err != nil {
		return errRestoreBlocked
	}
	if err := tx.QueryRow(ctx, sql, args...).Scan(target); err != nil || tx.Commit(ctx) != nil {
		return errRestoreBlocked
	}
	return nil
}

func (owner *pgOwner) Begin(ctx context.Context, plan restorePlan) (string, error) {
	pin := plan.pin
	var state string
	err := owner.query(ctx, &state, `SELECT media.begin_bound_delivery_signature_restore($1::uuid,$2,$3::uuid,$4,
		$5::uuid,$6,$7::bigint,$8,$9,$10::jsonb,$11::uuid)`,
		pin.Scope.TenantID, pin.Scope.Country, pin.Scope.NamespaceID, pin.Scope.NamespaceSHA256,
		pin.JournalID, pin.JournalSHA256, int64(pin.Checkpoint.Generation), pin.Checkpoint.SHA256, plan.inventory, plan.manifest, pin.RestoreID)
	return state, err
}

func (owner *pgOwner) Reapply(ctx context.Context, plan restorePlan, asset string, proof *providerObservation) (string, error) {
	pin := plan.pin
	var hash, at any
	if proof != nil {
		hash, at = proof.SHA256, proof.ObservedAt
	}
	var state string
	err := owner.query(ctx, &state, `SELECT media.reapply_bound_delivery_signature_restore_asset($1::uuid,$2,$3::uuid,$4,
		$5::uuid,$6::uuid,$7::text,$8::timestamptz)`,
		pin.Scope.TenantID, pin.Scope.Country, pin.Scope.NamespaceID, pin.Checkpoint.SHA256, pin.RestoreID, asset, hash, at)
	return state, err
}

func (owner *pgOwner) Finish(ctx context.Context, plan restorePlan) (string, error) {
	pin := plan.pin
	var state string
	err := owner.query(ctx, &state, `SELECT media.finish_bound_delivery_signature_restore($1::uuid,$2,$3::uuid,$4,$5::uuid)`,
		pin.Scope.TenantID, pin.Scope.Country, pin.Scope.NamespaceID, pin.Checkpoint.SHA256, pin.RestoreID)
	return state, err
}

func (owner *pgOwner) Ready(ctx context.Context, plan restorePlan) (bool, error) {
	var ready bool
	err := owner.query(ctx, &ready, restoreCheckpointReadySQL, restoreCheckpointArgs(plan.pin, plan.inventory)...)
	return ready, err
}

const restoreCheckpointReadySQL = `SELECT media.bound_delivery_signature_restore_checkpoint_ready($1::uuid,$2,$3::uuid,$4,
		$5::uuid,$6,$7::bigint,$8,$9,$10::uuid)`

func restoreCheckpointArgs(pin restorePin, inventory string) []any {
	return []any{pin.Scope.TenantID, pin.Scope.Country, pin.Scope.NamespaceID, pin.Scope.NamespaceSHA256,
		pin.JournalID, pin.JournalSHA256, int64(pin.Checkpoint.Generation), pin.Checkpoint.SHA256, inventory, pin.RestoreID}
}
