package adminshell

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
)

var vendorBoostPlacement = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

type VendorBoostRateHead struct {
	ID             string     `json:"id"`
	Revision       int64      `json:"revision"`
	State          string     `json:"state"`
	Currency       string     `json:"currency"`
	PriceMinor     *int64     `json:"price_minor,omitempty"`
	EffectiveAt    time.Time  `json:"effective_at"`
	ExpiresAt      *time.Time `json:"expires_at,omitempty"`
	EvidenceSHA256 string     `json:"evidence_sha256"`
}

type VendorBoostRateWorkspace struct {
	Enabled         bool                 `json:"enabled"`
	Country         string               `json:"country"`
	PlacementCode   string               `json:"placement_code,omitempty"`
	DurationSeconds int32                `json:"duration_seconds,omitempty"`
	Head            *VendorBoostRateHead `json:"head"`
}

type VendorBoostRateReader interface {
	Head(context.Context, string, string, string, int32) (*VendorBoostRateHead, error)
}

type PostgresVendorBoostRateReader struct {
	pool *pgxpool.Pool
}

func NewPostgresVendorBoostRateReader(pool *pgxpool.Pool) (*PostgresVendorBoostRateReader, error) {
	if pool == nil {
		return nil, ErrInvalidRequest
	}
	return &PostgresVendorBoostRateReader{pool: pool}, nil
}

func (reader *PostgresVendorBoostRateReader) Ready(ctx context.Context) error {
	var ready bool
	err := reader.pool.QueryRow(ctx, `SELECT COALESCE(has_function_privilege(current_user,
		to_regprocedure('supply.vendor_boost_rate_head(uuid,text,text,integer)'), 'EXECUTE'),false)
		AND NOT COALESCE(has_table_privilege(current_user,to_regclass('supply.boost_placement_rate_cards'),'SELECT'),false)`).Scan(&ready)
	if err != nil || !ready {
		return errors.New("vendor Boost rate head authority is unavailable")
	}
	return nil
}

func (reader *PostgresVendorBoostRateReader) Head(ctx context.Context, tenant, country, placement string, duration int32) (*VendorBoostRateHead, error) {
	var result VendorBoostRateHead
	err := reader.pool.QueryRow(ctx, `SELECT id::text,revision,state,currency,price_minor,effective_at,expires_at,evidence_sha256
		FROM supply.vendor_boost_rate_head($1,$2,$3,$4)`, tenant, country, placement, duration).
		Scan(&result.ID, &result.Revision, &result.State, &result.Currency, &result.PriceMinor, &result.EffectiveAt, &result.ExpiresAt, &result.EvidenceSHA256)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	result.EffectiveAt = result.EffectiveAt.UTC()
	if result.ExpiresAt != nil {
		expiry := result.ExpiresAt.UTC()
		result.ExpiresAt = &expiry
	}
	return &result, nil
}

func (h *Handler) vendorBoostRateWorkspace(reader VendorBoostRateReader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		session, _, ok := h.authorize(w, r, adminops.CapabilityCampaign)
		if !ok {
			return
		}
		country := session.Principal.SelectedCountry
		result := VendorBoostRateWorkspace{Enabled: reader != nil && (country == "IN" || country == "NG"), Country: country}
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err == nil && r.URL.RawQuery == "" {
			writeJSON(w, http.StatusOK, result)
			return
		}
		placement, rawDuration := query.Get("placement_code"), query.Get("duration_seconds")
		duration, durationErr := strconv.ParseInt(rawDuration, 10, 32)
		if err != nil || len(query) != 2 || len(query["placement_code"]) != 1 || len(query["duration_seconds"]) != 1 ||
			!vendorBoostPlacement.MatchString(placement) || durationErr != nil || duration < 1 || rawDuration != strconv.FormatInt(duration, 10) {
			writeProblem(w, r, http.StatusUnprocessableEntity, "VENDOR_BOOST_RATE_QUERY_INVALID", "Provide one placement code and one duration in seconds.")
			return
		}
		result.PlacementCode, result.DurationSeconds = placement, int32(duration)
		if result.Enabled {
			result.Head, err = reader.Head(r.Context(), session.Principal.TenantID, country, placement, int32(duration))
			if err != nil {
				writeProblem(w, r, http.StatusServiceUnavailable, "VENDOR_BOOST_RATE_UNAVAILABLE", "The approved rate could not be verified. Try again.")
				return
			}
		}
		writeJSON(w, http.StatusOK, result)
	}
}
