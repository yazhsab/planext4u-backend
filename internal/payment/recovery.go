package payment

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"strings"
	"time"
)

var ErrRecoveryUnavailable = errors.New("payment recovery discovery unavailable")

const recoveryCursorTTL = 15 * time.Minute
const recoveryTerminalWindow = 7 * 24 * time.Hour
const recoveryOperationTimeout = 3 * time.Second

type RecoveryStatus string

const (
	// A checkout outcome only. The associated COD ledger may still be awaiting cash.
	RecoveryCODOrderConfirmed RecoveryStatus = "COD_ORDER_CONFIRMED"
	RecoveryInitializing      RecoveryStatus = "INITIALIZING"
	RecoveryRefunding         RecoveryStatus = "REFUNDING"
	RecoveryUnknown           RecoveryStatus = "UNKNOWN"
)

// Recovery state is conservative operation authority, not a cached provider
// row hint. An unresolved operation always wins over its old terminal row.
func recoveryStatus(status Status, operation string) RecoveryStatus {
	switch operation {
	case "INITIALIZING":
		return RecoveryInitializing
	case "REFUNDING":
		return RecoveryRefunding
	case "READY":
	default:
		return RecoveryUnknown
	}
	switch status {
	case StatusProviderOrderCreated, StatusAuthorisationPending, StatusAuthorised, StatusCaptured, StatusReconciled, StatusFailedRetryable, StatusFailedFinal, StatusSignatureInvalid, StatusRefundRequested, StatusRefundSubmitted, StatusRefunded, StatusRefundFailed, StatusCancelled:
		return RecoveryStatus(status)
	}
	return RecoveryUnknown
}

type RecoveryEntry struct {
	PaymentID string         `json:"payment_id"`
	Status    RecoveryStatus `json:"status"`
	CreatedAt time.Time      `json:"created_at"`
}
type RecoveryPage struct {
	Items         []RecoveryEntry `json:"items"`
	NextCursor    string          `json:"next_cursor,omitempty"`
	AsOf          time.Time       `json:"as_of"`
	TerminalSince time.Time       `json:"terminal_since"`
}
type RecoveryRequest struct {
	Cursor string
	Limit  int
}
type RecoveryReader interface {
	ListRecovery(context.Context, Scope, RecoveryRequest) (RecoveryPage, error)
}
type recoveryCursorCodec struct{ aead cipher.AEAD }
type recoveryPosition struct {
	Version     int       `json:"v"`
	AsOf        time.Time `json:"as_of"`
	LastCreated time.Time `json:"last_created"`
	LastID      string    `json:"last_id"`
	ExpiresAt   time.Time `json:"expires_at"`
}

func newRecoveryCursorCodec(key []byte) (*recoveryCursorCodec, error) {
	if len(key) != 32 {
		return nil, ErrInvalidRequest
	}
	sum := sha256.Sum256(append([]byte("p4u-payment-recovery-cursor-v1\x00"), key...))
	block, e := aes.NewCipher(sum[:])
	if e != nil {
		return nil, e
	}
	aead, e := cipher.NewGCM(block)
	if e != nil {
		return nil, e
	}
	return &recoveryCursorCodec{aead: aead}, nil
}

