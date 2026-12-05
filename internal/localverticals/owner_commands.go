package localverticals

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

type OwnerListingCommands interface {
	EditHome(Actor, string, string, int64, HomeListingRequest) (HomeListing, bool, error)
	WithdrawHome(Actor, string, string, int64) (HomeListing, bool, error)
	EditClassified(Actor, string, string, int64, ClassifiedRequest) (ClassifiedListing, bool, error)
	WithdrawClassified(Actor, string, string, int64) (ClassifiedListing, bool, error)
}

func (handler *Handler) registerOwnerCommands(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/homes/listings/{listing_id}/edit", handler.editHome)
	mux.HandleFunc("POST /v1/homes/listings/{listing_id}/withdraw", handler.withdrawHome)
	mux.HandleFunc("POST /v1/classifieds/listings/{listing_id}/edit", handler.editClassified)
	mux.HandleFunc("POST /v1/classifieds/listings/{listing_id}/withdraw", handler.withdrawClassified)
}
func (handler *Handler) ownerCommand(writer http.ResponseWriter, request *http.Request) (Actor, int64, OwnerListingCommands, bool) {
	actor, revision, ok := mutation(writer, request)
	if !ok {
		return Actor{}, 0, nil, false
	}
	service, ok := handler.service.(OwnerListingCommands)
	if !ok {
		handler.problem(writer, request, ErrForbidden)
		return Actor{}, 0, nil, false
	}
	return actor, revision, service, true
}
func (handler *Handler) editHome(writer http.ResponseWriter, request *http.Request) {
	actor, revision, service, ok := handler.ownerCommand(writer, request)
	if !ok {
		return
	}
	var input HomeListingRequest
	if !decodeHomeJSON(writer, request, &input) {
		return
	}
	value, replay, err := service.EditHome(actor, request.Header.Get("Idempotency-Key"), request.PathValue("listing_id"), revision, input)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeResource(writer, http.StatusOK, value.Revision, value, replay)
}
func (handler *Handler) withdrawHome(writer http.ResponseWriter, request *http.Request) {
	actor, revision, service, ok := handler.ownerCommand(writer, request)
	if !ok {
		return
	}
	var input struct{}
	if !decodeJSON(writer, request, &input) {
		return
	}
	value, replay, err := service.WithdrawHome(actor, request.Header.Get("Idempotency-Key"), request.PathValue("listing_id"), revision)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeResource(writer, http.StatusOK, value.Revision, value, replay)
}
func (handler *Handler) editClassified(writer http.ResponseWriter, request *http.Request) {
	actor, revision, service, ok := handler.ownerCommand(writer, request)
	if !ok {
		return
	}
	var input ClassifiedRequest
	if !decodeJSON(writer, request, &input) {
		return
	}
	value, replay, err := service.EditClassified(actor, request.Header.Get("Idempotency-Key"), request.PathValue("listing_id"), revision, input)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeResource(writer, http.StatusOK, value.Revision, value, replay)
}
func (handler *Handler) withdrawClassified(writer http.ResponseWriter, request *http.Request) {
	actor, revision, service, ok := handler.ownerCommand(writer, request)
	if !ok {
		return
	}
	var input struct{}
	if !decodeJSON(writer, request, &input) {
		return
	}
	value, replay, err := service.WithdrawClassified(actor, request.Header.Get("Idempotency-Key"), request.PathValue("listing_id"), revision)
	if err != nil {
		handler.problem(writer, request, err)
		return
	}
	writeResource(writer, http.StatusOK, value.Revision, value, replay)
}
func validHomeEdit(input HomeListingRequest) bool {
	return validHome(input.Title, input.PropertyType, input.Purpose, input.Locality, input.AreaSqFt, input.Bedrooms, input.Price, input.Latitude, input.Longitude) && len(input.Title) <= 200 && len(input.Locality) <= 200 && len(input.Amenities) <= 50 && len(input.MediaAssetIDs) <= 20
}
func validClassifiedEdit(input ClassifiedRequest) bool {
	if input.Contact == "" {
		input.Contact = "+12345678"
	}
	return validClassified(input) && len(input.Title) <= 200 && len(input.Category) <= 80 && len(input.Locality) <= 200 && len(input.Contact) <= 200
}
func commandFingerprint(revision int64, input any) string {
	return digest(struct {
		Revision int64
		Input    any
	}{revision, input})
}
func applyHomeFacts(value *HomeListing, input HomeListingRequest, now time.Time) {
	value.Title = strings.TrimSpace(input.Title)
	value.PropertyType = strings.ToUpper(input.PropertyType)
	value.Purpose = strings.ToUpper(input.Purpose)
	value.Locality = strings.TrimSpace(input.Locality)
	value.Latitude = input.Latitude
	value.Longitude = input.Longitude
	value.AreaSqFt = input.AreaSqFt
	value.Bedrooms = input.Bedrooms
	value.Price = input.Price
	value.Amenities = cleanList(input.Amenities)
	value.MediaAssetIDs = cleanList(input.MediaAssetIDs)
	value.Estimate = unavailableMarketEstimate("PROPERTY_UPDATED", now)
	value.valuationFactsDigest = ""
}
func applyClassifiedFacts(value *ClassifiedListing, input ClassifiedRequest, reviewTerms []string, threshold int, now time.Time) {
	value.Job = input.Job
	value.Matrimony = input.Matrimony
	cloned := cloneClassified(*value)
	value.Job = cloned.Job
	value.Matrimony = cloned.Matrimony
	value.Category = strings.ToUpper(input.Category)
	value.Title = strings.TrimSpace(input.Title)
	value.Description = strings.TrimSpace(input.Description)
	value.Price = input.Price
	value.Locality = strings.TrimSpace(input.Locality)
	value.MediaAssetIDs = cleanList(input.MediaAssetIDs)
	value.WhatsAppEnabled = input.WhatsAppEnabled
	if value.Status == "PUBLISHED" && !now.Before(value.ExpiresAt) {
		value.Status = "EXPIRED"
	}
	review := value.Status == "PENDING_REVIEW" || value.ReportCount >= threshold
	for _, term := range reviewTerms {
		if strings.Contains(strings.ToLower(value.Title+" "+value.Description), strings.ToLower(term)) {
			review = true
		}
	}
	if review {
		value.Status = "PENDING_REVIEW"
	}
}
func (service *PostgresService) freshOwner(ctx context.Context, tx pgx.Tx, actor Actor) (bool, error) {
	var status string
	var until *time.Time
	err := tx.QueryRow(ctx, `SELECT status,valid_until FROM local_verticals.owner_verifications WHERE tenant_id=$1 AND country=$2 AND owner_identity_id=$3 FOR SHARE`, actor.TenantID, actor.Country, actor.Subject).Scan(&status, &until)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil && status == "VERIFIED" && until != nil && until.After(service.Now()), err
}
func (service *PostgresService) EditHome(actor Actor, key, id string, revision int64, input HomeListingRequest) (HomeListing, bool, error) {
	if !validHomeEdit(input) || !allLocalUUIDs(input.MediaAssetIDs) {
		return HomeListing{}, false, ErrInvalidRequest
	}
	return service.ownerHomeCommand(actor, key, id, revision, &input)
}
func (service *PostgresService) WithdrawHome(actor Actor, key, id string, revision int64) (HomeListing, bool, error) {
	return service.ownerHomeCommand(actor, key, id, revision, nil)
}
func (service *PostgresService) ownerHomeCommand(actor Actor, key, id string, revision int64, input *HomeListingRequest) (HomeListing, bool, error) {
	if !postgresLocalActor(actor) || !customer(actor) || !validKey(key) || !localUUID(id) || revision < 1 {
		return HomeListing{}, false, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(context.Background(), localVerticalOperationTimeout)
	defer cancel()
	tx, err := service.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return HomeListing{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	operation := "home-edit:" + id
	if input == nil {
		operation = "home-withdraw:" + id
	}
	if err := localCommandLock(ctx, tx, actor, operation, key); err != nil {
		return HomeListing{}, false, err
	}
	value, err := loadHome(ctx, tx, actor.TenantID, actor.Country, id, true)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && value.OwnerID != actor.Subject {
		return HomeListing{}, false, ErrNotFound
	}
	if err != nil {
		return HomeListing{}, false, err
	}
	value.KYCVerified, err = service.freshOwner(ctx, tx, actor)
	if err != nil {
		return HomeListing{}, false, err
	}
	fingerprint := commandFingerprint(revision, input)
	var receipt HomeListing
	if found, err := loadLocalReplay(ctx, tx, actor, operation, key, fingerprint, &receipt); err != nil {
		return HomeListing{}, false, err
	} else if found {
		return presentHome(actor, service.currentHomePlan(ctx, tx, value)), true, nil
	}
	if value.Revision != revision || value.Status == "CLOSED" {
		return HomeListing{}, false, ErrConflict
	}
	now := service.Now()
	if input == nil {
		value.Status = "CLOSED"
	} else {
		if value.Status == "ACTIVE" && !value.KYCVerified {
			return HomeListing{}, false, ErrForbidden
		}
		policy, err := loadMarketplacePolicy(ctx, tx, actor.TenantID, actor.Country)
		if err != nil {
			return HomeListing{}, false, err
		}
		if input.Price.Currency != policy.currency {
			return HomeListing{}, false, ErrInvalidRequest
		}
		for _, asset := range input.MediaAssetIDs {
			if err := media.ValidatePrivateReference(ctx, service.mediaValidator, actor.TenantID, actor.Country, actor.Subject, asset, media.PurposeHomeListing); err != nil {
				return HomeListing{}, false, err
			}
		}
		applyHomeFacts(&value, *input, now)
	}
	// Media authority calls can take time. Expiry must still hold at the
	// publication-changing write, with the authority row locked against revoke.
	value.KYCVerified, err = service.freshOwner(ctx, tx, actor)
	if err != nil {
		return HomeListing{}, false, err
	}
	if input != nil && value.Status == "ACTIVE" && !value.KYCVerified {
		return HomeListing{}, false, ErrForbidden
	}
	now = service.Now()
	value.Revision++
	value.UpdatedAt = now
	estimate, _ := json.Marshal(value.Estimate)
	_, err = tx.Exec(ctx, `UPDATE local_verticals.home_listings SET title=$2,property_type=$3,purpose=$4,locality=$5,latitude=$6,longitude=$7,area_sq_ft=$8,bedrooms=$9,price_amount_minor=$10,currency=$11,amenities=$12,media_asset_ids=$13,status=$14,kyc_verified=$15,estimate=$16,revision=$17,updated_at=$18 WHERE id=$1`, id, value.Title, value.PropertyType, value.Purpose, value.Locality, value.Latitude, value.Longitude, value.AreaSqFt, value.Bedrooms, value.Price.AmountMinor, value.Price.Currency, value.Amenities, value.MediaAssetIDs, value.Status, value.KYCVerified, estimate, value.Revision, now)
	if err != nil {
		return HomeListing{}, false, mapLocalError(err)
	}
	value = presentHome(actor, service.currentHomePlan(ctx, tx, value))
	if err := storeLocalReplay(ctx, tx, actor, operation, key, fingerprint, value, now); err != nil {
		return HomeListing{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return HomeListing{}, false, mapLocalError(err)
	}
	return value, false, nil
}
func (service *PostgresService) EditClassified(actor Actor, key, id string, revision int64, input ClassifiedRequest) (ClassifiedListing, bool, error) {
	if !validClassifiedEdit(input) || !allLocalUUIDs(input.MediaAssetIDs) {
		return ClassifiedListing{}, false, ErrInvalidRequest
	}
	return service.ownerClassifiedCommand(actor, key, id, revision, &input)
}
func (service *PostgresService) WithdrawClassified(actor Actor, key, id string, revision int64) (ClassifiedListing, bool, error) {
	return service.ownerClassifiedCommand(actor, key, id, revision, nil)
}
func (service *PostgresService) ownerClassifiedCommand(actor Actor, key, id string, revision int64, input *ClassifiedRequest) (ClassifiedListing, bool, error) {
	if !postgresLocalActor(actor) || !customer(actor) || !validKey(key) || !localUUID(id) || revision < 1 {
		return ClassifiedListing{}, false, ErrInvalidRequest
	}
	ctx, cancel := context.WithTimeout(context.Background(), localVerticalOperationTimeout)
	defer cancel()
	tx, err := service.pool.BeginTx(ctx, classifiedTxOptions(service.classifiedGeography.Load()))
	if err != nil {
		return ClassifiedListing{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	operation := "classified-edit:" + id
	if input == nil {
		operation = "classified-withdraw:" + id
	}
	if err := localCommandLock(ctx, tx, actor, operation, key); err != nil {
		return ClassifiedListing{}, false, err
	}
	value, err := loadClassified(ctx, tx, actor.TenantID, actor.Country, id, true)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && value.OwnerID != actor.Subject {
		return ClassifiedListing{}, false, ErrNotFound
	}
	if err != nil {
		return ClassifiedListing{}, false, err
	}
	fingerprint := commandFingerprint(revision, input)
	var receipt ClassifiedListing
	if found, err := loadLocalReplay(ctx, tx, actor, operation, key, fingerprint, &receipt); err != nil {
		return ClassifiedListing{}, false, err
	} else if found {
		return presentClassified(actor, service.currentClassifiedPlan(ctx, tx, value)), true, nil
	}
	if value.Revision != revision || value.Status == "WITHDRAWN" || input != nil && value.Status == "REMOVED" {
		return ClassifiedListing{}, false, ErrConflict
	}
	now := service.Now()
	contactLast4 := ""
	if input == nil {
		value.Status = "WITHDRAWN"
	} else {
		policy, err := loadMarketplacePolicy(ctx, tx, actor.TenantID, actor.Country)
		if err != nil {
			return ClassifiedListing{}, false, err
		}
		if input.Price.Currency != policy.currency {
			return ClassifiedListing{}, false, ErrInvalidRequest
		}
		for _, asset := range input.MediaAssetIDs {
			if err := media.ValidatePrivateReference(ctx, service.mediaValidator, actor.TenantID, actor.Country, actor.Subject, asset, media.PurposeClassifiedImage); err != nil {
				return ClassifiedListing{}, false, err
			}
		}
		if input.Contact == "" && input.WhatsAppEnabled {
			existing, err := service.decryptContact(value.encryptedContact, id)
			if err != nil {
				return ClassifiedListing{}, false, err
			}
			if !validMarketplaceContact(string(existing), true) {
				return ClassifiedListing{}, false, ErrInvalidRequest
			}
		}
		applyClassifiedFacts(&value, *input, policy.reviewTerms, policy.reportThreshold, now)
		if err := service.prepareClassifiedRegistration(ctx, tx, actor, *input, &value); err != nil {
			return ClassifiedListing{}, false, err
		}
		if input.Contact != "" {
			contact := strings.TrimSpace(input.Contact)
			value.encryptedContact, err = service.encryptContact([]byte(contact), id)
			if err != nil {
				return ClassifiedListing{}, false, err
			}
			contactLast4 = contact
			if len(contactLast4) > 4 {
				contactLast4 = contactLast4[len(contactLast4)-4:]
			}
			value.ContactMasked = maskContact(contact)
		}
	}
	value.Revision++
	value.UpdatedAt = now
	if service.classifiedGeography.Load() && input != nil {
		if _, err = tx.Exec(ctx, `UPDATE local_verticals.classified_listings SET job_profile=NULL,matrimony_profile=NULL WHERE id=$1`, id); err != nil {
			return ClassifiedListing{}, false, err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE local_verticals.classified_listings SET category=$2,title=$3,description=$4,price_amount_minor=$5,currency=$6,locality=$7,media_asset_ids=$8,status=$9,whatsapp_enabled=$10,encrypted_contact=$11,contact_last4=CASE WHEN $12='' THEN contact_last4 ELSE $12 END,revision=$13,updated_at=$14 WHERE id=$1`, id, value.Category, value.Title, value.Description, value.Price.AmountMinor, value.Price.Currency, value.Locality, value.MediaAssetIDs, value.Status, value.WhatsAppEnabled, value.encryptedContact, contactLast4, value.Revision, now)
	if err != nil {
		return ClassifiedListing{}, false, mapLocalError(err)
	}
	if err := service.persistClassifiedRegistration(ctx, tx, value); err != nil {
		return ClassifiedListing{}, false, err
	}
	value = presentClassified(actor, service.currentClassifiedPlan(ctx, tx, value))
	if err := storeLocalReplay(ctx, tx, actor, operation, key, fingerprint, value, now); err != nil {
		return ClassifiedListing{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ClassifiedListing{}, false, mapLocalError(err)
	}
	return value, false, nil
}
