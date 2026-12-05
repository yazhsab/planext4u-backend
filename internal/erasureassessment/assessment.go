// Package erasureassessment carries read-only source facts for a governed
// administrator's erasure preview.
package erasureassessment

import (
	"errors"
	"regexp"
	"time"
)

const (
	Global = "GLOBAL"

	ProfileField         = "identity.profile"
	ProviderBindingField = "identity.provider_binding"
	ConsentsField        = "identity.consents"
	SessionHistoryField  = "identity.session_history"

	NotRequested   = "NOT_REQUESTED"
	RecoveryPeriod = "RECOVERY_PERIOD"
	Effective      = "EFFECTIVE"
	Completed      = "COMPLETED"
	Cancelled      = "CANCELLED"

	LiveSessionBlocker = "UNREVOKED_UNEXPIRED_SESSIONS"
)

var (
	ErrInvalid     = errors.New("invalid identity erasure assessment configuration or request")
	ErrDenied      = errors.New("identity erasure assessment scope denied")
	ErrNotFound    = errors.New("identity erasure assessment subject unavailable in scope")
	ErrUnavailable = errors.New("identity erasure assessment unavailable")

	identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	country    = regexp.MustCompile(`^[A-Z]{2}$`)
)

type Scope struct {
	TenantID     string `json:"tenant_id"`
	SubjectID    string `json:"subject_id"`
	Jurisdiction string `json:"jurisdiction"`
}

func (s Scope) Valid() bool {
	return identifier.MatchString(s.TenantID) && identifier.MatchString(s.SubjectID) &&
		(s.Jurisdiction == Global || country.MatchString(s.Jurisdiction))
}

type Lifecycle struct {
	State       string     `json:"state"`
	EffectiveAt *time.Time `json:"effective_at,omitempty"`
}

type FieldEvidence struct {
	FieldID  string   `json:"field_id"`
	Present  bool     `json:"present"`
	Blockers []string `json:"blockers"`
}

// Result is an observation at the owner database clock. A completed request
// records a lifecycle status and does not prove physical deletion.
type Result struct {
	Jurisdiction string          `json:"jurisdiction"`
	ObservedAt   time.Time       `json:"observed_at"`
	Lifecycle    *Lifecycle      `json:"deletion_lifecycle,omitempty"`
	Fields       []FieldEvidence `json:"fields"`
}

// ValidFor checks the response shape before a caller exposes an observation.
func (r Result) ValidFor(jurisdiction string) bool {
	if r.Jurisdiction != jurisdiction || r.ObservedAt.IsZero() {
		return false
	}
	if jurisdiction != Global {
		return r.Lifecycle == nil && len(r.Fields) == 1 && r.Fields[0].FieldID == SessionHistoryField &&
			validSessionBlockers(r.Fields[0])
	}
	if r.Lifecycle == nil || !r.Lifecycle.valid(r.ObservedAt) || len(r.Fields) != 3 {
		return false
	}
	for i, id := range []string{ProfileField, ProviderBindingField, ConsentsField} {
		field := r.Fields[i]
		if field.FieldID != id || field.Blockers == nil || len(field.Blockers) != 0 {
			return false
		}
	}
	return r.Fields[1].Present
}

func validSessionBlockers(field FieldEvidence) bool {
	return field.Blockers != nil && (len(field.Blockers) == 0 ||
		field.Present && len(field.Blockers) == 1 && field.Blockers[0] == LiveSessionBlocker)
}

func (l Lifecycle) valid(observed time.Time) bool {
	switch l.State {
	case NotRequested, Cancelled:
		return l.EffectiveAt == nil
	case RecoveryPeriod:
		return l.EffectiveAt != nil && l.EffectiveAt.After(observed)
	case Effective:
		return l.EffectiveAt != nil && !l.EffectiveAt.IsZero() && !l.EffectiveAt.After(observed)
	case Completed:
		return l.EffectiveAt != nil && !l.EffectiveAt.IsZero()
	default:
		return false
	}
}
