package localverticals

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type PlanSession struct {
	ID             string     `json:"id"`
	Status         string     `json:"status"`
	ContinueURL    string     `json:"continue_url,omitempty"`
	ExpiresAt      time.Time  `json:"expires_at"`
	VerifiedUntil  *time.Time `json:"verified_until,omitempty"`
	Price          *Money     `json:"price,omitempty"`
	CatalogVersion string     `json:"catalog_version,omitempty"`
	UpdatedAt      time.Time  `json:"updated_at"`
	scope          PlanScope
	providerID     string
	revision       int64
	createdAt      time.Time
	paymentStatus  string
}

func (service *PostgresService) SetPlanProvider(provider PlanProvider) {
	service.planProvider = provider
}
func normalizePlanRequest(request PlanRequest) (PlanRequest, error) {
	request.ListingKind, request.Plan = strings.ToUpper(strings.TrimSpace(request.ListingKind)), strings.ToUpper(strings.TrimSpace(request.Plan))
	if !localUUID(request.ListingID) || (request.ListingKind != "HOME" && request.ListingKind != "CLASSIFIED") || (request.Plan != "FEATURED" && request.Plan != "PREMIUM") || (request.ListingKind == "CLASSIFIED" && request.Plan != "FEATURED") {
		return request, ErrInvalidRequest
	}
	return request, nil
}
func (service *PostgresService) planScope(actor Actor, request PlanRequest) (PlanScope, marketplacePolicy, error) {
	ctx, cancel := context.WithTimeout(context.Background(), localVerticalOperationTimeout)
	defer cancel()
	return service.planScopeContext(ctx, actor, request, true)
}
func (service *PostgresService) planScopeContext(ctx context.Context, actor Actor, request PlanRequest, eligible bool) (PlanScope, marketplacePolicy, error) {
	if !postgresLocalActor(actor) || !customer(actor) {
		return PlanScope{}, marketplacePolicy{}, ErrForbidden
	}
	request, err := normalizePlanRequest(request)
	if err != nil {
		return PlanScope{}, marketplacePolicy{}, err
	}
	policy, err := loadMarketplacePolicy(ctx, service.pool, actor.TenantID, actor.Country)
	if err != nil {
		return PlanScope{}, marketplacePolicy{}, err
	}
	if request.ListingKind == "HOME" {
		value, err := loadHome(ctx, service.pool, actor.TenantID, actor.Country, request.ListingID, false)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && value.OwnerID != actor.Subject {
			return PlanScope{}, marketplacePolicy{}, ErrNotFound
		}
		if err != nil {
			return PlanScope{}, marketplacePolicy{}, err
		}
		if eligible {
			var verified bool
			if err := service.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM local_verticals.owner_verifications WHERE tenant_id=$1 AND country=$2 AND owner_identity_id=$3 AND status='VERIFIED' AND valid_until>$4)`, actor.TenantID, actor.Country, actor.Subject, service.Now()).Scan(&verified); err != nil {
				return PlanScope{}, marketplacePolicy{}, err
			}
			if value.Status != "ACTIVE" || !verified {
				return PlanScope{}, marketplacePolicy{}, ErrForbidden
			}
		}
	} else {
		value, err := loadClassified(ctx, service.pool, actor.TenantID, actor.Country, request.ListingID, false)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && value.OwnerID != actor.Subject {
			return PlanScope{}, marketplacePolicy{}, ErrNotFound
		}
		if err != nil {
			return PlanScope{}, marketplacePolicy{}, err
		}
		if eligible && (value.Status != "PUBLISHED" || !value.ExpiresAt.After(service.Now())) {
			return PlanScope{}, marketplacePolicy{}, ErrForbidden
		}
	}
	return PlanScope{actor.TenantID, actor.Country, actor.Subject, request.ListingKind, request.ListingID, request.Plan}, policy, nil
}

func (service *PostgresService) StartPlanSession(actor Actor, key string, request PlanRequest) (PlanSession, error) {
	if !validKey(key) {
		return PlanSession{}, ErrInvalidRequest
	}
	scope, _, err := service.planScope(actor, request)
	if err != nil {
		return PlanSession{}, err
	}
	if service.planProvider == nil {
		return PlanSession{}, ErrPlanUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), localVerticalOperationTimeout)
	defer cancel()
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("listing-plan:"+scope.TenantID+":"+scope.Country+":"+scope.OwnerID+":"+key)).String()
	now := service.Now()
	_, err = service.pool.Exec(ctx, `INSERT INTO local_verticals.plan_purchase_sessions(id,tenant_id,country,owner_identity_id,listing_kind,listing_id,plan,status,expires_at,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$7,'CREATING',$8,$9,$9) ON CONFLICT(id) DO NOTHING`, id, scope.TenantID, scope.Country, scope.OwnerID, scope.ListingKind, scope.ListingID, scope.Plan, now.Add(30*time.Minute), now)
	if err != nil {
		return PlanSession{}, err
	}
	existing, err := scanPlanSession(service.pool.QueryRow(ctx, planSessionSelect+` WHERE id=$1 AND tenant_id=$2 AND country=$3 AND owner_identity_id=$4`, id, actor.TenantID, actor.Country, actor.Subject))
	if err != nil {
		return PlanSession{}, err
	}
	if existing.scope != scope {
		return PlanSession{}, ErrIdempotencyConflict
	}
	return service.RefreshPlanSession(actor, id)
}

const planSessionSelect = `SELECT id::text,tenant_id::text,country,owner_identity_id::text,listing_kind,listing_id::text,plan,status,COALESCE(provider_session_id,''),'',expires_at,verified_until,price_amount_minor,currency,COALESCE(catalog_version,''),COALESCE(payment_status,''),revision,created_at,updated_at FROM local_verticals.plan_purchase_sessions`

func scanPlanSession(row pgx.Row) (PlanSession, error) {
	var value PlanSession
	var amount *int64
	var currency *string
	err := row.Scan(&value.ID, &value.scope.TenantID, &value.scope.Country, &value.scope.OwnerID, &value.scope.ListingKind, &value.scope.ListingID, &value.scope.Plan, &value.Status, &value.providerID, &value.ContinueURL, &value.ExpiresAt, &value.VerifiedUntil, &amount, &currency, &value.CatalogVersion, &value.paymentStatus, &value.revision, &value.createdAt, &value.UpdatedAt)
	if amount != nil && currency != nil {
		value.Price = &Money{AmountMinor: *amount, Currency: *currency}
	}
	return value, err
}
func (service *PostgresService) CurrentPlanSession(actor Actor, request PlanRequest) (PlanSession, error) {
	ctx, cancel := context.WithTimeout(context.Background(), localVerticalOperationTimeout)
	defer cancel()
	scope, _, err := service.planScopeContext(ctx, actor, request, false)
	if err != nil {
		return PlanSession{}, err
	}
	var id string
	err = service.pool.QueryRow(ctx, `SELECT id::text FROM local_verticals.plan_purchase_sessions WHERE tenant_id=$1 AND country=$2 AND owner_identity_id=$3 AND listing_kind=$4 AND listing_id=$5 AND plan=$6 ORDER BY created_at DESC,id DESC LIMIT 1`, scope.TenantID, scope.Country, scope.OwnerID, scope.ListingKind, scope.ListingID, scope.Plan).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return PlanSession{}, ErrNotFound
	}
	if err != nil {
		return PlanSession{}, err
	}
	return service.RefreshPlanSession(actor, id)
}
func (service *PostgresService) RefreshPlanSession(actor Actor, id string) (PlanSession, error) {
	ctx, cancel := context.WithTimeout(context.Background(), localVerticalOperationTimeout)
	defer cancel()
	return service.refreshPlanSession(ctx, actor, id)
}
func (service *PostgresService) refreshPlanSession(ctx context.Context, actor Actor, id string) (PlanSession, error) {
	if !postgresLocalActor(actor) || !customer(actor) || !localUUID(id) {
		return PlanSession{}, ErrInvalidRequest
	}
	value, err := scanPlanSession(service.pool.QueryRow(ctx, planSessionSelect+` WHERE id=$1 AND tenant_id=$2 AND country=$3 AND owner_identity_id=$4`, id, actor.TenantID, actor.Country, actor.Subject))
	if errors.Is(err, pgx.ErrNoRows) {
		return PlanSession{}, ErrNotFound
	}
	if err != nil {
		return PlanSession{}, err
	}
	_, policy, err := service.planScopeContext(ctx, actor, PlanRequest{value.scope.ListingKind, value.scope.ListingID, value.scope.Plan}, false)
	if err != nil {
		return PlanSession{}, err
	}
	if service.planProvider == nil {
		return PlanSession{}, ErrPlanUnavailable
	}
	if _, err := service.pool.Exec(ctx, `UPDATE local_verticals.plan_purchase_sessions SET last_checked_at=$2 WHERE id=$1`, id, service.Now()); err != nil {
		return PlanSession{}, err
	}
	var result PlanProviderResult
	if value.Status == "CREATING" {
		result, err = service.planProvider.Start(ctx, value.scope, value.ID)
	} else {
		result, err = service.planProvider.Status(ctx, value.providerID)
	}
	if err != nil {
		return PlanSession{}, ErrPlanUnavailable
	}
	now := service.Now()
	if result.PlanScope != value.scope || result.ClientReference != value.ID || !safeID(result.ProviderID) || len(result.ProviderID) > 128 || result.ExpiresAt.IsZero() || result.ExpiresAt.After(now.Add(30*time.Minute)) || result.Price.AmountMinor < 1 || result.Price.AmountMinor > 1000000000000 || result.Price.Currency != policy.currency || len(result.CatalogVersion) < 1 || len(result.CatalogVersion) > 128 || (value.providerID != "" && value.providerID != result.ProviderID) || (value.Price != nil && (*value.Price != result.Price || value.CatalogVersion != result.CatalogVersion)) {
		return PlanSession{}, ErrPlanUnverified
	}
	if result.Status != "PENDING" && result.Status != "VERIFIED" && result.Status != "REJECTED" && result.Status != "EXPIRED" && result.Status != "REVOKED" {
		return PlanSession{}, ErrPlanUnverified
	}
	if value.Status == "REVOKED" && result.Status == "VERIFIED" || value.Status == "VERIFIED" && result.Status == "PENDING" {
		return PlanSession{}, ErrPlanUnverified
	}
	if result.Status == "PENDING" && result.ContinueURL == "" && result.ExpiresAt.After(now) {
		return PlanSession{}, ErrPlanUnverified
	}
	if result.Status == "VERIFIED" {
		if result.PaymentStatus != "CAPTURED" && result.PaymentStatus != "RECONCILED" || result.VerifiedUntil == nil || result.VerifiedUntil.After(now.Add(policy.featureTTL)) {
			return PlanSession{}, ErrPlanUnverified
		}
	}
	if result.Status == "VERIFIED" && !result.VerifiedUntil.After(now) {
		result.Status = "EXPIRED"
	}
	continueURL := result.ContinueURL
	if result.Status != "PENDING" || !result.ExpiresAt.After(now) {
		continueURL = ""
	}
	update, err := service.pool.Exec(ctx, `UPDATE local_verticals.plan_purchase_sessions SET status=$1,provider_session_id=$2,expires_at=$3,verified_until=$4,price_amount_minor=$5,currency=$6,catalog_version=$7,payment_status=NULLIF($8,''),revision=revision+1,updated_at=$9 WHERE id=$10 AND revision=$11`, result.Status, result.ProviderID, result.ExpiresAt, result.VerifiedUntil, result.Price.AmountMinor, result.Price.Currency, result.CatalogVersion, result.PaymentStatus, now, value.ID, value.revision)
	if err != nil {
		return PlanSession{}, err
	}
	if update.RowsAffected() != 1 {
		return PlanSession{}, ErrConflict
	}
	value.Status, value.providerID, value.ContinueURL, value.ExpiresAt, value.VerifiedUntil, value.Price, value.CatalogVersion, value.paymentStatus, value.UpdatedAt, value.revision = result.Status, result.ProviderID, continueURL, result.ExpiresAt, result.VerifiedUntil, &result.Price, result.CatalogVersion, result.PaymentStatus, now, value.revision+1
	if value.Status == "REVOKED" || value.Status == "EXPIRED" || value.Status == "REJECTED" {
		table := "home_listings"
		if value.scope.ListingKind == "CLASSIFIED" {
			table = "classified_listings"
		}
		_, err = service.pool.Exec(ctx, `UPDATE local_verticals.`+table+` SET plan='STANDARD',featured_until=NULL,plan_session_id=NULL,revision=revision+1,updated_at=$2 WHERE plan_session_id=$1`, value.ID, now)
		if err != nil {
			return PlanSession{}, err
		}
	}
	return value, nil
}
func (service *PostgresService) verifiedPlan(actor Actor, kind, id, plan string) (PlanSession, error) {
	if _, _, err := service.planScope(actor, PlanRequest{kind, id, plan}); err != nil {
		return PlanSession{}, err
	}
	value, err := service.CurrentPlanSession(actor, PlanRequest{kind, id, plan})
	if errors.Is(err, ErrNotFound) {
		return PlanSession{}, ErrPlanUnverified
	}
	if err != nil {
		return PlanSession{}, err
	}
	if value.Status != "VERIFIED" || value.VerifiedUntil == nil || !value.VerifiedUntil.After(service.Now()) || value.Price == nil || (value.paymentStatus != "CAPTURED" && value.paymentStatus != "RECONCILED") {
		return PlanSession{}, ErrPlanUnverified
	}
	return value, nil
}

// RefreshPlanSessions rechecks pending purchases and live entitlements without
// waiting for an app return. Provider reads are bounded and never create charge
// attempts. Oldest checks run first so failed dependencies cannot starve peers.
func (service *PostgresService) RefreshPlanSessions(parent context.Context, limit int) (int, error) {
	if parent == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(parent, localVerticalOperationTimeout)
	defer cancel()
	rows, err := service.pool.Query(ctx, `SELECT id::text,tenant_id::text,country,owner_identity_id::text FROM local_verticals.plan_purchase_sessions WHERE status IN('CREATING','PENDING','VERIFIED') ORDER BY COALESCE(last_checked_at,created_at),id LIMIT $1`, limit)
	if err != nil {
		return 0, err
	}
	type item struct {
		id    string
		actor Actor
	}
	items := []item{}
	for rows.Next() {
		var value item
		if err := rows.Scan(&value.id, &value.actor.TenantID, &value.actor.Country, &value.actor.Subject); err != nil {
			rows.Close()
			return 0, err
		}
		value.actor.Roles = []string{"CUSTOMER"}
		items = append(items, value)
	}
	rows.Close()
	if rows.Err() != nil {
		return 0, rows.Err()
	}
	count := 0
	var failure error
	for _, value := range items {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		if _, err := service.refreshPlanSession(ctx, value.actor, value.id); err != nil {
			failure = ErrPlanUnavailable
		} else {
			count++
		}
	}
	return count, failure
}
func (service *PostgresService) paidPlanActive(ctx context.Context, query localQuerier, tenant, country, owner, sessionID string) bool {
	if sessionID == "" {
		return false
	}
	var active bool
	err := query.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM local_verticals.plan_purchase_sessions WHERE id=$1 AND tenant_id=$2 AND country=$3 AND owner_identity_id=$4 AND status='VERIFIED' AND payment_status IN('CAPTURED','RECONCILED') AND verified_until>$5 AND updated_at>$5::timestamptz-interval '5 minutes')`, sessionID, tenant, country, owner, service.Now()).Scan(&active)
	return err == nil && active
}
func (service *PostgresService) currentHomePlan(ctx context.Context, query localQuerier, value HomeListing) HomeListing {
	value.Estimate = service.currentMarketEstimate(value)
	if value.Plan != "STANDARD" && (value.FeaturedUntil == nil || !value.FeaturedUntil.After(service.Now()) || !service.paidPlanActive(ctx, query, value.tenantID, value.country, value.OwnerID, value.planSessionID)) {
		value.Plan, value.FeaturedUntil = "STANDARD", nil
	}
	return value
}
func (service *PostgresService) currentClassifiedPlan(ctx context.Context, query localQuerier, value ClassifiedListing) ClassifiedListing {
	value = service.currentClassifiedRegistration(ctx, query, value)
	if value.Plan != "STANDARD" && (value.FeaturedUntil == nil || !value.FeaturedUntil.After(service.Now()) || !service.paidPlanActive(ctx, query, value.tenantID, value.country, value.OwnerID, value.planSessionID)) {
		value.Plan, value.FeaturedUntil = "STANDARD", nil
	}
	return value
}
