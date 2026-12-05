// Package promotions publishes independently governed catalog discounts. It
// does not allocate campaign budgets, stack offers, or infer redemption limits.
package promotions

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	Upsert         = "UPSERT"
	Activate       = "ACTIVATE"
	Pause          = "PAUSE"
	MaxMinor int64 = 9007199254740991
)

var (
	ErrInvalid   = errors.New("promotion terms are invalid")
	ErrForbidden = errors.New("promotion authority is unavailable")
	ErrConflict  = errors.New("promotion revision changed")
	ErrInactive  = errors.New("promotion is not currently available")
	ErrNotFound  = errors.New("promotion was not found in this scope")
)

type Scope struct {
	TenantID string
	Country  string
}
type Authorization struct {
	Scope
	ChangeID    string
	RequestedBy string
	ApprovedBy  string
	Reason      string
}
type Terms struct {
	Code                 string    `json:"code"`
	Title                string    `json:"title"`
	Currency             string    `json:"currency"`
	MinimumSubtotalMinor int64     `json:"minimum_subtotal_minor"`
	DiscountBasisPoints  int64     `json:"discount_basis_points"`
	MaximumDiscountMinor int64     `json:"maximum_discount_minor"`
	StartsAt             time.Time `json:"starts_at"`
	EndsAt               time.Time `json:"ends_at"`
}
type DraftInput struct {
	ExpectedRevision int64 `json:"expected_revision"`
	Terms            Terms `json:"terms"`
}
type PublishInput struct {
	ExpectedRevision      int64  `json:"expected_revision"`
	ExpectedDraftRevision int64  `json:"expected_draft_revision"`
	DraftFingerprint      string `json:"draft_fingerprint"`
}
type PauseInput struct {
	ExpectedRevision int64 `json:"expected_revision"`
}

// Authority is the purchased discount proof, not the approval's private actor
// data. Consumers bind its scope/code/currency and fingerprint before effects.
type Authority struct {
	CampaignID    string `json:"campaign_id"`
	Revision      int64  `json:"revision"`
	DraftRevision int64  `json:"draft_revision"`
	Fingerprint   string `json:"fingerprint"`
	Terms         Terms  `json:"terms"`
}
type Campaign struct {
	ID               string     `json:"id"`
	Revision         int64      `json:"revision"`
	DraftRevision    int64      `json:"draft_revision"`
	DraftFingerprint string     `json:"draft_fingerprint"`
	Draft            Terms      `json:"draft"`
	Published        *Authority `json:"published,omitempty"`
	UpdatedAt        time.Time  `json:"updated_at"`
}
type Page struct {
	Items      []Campaign `json:"items"`
	NextCursor string     `json:"next_cursor,omitempty"`
}

func validID(v string) bool {
	id, e := uuid.Parse(v)
	return e == nil && id != uuid.Nil && id.String() == v
}
func validScope(s Scope) bool { return validID(s.TenantID) && (s.Country == "IN" || s.Country == "NG") }
func currency(s Scope) string {
	if s.Country == "NG" {
		return "NGN"
	}
	return "INR"
}

var codePattern = regexp.MustCompile(`^[A-Z0-9][A-Z0-9_-]{2,31}$`)
var actorPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@-]{0,127}$`)

func validTerms(s Scope, t Terms) bool {
	return validScope(s) && codePattern.MatchString(t.Code) && len(t.Title) >= 2 && len(t.Title) <= 160 && strings.TrimSpace(t.Title) == t.Title && !strings.ContainsAny(t.Title, "\x00\r\n") && t.Currency == currency(s) && t.MinimumSubtotalMinor >= 0 && t.MinimumSubtotalMinor <= MaxMinor && t.MaximumDiscountMinor >= 0 && t.MaximumDiscountMinor <= MaxMinor && t.DiscountBasisPoints >= 0 && t.DiscountBasisPoints <= 10000 && t.StartsAt.Year() >= 1970 && t.EndsAt.Year() <= 9999 && t.EndsAt.After(t.StartsAt)
}
func normalize(t Terms) Terms {
	t.StartsAt = t.StartsAt.UTC().Truncate(time.Microsecond)
	t.EndsAt = t.EndsAt.UTC().Truncate(time.Microsecond)
	return t
}
func digest(v any) string {
	raw, _ := json.Marshal(v)
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}
func fingerprint(s Scope, id string, revision int64, t Terms) string {
	return digest(struct {
		Scope    Scope
		ID       string
		Revision int64
		Terms    Terms
	}{s, id, revision, t})
}
func decode(raw []byte, v any, required ...string) bool {
	if len(raw) == 0 || len(raw) > 8192 {
		return false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return false
	}
	for _, key := range required {
		if len(fields[key]) == 0 || bytes.Equal(fields[key], []byte("null")) {
			return false
		}
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(v) == nil && d.Decode(new(any)) == io.EOF
}

// Discount preserves the existing single-code checkout formula and floor
// rounding. Zero maximum explicitly means no additional per-order amount cap.
func Discount(s Scope, t Terms, subtotal int64) (int64, error) {
	if !validTerms(s, t) || subtotal < 0 || subtotal > MaxMinor {
		return 0, ErrInvalid
	}
	if subtotal < t.MinimumSubtotalMinor {
		return 0, ErrInactive
	}
	amount := subtotal/10000*t.DiscountBasisPoints + (subtotal%10000*t.DiscountBasisPoints)/10000
	if t.MaximumDiscountMinor > 0 && amount > t.MaximumDiscountMinor {
		amount = t.MaximumDiscountMinor
	}
	return amount, nil
}
