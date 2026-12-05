// Package settlementsource independently verifies earned vendor/rider
// liabilities before the owning payout transaction reserves or dispatches cash.
package settlementsource

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
)

var (
	ErrInvalid    = errors.New("invalid settlement source validation")
	ErrIneligible = errors.New("settlement source authority is incomplete or changed")
)

type Scope struct{ TenantID, Country, AccountID, ApplicationRole string }
type Entry struct {
	ID, ReferenceID, Kind                           string
	GrossMinor, CommissionMinor, TaxMinor, NetMinor int64
	Currency, CalculationVersion                    string
	SourceKind                                      string
	SourceSnapshot                                  json.RawMessage
	SourceFingerprint                               string
}
type Snapshot struct {
	Fingerprint string
	AmountMinor int64
	Currency    string
}
type Validator func(context.Context, pgx.Tx, Scope, []Entry) (Snapshot, error)

const (
	SourceCatalog   = "CATALOG"
	SourceFood      = "FOOD"
	SourceBooking   = "BOOKING"
	SourceRiderTask = "RIDER_TASK"
)
