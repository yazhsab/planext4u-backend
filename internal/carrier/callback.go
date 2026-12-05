package carrier

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

const maxCallbackBytes = 4096

const (
	StageCustodyAccepted = "CUSTODY_ACCEPTED"
	StageInTransit       = "IN_TRANSIT"
	StageDelivered       = "DELIVERED"
	StageException       = "EXCEPTION"
)

// Event is the canonical bridge payload. Delivery proof is an opaque reference
// plus the authenticated exact SHA-256, never the underlying private document.
// Each consignment begins at sequence 1 and publishes its contiguous lifecycle.
type Event struct {
	BindingID            string `json:"binding_id"`
	ConsignmentReference string `json:"consignment_reference"`
	EventID              string `json:"event_id"`
	Sequence             int64  `json:"sequence"`
	Stage                string `json:"stage"`
	OccurredAt           string `json:"occurred_at"`
	ProofReference       string `json:"proof_reference,omitempty"`
	ProofSHA256          string `json:"proof_sha256,omitempty"`
}

type SignedCallback struct {
	AuthorityID  string
	GenerationID string
	IssuedAt     string
	Signature    string
	Body         []byte
}

// SignCallback returns the lowercase HMAC-SHA256 of the domain, configured
// authority and generation, UTC issue timestamp, and exact canonical raw body.
// An authorized bridge may re-sign the same raw event with a fresh issue time.
func SignCallback(key []byte, authorityID, generationID, issuedAt string, body []byte) string {
	sig := hmac.New(sha256.New, key)
	_, _ = sig.Write([]byte("p4u-carrier-callback-v1\n" + authorityID + "\n" + generationID + "\n" + issuedAt + "\n"))
	_, _ = sig.Write(body)
	return hex.EncodeToString(sig.Sum(nil))
}

func (s *Service) ApplyCallback(ctx context.Context, callback SignedCallback) (Status, error) {
	if !s.enabled {
		return Status{}, ErrDisabled
	}
	account := s.authorities[authorityKey{callback.AuthorityID, callback.GenerationID}]
	now := s.now().UTC().Truncate(time.Microsecond)
	event, occurredAt, issuedAt, err := authenticateCallback(account, callback, now)
	if err != nil {
		return Status{}, err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return Status{}, databaseError(err)
	}
	defer tx.Rollback(ctx)
	binding, err := readBinding(tx.QueryRow(ctx, bindingFields+` WHERE id=$1 AND authority_id=$2 AND generation_id=$3
		AND tenant_id=$4 AND country=$5 AND consignment_reference=$6`, event.BindingID, callback.AuthorityID,
		callback.GenerationID, account.TenantID, account.Country, event.ConsignmentReference))
	if err != nil {
		return Status{}, databaseError(err)
	}
	if err = tryLock(ctx, tx, "carrier-product-event:"+binding.id); err != nil {
		return Status{}, err
	}
	bodyDigest := sha256.Sum256(callback.Body)
	fingerprint := hex.EncodeToString(bodyDigest[:])
	var priorBinding, priorFingerprint, priorStage string
	var observed time.Time
	err = tx.QueryRow(ctx, `SELECT binding_id::text,body_sha256,stage,observed_at FROM fulfillment.carrier_product_events
		WHERE authority_id=$1 AND generation_id=$2 AND event_id=$3`, callback.AuthorityID, callback.GenerationID, event.EventID).
		Scan(&priorBinding, &priorFingerprint, &priorStage, &observed)
	if err == nil {
		if priorBinding != binding.id || priorFingerprint != fingerprint {
			return Status{}, ErrConflict
		}
		return observedStatus(binding.id, priorStage, observed, true), nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Status{}, databaseError(err)
	}
	const insert = `INSERT INTO fulfillment.carrier_product_events (binding_id,authority_id,generation_id,event_id,sequence,stage,
		occurred_at,issued_at,observed_at,body_sha256,proof_reference,proof_sha256)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,NULLIF($11,''),NULLIF($12,''))`
	if _, err = tx.Exec(ctx, insert, binding.id, callback.AuthorityID, callback.GenerationID, event.EventID, event.Sequence,
		event.Stage, occurredAt, issuedAt, now, fingerprint, event.ProofReference, event.ProofSHA256); err != nil {
		return Status{}, databaseError(err)
	}
	if err = tx.Commit(ctx); err != nil {
		return Status{}, databaseError(err)
	}
	return observedStatus(binding.id, event.Stage, now, false), nil
}

func authenticateCallback(account Authority, callback SignedCallback, now time.Time) (Event, time.Time, time.Time, error) {
	if len(callback.Body) == 0 || len(callback.Body) > maxCallbackBytes {
		return Event{}, time.Time{}, time.Time{}, ErrInvalid
	}
	issuedAt, validIssue := canonicalTime(callback.IssuedAt)
	if account.ID == "" || !validIssue || issuedAt.Before(now.Add(-5*time.Minute)) || issuedAt.After(now.Add(30*time.Second)) ||
		!digestPattern.MatchString(callback.Signature) || !hmac.Equal([]byte(callback.Signature),
		[]byte(SignCallback(account.SigningKey, callback.AuthorityID, callback.GenerationID, callback.IssuedAt, callback.Body))) {
		return Event{}, time.Time{}, time.Time{}, ErrUnauthorized
	}
	event, occurredAt, valid := parseEvent(callback.Body)
	if !valid || occurredAt.After(issuedAt) {
		return Event{}, time.Time{}, time.Time{}, ErrInvalid
	}
	return event, occurredAt, issuedAt, nil
}

func parseEvent(body []byte) (Event, time.Time, bool) {
	var event Event
	if json.Unmarshal(body, &event) != nil {
		return Event{}, time.Time{}, false
	}
	canonical, err := json.Marshal(event)
	occurredAt, validTime := canonicalTime(event.OccurredAt)
	if err != nil || !bytes.Equal(body, canonical) || !validTime || !validUUID(event.BindingID) ||
		!referencePattern.MatchString(event.ConsignmentReference) || !referencePattern.MatchString(event.EventID) ||
		event.Sequence < 1 || event.Sequence > maxExactInteger {
		return Event{}, time.Time{}, false
	}
	switch event.Stage {
	case StageDelivered:
		if !referencePattern.MatchString(event.ProofReference) || !digestPattern.MatchString(event.ProofSHA256) {
			return Event{}, time.Time{}, false
		}
	case StageCustodyAccepted, StageInTransit, StageException:
		if event.ProofReference != "" || event.ProofSHA256 != "" {
			return Event{}, time.Time{}, false
		}
	default:
		return Event{}, time.Time{}, false
	}
	return event, occurredAt, true
}

func canonicalTime(value string) (time.Time, bool) {
	if len(value) < len("2006-01-02T15:04:05Z") || len(value) > len("2006-01-02T15:04:05.123456Z") {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	return parsed.UTC(), err == nil && parsed.Year() >= 1 && parsed.UTC().Format(time.RFC3339Nano) == value
}

func observedStatus(binding, stage string, observed time.Time, replayed bool) Status {
	state := StateException
	switch stage {
	case StageCustodyAccepted:
		state = StateInCustody
	case StageInTransit:
		state = StateInTransit
	case StageDelivered:
		state = StateAwaitingOrderingAck
	}
	return Status{BindingID: binding, State: state, UpdatedAt: observed.UTC(), Replayed: replayed}
}
