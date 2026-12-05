package notification

import (
	"context"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ConfigurePostgresContactability checks authority eagerly, before any caller
// can start its listener or delivery worker. OFF is allowed only before18.
func ConfigurePostgresContactability(ctx context.Context, base *pgxpool.Config, s *Service, enabled bool) (func(context.Context) error, func(), error) {
	if base == nil || s == nil {
		return nil, nil, ErrInvalidRequest
	}
	c := base.Copy()
	c.MaxConns = 2
	c.MinConns = 0
	before := c.AfterConnect
	c.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		if before != nil {
			if err := before(ctx, conn); err != nil {
				return err
			}
		}
		_, err := conn.Exec(ctx, "SET ROLE planext4u_notification_runtime")
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, c)
	if err != nil {
		return nil, nil, err
	}
	guard, err := NewPostgresContactabilityGuard(pool)
	if err != nil {
		pool.Close()
		return nil, nil, err
	}
	ready := guard.Ready
	if !enabled {
		ready = guard.LegacyReady
	}
	err = ready(ctx)
	if err != nil {
		pool.Close()
		return nil, nil, err
	}
	if enabled {
		s.SetContactabilityGuard(guard)
	}
	return ready, pool.Close, nil
}