// SetRecoveryCursorKey is startup-only. It is independent of provider secrets,
// and changing the key invalidates existing cursors rather than broadening scope.
func (s *Service) SetRecoveryCursorKey(key []byte) error {
	c, e := newRecoveryCursorCodec(key)
	if e == nil {
		s.recoveryCursor = c
	}
	return e
}
func (s *PostgresService) SetRecoveryCursorKey(key []byte) error {
	c, e := newRecoveryCursorCodec(key)
	if e == nil {
		s.recoveryCursor = c
	}
	return e
}
func recoveryAAD(scope Scope) []byte {
	return []byte("p4u-payment-recovery-page-v1\x00" + scopeKey(scope))
}
func recoveryBounds(r RecoveryRequest) (int, error) {
	if r.Limit == 0 {
		r.Limit = 20
	}
	if r.Limit < 1 || r.Limit > 50 || len(r.Cursor) > 2048 || strings.TrimSpace(r.Cursor) != r.Cursor {
		return 0, ErrInvalidRequest
	}
	return r.Limit, nil
}
func (c *recoveryCursorCodec) position(scope Scope, encoded string, now time.Time) (recoveryPosition, error) {
	if encoded == "" {
		return recoveryPosition{Version: 1, AsOf: now, ExpiresAt: now.Add(recoveryCursorTTL)}, nil
	}
	raw, e := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if e != nil || len(raw) <= c.aead.NonceSize() {
		return recoveryPosition{}, ErrInvalidRequest
	}
	plain, e := c.aead.Open(nil, raw[:c.aead.NonceSize()], raw[c.aead.NonceSize():], recoveryAAD(scope))
	if e != nil {
		return recoveryPosition{}, ErrInvalidRequest
	}
	var p recoveryPosition
	if json.Unmarshal(plain, &p) != nil || p.Version != 1 || p.AsOf.IsZero() || p.AsOf.After(now) || p.ExpiresAt.Sub(p.AsOf) != recoveryCursorTTL || !p.ExpiresAt.After(now) || p.LastCreated.IsZero() || p.LastCreated.After(p.AsOf) || !safeID(p.LastID) {
		return recoveryPosition{}, ErrInvalidRequest
	}
	return p, nil
}
func (c *recoveryCursorCodec) next(scope Scope, p recoveryPosition, last RecoveryEntry) (string, error) {
	p.LastCreated, p.LastID = last.CreatedAt, last.PaymentID
	raw, e := json.Marshal(p)
	if e != nil {
		return "", e
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, e = io.ReadFull(rand.Reader, nonce); e != nil {
		return "", e
	}
	return base64.RawURLEncoding.EncodeToString(c.aead.Seal(nonce, nonce, raw, recoveryAAD(scope))), nil
}
func recoveryTerminal(status Status) bool {
	switch status {
	case StatusCaptured, StatusReconciled, StatusFailedFinal, StatusRefunded, StatusCancelled:
		return true
	}
	return false
}
func recoveryPage(c *recoveryCursorCodec, scope Scope, p recoveryPosition, items []RecoveryEntry, limit int) (RecoveryPage, error) {
	page := RecoveryPage{Items: items, AsOf: p.AsOf, TerminalSince: p.AsOf.Add(-recoveryTerminalWindow)}
	if len(items) > limit {
		page.Items = items[:limit]
		cursor, e := c.next(scope, p, page.Items[limit-1])
		if e != nil {
			return RecoveryPage{}, errors.Join(ErrRecoveryUnavailable, e)
		}
		page.NextCursor = cursor
	}
	return page, nil
}
func (s *Service) RecoveryReady(ctx context.Context) error {
	if ctx == nil {
		return ErrInvalidRequest
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if s.recoveryCursor == nil {
		return ErrRecoveryUnavailable
	}
	return nil
}
func (s *Service) ListRecovery(ctx context.Context, scope Scope, r RecoveryRequest) (RecoveryPage, error) {
	if ctx == nil || !validScope(scope) {
		return RecoveryPage{}, ErrInvalidRequest
	}
	limit, e := recoveryBounds(r)
	if e != nil {
		return RecoveryPage{}, e
	}
	if e = s.RecoveryReady(ctx); e != nil {
		return RecoveryPage{}, e
	}
	p, e := s.recoveryCursor.position(scope, r.Cursor, s.clock().UTC())
	if e != nil {
		return RecoveryPage{}, e
	}
	items := []RecoveryEntry{}
	s.mu.Lock()
	for _, v := range s.payments {
		if v.scope != scope || v.CreatedAt.After(p.AsOf) || recoveryTerminal(v.Status) && v.UpdatedAt.Before(p.AsOf.Add(-recoveryTerminalWindow)) {
			continue
		}
		if p.LastID != "" && (v.CreatedAt.After(p.LastCreated) || v.CreatedAt.Equal(p.LastCreated) && v.ID >= p.LastID) {
			continue
		}
		items = append(items, RecoveryEntry{PaymentID: v.ID, Status: recoveryStatus(v.Status, "READY"), CreatedAt: v.CreatedAt})
	}
	s.mu.Unlock()
	sort.Slice(items, func(i, j int) bool {
		if items[i].CreatedAt.Equal(items[j].CreatedAt) {
			return items[i].PaymentID > items[j].PaymentID
		}
		return items[i].CreatedAt.After(items[j].CreatedAt)
	})
	if len(items) > limit+1 {
		items = items[:limit+1]
	}
	return recoveryPage(s.recoveryCursor, scope, p, items, limit)
}
