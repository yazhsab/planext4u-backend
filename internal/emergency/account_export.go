package emergency

import (
	"context"
	"encoding/json"
	"github.com/jackc/pgx/v5"
	ae "github.com/yazhsab/planext4u-backend/internal/accountexport"
	"unicode/utf8"
)

func (s *PostgresService) AccountExportReady(ctx context.Context) error {
	if s == nil || s.aead == nil {
		return ae.ErrUnavailable
	}
	for _, q := range []string{`SELECT id,tenant_id,country,requester_identity_id,encrypted_location FROM emergency.requests LIMIT 0`, `SELECT id,request_id,tenant_id,country,body_ciphertext FROM emergency.communications LIMIT 0`} {
		rows, err := s.pool.Query(ctx, q)
		if err != nil {
			return err
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return err
		}
	}
	return nil
}

// ExportRequestLocations returns the requesting owner's retained location,
// never a responder location or the location of a request they merely handled.
func (s *PostgresService) ExportRequestLocations(ctx context.Context, tx pgx.Tx, a ae.Actor, records []json.RawMessage) ([]json.RawMessage, error) {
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
		if err := tx.QueryRow(ctx, `SELECT encrypted_location FROM emergency.requests WHERE id::text=$1 AND tenant_id::text=$2 AND country=$3 AND requester_identity_id::text=$4`, id, a.TenantID, a.Country, a.SubjectID).Scan(&encrypted); err != nil {
			return nil, err
		}
		if len(encrypted) > 0 {
			plain, err := s.decrypt(encrypted, id+":location")
			if err != nil {
				return nil, err
			}
			var location Location
			if err = json.Unmarshal(plain, &location); err != nil {
				return nil, err
			}
			for name, value := range map[string]any{"location_latitude": location.Latitude, "location_longitude": location.Longitude, "location_accuracy_m": location.AccuracyM} {
				record[name], err = json.Marshal(value)
				if err != nil {
					return nil, err
				}
			}
		}
		value, err := json.Marshal(record)
		if err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	return out, nil
}
func (s *PostgresService) ExportMessages(ctx context.Context, tx pgx.Tx, a ae.Actor, records []json.RawMessage) ([]json.RawMessage, error) {
	if s == nil || s.aead == nil {
		return nil, ae.ErrUnavailable
	}
	out := make([]json.RawMessage, 0, len(records))
	for _, raw := range records {
		var record map[string]json.RawMessage
		if err := json.Unmarshal(raw, &record); err != nil {
			return nil, err
		}
		var id, requestID string
		if err := json.Unmarshal(record["id"], &id); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(record["request_id"], &requestID); err != nil {
			return nil, err
		}
		var encrypted []byte
		if err := tx.QueryRow(ctx, `SELECT m.body_ciphertext FROM emergency.communications m JOIN emergency.requests r ON r.id=m.request_id AND r.tenant_id=m.tenant_id AND r.country=m.country WHERE m.id::text=$1 AND m.request_id::text=$2 AND r.tenant_id::text=$3 AND r.country=$4 AND r.requester_identity_id::text=$5`, id, requestID, a.TenantID, a.Country, a.SubjectID).Scan(&encrypted); err != nil {
			return nil, err
		}
		plain, err := s.decrypt(encrypted, requestID+":message:"+id)
		if err != nil {
			return nil, err
		}
		if !utf8.Valid(plain) {
			return nil, ae.ErrUnavailable
		}
		record["body"], err = json.Marshal(string(plain))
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
