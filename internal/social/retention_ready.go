package social

import (
	"context"
	"errors"
	"fmt"
)

// These checks exercise the cleanup reader and its exact existing write grants.
// Cleanup never needs ciphertext UPDATE or any decryption key.
func (s *PostgresService) CallRetentionReady(ctx context.Context) error {
	return s.retentionReady(ctx, []string{
		`SELECT id,expires_at FROM social.call_relay_messages LIMIT 0`,
		`SELECT id,expires_at,relay_receipts FROM social.call_sessions LIMIT 0`,
	}, `SELECT has_table_privilege(current_user,'social.call_relay_messages','DELETE') AND has_column_privilege(current_user,'social.call_sessions','relay_receipts','UPDATE')`)
}

func (s *PostgresService) CreatorRetentionReady(ctx context.Context) error {
	return s.retentionReady(ctx, []string{
		`SELECT id,tenant_id,country,retain_until FROM social.verified_interaction_events LIMIT 0`,
		`SELECT id,tenant_id,country,retain_until FROM social.qualified_view_sessions LIMIT 0`,
		`SELECT id,tenant_id,country,requester_device_retain_until,requester_device_ciphertext FROM social.follows LIMIT 0`,
		`SELECT id,tenant_id,country,retain_until,device_ciphertext FROM social.creator_reward_enrollments LIMIT 0`,
		`SELECT enrollment_id,state FROM social.creator_reward_claims LIMIT 0`,
	}, `SELECT has_table_privilege(current_user,'social.verified_interaction_events','DELETE') AND has_table_privilege(current_user,'social.qualified_view_sessions','DELETE')
 AND has_column_privilege(current_user,'social.follows','requester_device_hash','UPDATE') AND has_column_privilege(current_user,'social.follows','requester_device_ciphertext','UPDATE') AND has_column_privilege(current_user,'social.follows','requester_device_key_id','UPDATE') AND has_column_privilege(current_user,'social.follows','requester_device_verified','UPDATE') AND has_column_privilege(current_user,'social.follows','requester_session_id','UPDATE')
 AND has_column_privilege(current_user,'social.creator_reward_enrollments','device_ciphertext','UPDATE') AND has_column_privilege(current_user,'social.creator_reward_enrollments','device_hash','UPDATE') AND has_column_privilege(current_user,'social.creator_reward_enrollments','key_id','UPDATE')`)
}

func (s *PostgresService) retentionReady(ctx context.Context, readers []string, grants string) error {
	if ctx == nil {
		return ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, socialOperationTimeout)
	defer cancel()
	for _, query := range readers {
		rows, err := s.pool.Query(ctx, query)
		if err != nil {
			return fmt.Errorf("social retention authority: %w", err)
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return fmt.Errorf("social retention authority: %w", err)
		}
	}
	var writable bool
	if err := s.pool.QueryRow(ctx, grants).Scan(&writable); err != nil {
		return fmt.Errorf("social retention authority: %w", err)
	}
	if !writable {
		return errors.New("social retention authority unavailable")
	}
	return nil
}
