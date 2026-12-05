package localverticals

import (
	"context"
	"encoding/json"
	"github.com/jackc/pgx/v5"
	ae "github.com/yazhsab/planext4u-backend/internal/accountexport"
	"unicode/utf8"
)

// AccountExportReady checks only the owner-held contact cipher. It does not
// create a profile, verify a bank, or decrypt another account's content.
func (s *PostgresService) AccountExportReady(ctx context.Context) error {
	if s == nil || s.aead == nil {
		return ae.ErrUnavailable
	}
	rows, err := s.pool.Query(ctx, `SELECT id,tenant_id,country,owner_identity_id,encrypted_contact FROM local_verticals.classified_listings LIMIT 0`)
	if err != nil {
		return err
	}
	rows.Close()
	return rows.Err()
}
func (s *PostgresService) ExportClassifiedContacts(ctx context.Context, tx pgx.Tx, a ae.Actor, records []json.RawMessage) ([]json.RawMessage, error) {
	if s == nil || s.aead == nil {
		return nil, ae.ErrUnavailable
	}
	out := make([]json.RawMessage, 0, len(records))
	for _, raw := range records {
		var record map[string]json.RawMessage
		if err := json.Unmarshal(raw, &record); err != nil {
			return nil, err
		}
		var id string
		if err := json.Unmarshal(record["id"], &id); err != nil {
			return nil, err
		}
		var encrypted []byte
		if err := tx.QueryRow(ctx, `SELECT encrypted_contact FROM local_verticals.classified_listings WHERE id::text=$1 AND tenant_id::text=$2 AND country=$3 AND owner_identity_id::text=$4`, id, a.TenantID, a.Country, a.SubjectID).Scan(&encrypted); err != nil {
			return nil, err
		}
		plain, err := s.decryptContact(encrypted, id)
		if err != nil {
			return nil, err
		}
		if !utf8.Valid(plain) {
			return nil, ae.ErrUnavailable
		}
		record["contact"], err = json.Marshal(string(plain))
		if err != nil {
			return nil, err
		}
		value, err := json.Marshal(record)
		if err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	return out, nil
}
