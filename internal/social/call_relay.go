package social

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var ErrCallRelayUnavailable = errors.New("secure call relay unavailable")

type callRelayCipher struct {
	aead cipher.AEAD
	key  [32]byte
}
type RelayedCallSignal struct {
	ID        string    `json:"id"`
	Sequence  int64     `json:"sequence"`
	SenderID  string    `json:"sender_id"`
	Type      string    `json:"type"`
	Payload   string    `json:"payload"`
	CreatedAt time.Time `json:"created_at"`
}
type CallSignalPage struct {
	Items      []RelayedCallSignal `json:"items"`
	NextCursor string              `json:"next_cursor"`
}

func (service *PostgresService) SetCallRelayKey(key []byte) error {
	if len(key) != 32 {
		return ErrInvalidRequest
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return ErrInvalidRequest
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return ErrInvalidRequest
	}
	service.callRelay = &callRelayCipher{aead: aead, key: sha256.Sum256(append([]byte("social-call-relay-digests:"), key...))}
	return nil
}
func (relay *callRelayCipher) digest(value string) string {
	mac := hmac.New(sha256.New, relay.key[:])
	_, _ = io.WriteString(mac, value)
	return hex.EncodeToString(mac.Sum(nil))
}
func relayAAD(actor Actor, callID, sender, kind string, sequence int64) []byte {
	return []byte(fmt.Sprintf("%s:%s:%s:%s:%s:%d", actor.TenantID, actor.Country, callID, sender, kind, sequence))
}
func (relay *callRelayCipher) seal(payload string, aad []byte) ([]byte, error) {
	nonce := make([]byte, relay.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, ErrCallRelayUnavailable
	}
	return relay.aead.Seal(nonce, nonce, []byte(payload), aad), nil
}
func (relay *callRelayCipher) open(ciphertext, aad []byte) (string, error) {
	size := relay.aead.NonceSize()
	if len(ciphertext) < size {
		return "", ErrCallRelayUnavailable
	}
	plain, err := relay.aead.Open(nil, ciphertext[:size], ciphertext[size:], aad)
	if err != nil {
		return "", ErrCallRelayUnavailable
	}
	return string(plain), nil
}

type callRelayQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func authorizeCallConversation(ctx context.Context, query callRelayQuerier, actor Actor, id string) ([]string, error) {
	var participants []string
	err := query.QueryRow(ctx, `SELECT c.participant_ids::text[] FROM social.conversations c WHERE c.id=$1 AND c.tenant_id=$2 AND c.country=$3 AND c.status='ACCEPTED' AND cardinality(c.participant_ids)=2 AND $4::uuid=ANY(c.participant_ids) AND NOT EXISTS (SELECT 1 FROM social.relationship_controls r WHERE r.tenant_id=c.tenant_id AND r.country=c.country AND r.control='BLOCK' AND r.actor_identity_id=ANY(c.participant_ids) AND r.target_identity_id=ANY(c.participant_ids))`, id, actor.TenantID, actor.Country, actor.Subject).Scan(&participants)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return participants, err
}
func (service *PostgresService) callForRelay(ctx context.Context, query callRelayQuerier, actor Actor, id string, lock bool) (CallSession, error) {
	value, err := loadSocialCall(ctx, query, actor, id, lock)
	if errors.Is(err, pgx.ErrNoRows) {
		return CallSession{}, ErrNotFound
	}
	if err != nil {
		return CallSession{}, err
	}
	if !service.Now().Before(value.ExpiresAt) {
		return CallSession{}, ErrNotFound
	}
	if _, err := authorizeCallConversation(ctx, query, actor, value.ConversationID); err != nil {
		return CallSession{}, err
	}
	return value, nil
}
func (service *PostgresService) SignalCallWithKey(actor Actor, id, key string, request SignalRequest) (CallSession, error) {
	if service.callRelay == nil {
		return CallSession{}, ErrCallRelayUnavailable
	}
	kind, payload := strings.ToUpper(strings.TrimSpace(request.Type)), request.Payload
	if !postgresSocialActor(actor) || !validCustomer(actor) || !socialUUID(id) || !validKey(key) || !map[string]bool{"OFFER": true, "ANSWER": true, "ICE": true, "END": true}[kind] || len(payload) > 16*1024 || strings.ContainsRune(payload, '\x00') || (kind != "END" && strings.TrimSpace(payload) == "") || (kind == "END" && payload != "") {
		return CallSession{}, ErrInvalidRequest
	}
	ctx, cancel := socialContext()
	defer cancel()
	tx, err := service.pool.Begin(ctx)
	if err != nil {
		return CallSession{}, err
	}
	defer tx.Rollback(ctx)
	value, err := service.callForRelay(ctx, tx, actor, id, true)
	if err != nil {
		return CallSession{}, err
	}
	command := service.callRelay.digest("key:" + actor.Subject + ":" + id + ":" + key)
	fingerprint := service.callRelay.digest("payload:" + actor.Subject + ":" + kind + ":" + payload)
	var previous *string
	err = tx.QueryRow(ctx, `SELECT relay_receipts->>$2 FROM social.call_sessions WHERE id=$1`, id, command).Scan(&previous)
	if err == nil && previous != nil {
		if *previous != fingerprint {
			return CallSession{}, ErrIdempotencyConflict
		}
		return value, nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return CallSession{}, err
	}
	if value.Status == "ENDED" && kind == "END" {
		return value, nil
	}
	if value.Status == "ENDED" {
		return CallSession{}, ErrConflict
	}
	// Always reserve the final frame for either participant to hang up.
	if kind != "END" && value.SignalCount >= 255 {
		return CallSession{}, ErrConflict
	}
	if kind == "END" && value.SignalCount >= 256 {
		// Defensive cleanup for a session produced by an older full-budget
		// runtime. Termination cannot be denied by candidate exhaustion.
		if _, err := tx.Exec(ctx, `UPDATE social.call_sessions SET status='ENDED' WHERE id=$1`, id); err != nil {
			return CallSession{}, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM social.call_relay_messages WHERE call_id=$1`, id); err != nil {
			return CallSession{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return CallSession{}, err
		}
		value.Status = "ENDED"
		return value, nil
	}
	var receipts int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM social.call_sessions c,jsonb_object_keys(c.relay_receipts) k WHERE c.id=$1`, id).Scan(&receipts); err != nil {
		return CallSession{}, err
	}
	if kind != "END" && receipts >= 512 {
		return CallSession{}, ErrConflict
	}
	var offered, answered bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM social.call_relay_messages WHERE call_id=$1 AND signal_type='OFFER'),EXISTS(SELECT 1 FROM social.call_relay_messages WHERE call_id=$1 AND signal_type='ANSWER')`, id).Scan(&offered, &answered); err != nil {
		return CallSession{}, err
	}
	// State survives short-TTL payload purging; expired ciphertext must not
	// permit another OFFER or ANSWER within the same signaling session.
	offered = offered || value.SignalCount > 0
	answered = answered || value.Status == "ANSWERED"
	switch kind {
	case "OFFER":
		if actor.Subject != value.InitiatorID {
			return CallSession{}, ErrForbidden
		}
		if offered || value.Status != "RINGING" {
			return CallSession{}, ErrConflict
		}
	case "ANSWER":
		if actor.Subject == value.InitiatorID {
			return CallSession{}, ErrForbidden
		}
		if !offered || answered || value.Status != "RINGING" {
			return CallSession{}, ErrConflict
		}
	case "ICE":
		if !offered {
			return CallSession{}, ErrConflict
		}
	}
	// Identical ICE candidates and terminal actions do not create duplicate frames.
	var duplicate bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM social.call_sessions c,jsonb_each_text(c.relay_receipts) r WHERE c.id=$1 AND r.value=$2)`, id, fingerprint).Scan(&duplicate); err != nil {
		return CallSession{}, err
	}
	if duplicate {
		if _, err := tx.Exec(ctx, `UPDATE social.call_sessions SET relay_receipts=relay_receipts||jsonb_build_object($2::text,$3::text) WHERE id=$1`, id, command, fingerprint); err != nil {
			return CallSession{}, err
		}
		if err := tx.Commit(ctx); err != nil {
			return CallSession{}, err
		}
		return value, nil
	}
	now := service.Now()
	sequence := int64(value.SignalCount + 1)
	ciphertext, err := service.callRelay.seal(payload, relayAAD(actor, id, actor.Subject, kind, sequence))
	if err != nil {
		return CallSession{}, err
	}
	expiry := now.Add(2 * time.Minute)
	if value.ExpiresAt.Before(expiry) {
		expiry = value.ExpiresAt
	}
	_, err = tx.Exec(ctx, `INSERT INTO social.call_relay_messages (id,tenant_id,country,call_id,sequence,sender_identity_id,signal_type,ciphertext,payload_fingerprint,command_digest,created_at,expires_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, uuid.NewString(), actor.TenantID, actor.Country, id, sequence, actor.Subject, kind, ciphertext, fingerprint, command, now, expiry)
	if err != nil {
		return CallSession{}, err
	}
	status := value.Status
	if kind == "ANSWER" {
		status = "ANSWERED"
	}
	if kind == "END" {
		status = "ENDED"
	}
	if err = tx.QueryRow(ctx, `UPDATE social.call_sessions SET signal_count=signal_count+1,status=$2,relay_receipts=relay_receipts||jsonb_build_object($3::text,$4::text) WHERE id=$1 RETURNING signal_count,status`, id, status, command, fingerprint).Scan(&value.SignalCount, &value.Status); err != nil {
		return CallSession{}, err
	}
	if kind == "END" {
		if _, err = tx.Exec(ctx, `DELETE FROM social.call_relay_messages WHERE call_id=$1 AND signal_type<>'END'`, id); err != nil {
			return CallSession{}, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return CallSession{}, mapSocialError(err)
	}
	return value, nil
}
func (service *PostgresService) Call(actor Actor, id string) (CallSession, error) {
	if service.callRelay == nil {
		return CallSession{}, ErrCallRelayUnavailable
	}
	if !postgresSocialActor(actor) || !validCustomer(actor) || !socialUUID(id) {
		return CallSession{}, ErrInvalidRequest
	}
	ctx, cancel := socialContext()
	defer cancel()
	return service.callForRelay(ctx, service.pool, actor, id, false)
}

type IncomingCallPage struct {
	Items            []CallSession `json:"items"`
	CallingAvailable bool          `json:"calling_available"`
}

func (service *PostgresService) IncomingCalls(actor Actor) (IncomingCallPage, error) {
	if !postgresSocialActor(actor) || !validCustomer(actor) {
		return IncomingCallPage{}, ErrForbidden
	}
	page := IncomingCallPage{Items: []CallSession{}}
	if service.callRelay == nil || service.callICE == nil {
		return page, nil
	}
	page.CallingAvailable = true
	ctx, cancel := socialContext()
	defer cancel()
	rows, err := service.pool.Query(ctx, socialCallSelect+` WHERE c.tenant_id=$1 AND c.country=$2 AND c.initiator_identity_id<>$3 AND c.status IN ('RINGING','ANSWERED') AND c.expires_at>$4 AND v.tenant_id=c.tenant_id AND v.country=c.country AND v.status='ACCEPTED' AND cardinality(v.participant_ids)=2 AND v.participant_ids @> ARRAY[$3::uuid] AND NOT EXISTS(SELECT 1 FROM social.relationship_controls r WHERE r.tenant_id=c.tenant_id AND r.country=c.country AND r.control='BLOCK' AND r.actor_identity_id=ANY(v.participant_ids) AND r.target_identity_id=ANY(v.participant_ids)) ORDER BY c.created_at DESC,c.id LIMIT 50`, actor.TenantID, actor.Country, actor.Subject, service.Now())
	if err != nil {
		return IncomingCallPage{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var value CallSession
		if err = rows.Scan(&value.ID, &value.ConversationID, &value.InitiatorID, &value.Kind, &value.Status, &value.SignalCount, &value.ExpiresAt, &value.CreatedAt, &value.tenantID, &value.country); err != nil {
			return IncomingCallPage{}, err
		}
		page.Items = append(page.Items, value)
	}
	return page, rows.Err()
}
func (service *PostgresService) CallSignals(actor Actor, id, after string) (CallSignalPage, error) {
	if service.callRelay == nil {
		return CallSignalPage{}, ErrCallRelayUnavailable
	}
	if !postgresSocialActor(actor) || !validCustomer(actor) || !socialUUID(id) {
		return CallSignalPage{}, ErrInvalidRequest
	}
	if after == "" {
		after = "0"
	}
	cursor, err := strconv.ParseInt(after, 10, 64)
	if err != nil || cursor < 0 || cursor > 256 {
		return CallSignalPage{}, ErrInvalidRequest
	}
	ctx, cancel := socialContext()
	defer cancel()
	// Recheck authorization and hold a shared call-row lock through decrypt/read;
	// mutations use the same row lock so END cannot race delivery of old frames.
	tx, err := service.pool.Begin(ctx)
	if err != nil {
		return CallSignalPage{}, err
	}
	defer tx.Rollback(ctx)
	if _, err = service.callForRelay(ctx, tx, actor, id, true); err != nil {
		return CallSignalPage{}, err
	}
	rows, err := tx.Query(ctx, `SELECT id::text,sequence,sender_identity_id::text,signal_type,ciphertext,created_at FROM social.call_relay_messages WHERE call_id=$1 AND tenant_id=$2 AND country=$3 AND sender_identity_id<>$4 AND sequence>$5 AND expires_at>$6 ORDER BY sequence LIMIT 50`, id, actor.TenantID, actor.Country, actor.Subject, cursor, service.Now())
	if err != nil {
		return CallSignalPage{}, err
	}
	page := CallSignalPage{Items: []RelayedCallSignal{}, NextCursor: after}
	pageBytes := 0
	for rows.Next() {
		var signal RelayedCallSignal
		var ciphertext []byte
		if err = rows.Scan(&signal.ID, &signal.Sequence, &signal.SenderID, &signal.Type, &ciphertext, &signal.CreatedAt); err != nil {
			rows.Close()
			return CallSignalPage{}, err
		}
		signal.Payload, err = service.callRelay.open(ciphertext, relayAAD(actor, id, signal.SenderID, signal.Type, signal.Sequence))
		if err != nil {
			rows.Close()
			return CallSignalPage{}, err
		}
		wire, err := json.Marshal(signal)
		if err != nil {
			rows.Close()
			return CallSignalPage{}, ErrCallRelayUnavailable
		}
		if pageBytes+len(wire) > 256*1024 {
			break
		}
		pageBytes += len(wire)
		page.Items = append(page.Items, signal)
		page.NextCursor = strconv.FormatInt(signal.Sequence, 10)
	}
	rows.Close()
	if rows.Err() != nil {
		return CallSignalPage{}, rows.Err()
	}
	if err = tx.Commit(ctx); err != nil {
		return CallSignalPage{}, err
	}
	return page, nil
}

// PurgeCallRelay needs SELECT+DELETE on ciphertext, never UPDATE. A source
// transaction and nonblocking worker lock make both bounded cleanup steps atomic.
func (service *PostgresService) PurgeCallRelay(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 1000 {
		return 0, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, socialOperationTimeout)
	defer cancel()
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	var acquired bool
	if err = tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('social-call-relay-retention-v1',0))`).Scan(&acquired); err != nil {
		return 0, err
	}
	if !acquired {
		return 0, nil
	}
	now := service.Now()
	result, err := tx.Exec(ctx, `WITH expired AS(SELECT id FROM social.call_relay_messages WHERE expires_at<=$1 ORDER BY expires_at,id LIMIT $2)DELETE FROM social.call_relay_messages m USING expired e WHERE m.id=e.id`, now, limit)
	if err != nil {
		return 0, err
	}
	if _, err = tx.Exec(ctx, `WITH expired AS(SELECT id FROM social.call_sessions WHERE expires_at<=$1 AND relay_receipts<>'{}'::jsonb ORDER BY expires_at,id LIMIT $2)UPDATE social.call_sessions s SET relay_receipts='{}' FROM expired e WHERE s.id=e.id`, now, limit); err != nil {
		return 0, err
	}
	if err = tx.Commit(ctx); err != nil {
		return 0, err
	}
	return int(result.RowsAffected()), nil
}
