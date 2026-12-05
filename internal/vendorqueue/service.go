package vendorqueue

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/booking"
	"github.com/yazhsab/planext4u-backend/internal/food"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"math"
	"regexp"
	"strings"
	"unicode/utf8"
)

type Service struct {
	repo     Repository
	products ProductOrders
	meals    FoodOrders
	bookings Bookings
	reject   RejectProduct
}

func New(repo Repository, products ProductOrders, meals FoodOrders, bookings Bookings, reject RejectProduct) (*Service, error) {
	if repo == nil || products == nil || meals == nil || bookings == nil || reject == nil {
		return nil, ErrInvalid
	}
	return &Service{repo, products, meals, bookings, reject}, nil
}
func (service *Service) authorize(ctx context.Context, scope Scope) error {
	if uuid.Validate(scope.TenantID) != nil || uuid.Validate(scope.VendorID) != nil || !regexp.MustCompile(`^[A-Z]{2}$`).MatchString(scope.Country) {
		return ErrInvalid
	}
	approved, err := service.repo.Approved(ctx, scope)
	if err != nil {
		return ErrUnavailable
	}
	if !approved {
		return ErrForbidden
	}
	return nil
}
func scopeDigest(scope Scope) string {
	hash := sha256.Sum256([]byte(scope.TenantID + ":" + scope.Country + ":" + scope.VendorID + ":" + scope.View))
	return hex.EncodeToString(hash[:])
}
func (service *Service) List(ctx context.Context, scope Scope, rawCursor string, limit int) (Page, error) {
	if scope.View == "" {
		scope.View = "active"
	}
	if scope.View != "active" && scope.View != "history" && scope.View != "all" {
		return Page{}, ErrInvalid
	}
	if err := service.authorize(ctx, scope); err != nil {
		return Page{}, err
	}
	if limit < 1 || limit > 100 {
		return Page{}, ErrInvalid
	}
	var cursor *Cursor
	if rawCursor != "" {
		if len(rawCursor) > 512 {
			return Page{}, ErrInvalid
		}
		data, err := base64.RawURLEncoding.DecodeString(rawCursor)
		if err != nil {
			return Page{}, ErrInvalid
		}
		var value Cursor
		if json.Unmarshal(data, &value) != nil || value.At.IsZero() || uuid.Validate(value.ID) != nil || !validKind(value.Kind) || value.Scope != scopeDigest(scope) {
			return Page{}, ErrInvalid
		}
		cursor = &value
	}
	refs, err := service.repo.List(ctx, scope, cursor, limit+1)
	if err != nil {
		return Page{}, ErrUnavailable
	}
	page := Page{Items: []Item{}}
	if len(refs) > limit {
		last := refs[limit-1]
		encoded, _ := json.Marshal(Cursor{At: last.UpdatedAt, Kind: last.Kind, ID: last.ID, Scope: scopeDigest(scope)})
		page.NextCursor = base64.RawURLEncoding.EncodeToString(encoded)
		refs = refs[:limit]
	}
	for _, ref := range refs {
		item, err := service.get(scope, ref)
		if err != nil {
			return Page{}, err
		}
		page.Items = append(page.Items, item)
	}
	return page, nil
}
func validKind(kind string) bool { return kind == "PRODUCT" || kind == "FOOD" || kind == "SERVICE" }
func (service *Service) get(scope Scope, ref Reference) (Item, error) {
	switch ref.Kind {
	case "PRODUCT":
		value, err := service.productOrder(scope, ref)
		if err != nil {
			return Item{}, err
		}
		return productItem(scope, value)
	case "FOOD":
		value, err := service.meals.Order(foodActor(scope), ref.ID)
		if err != nil {
			return Item{}, err
		}
		return foodItem(value), nil
	case "SERVICE":
		value, err := service.bookings.Get(bookingActor(scope), ref.ID)
		if err != nil {
			return Item{}, err
		}
		if value.Offering.ProviderID != scope.VendorID {
			return Item{}, ErrNotFound
		}
		return bookingItem(value), nil
	}
	return Item{}, ErrInvalid
}
func productScope(scope Scope, ref Reference) order.Scope {
	return order.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: ref.CustomerID}
}
func foodActor(scope Scope) food.Actor {
	return food.Actor{TenantID: scope.TenantID, Country: scope.Country, Subject: scope.VendorID, Roles: []string{"RESTAURANT_VENDOR"}}
}
func bookingActor(scope Scope) booking.Actor {
	return booking.Actor{TenantID: scope.TenantID, Country: scope.Country, Subject: scope.VendorID, Roles: []string{"VENDOR"}}
}
func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

var queueCommandKey = regexp.MustCompile(`^[A-Za-z0-9._:-]{16,128}$`)

func (service *Service) Transition(ctx context.Context, scope Scope, key, kind, id string, revision int64, input Command) (Item, bool, error) {
	scope.View = ""
	if err := service.authorize(ctx, scope); err != nil {
		return Item{}, false, err
	}
	if !queueCommandKey.MatchString(key) || !validKind(kind) || uuid.Validate(id) != nil || revision < 1 || len(input.Reason) > 500 || strings.TrimSpace(input.Reason) != input.Reason {
		return Item{}, false, ErrInvalid
	}
	if input.ShipmentID != "" && (kind != "PRODUCT" || uuid.Validate(input.ShipmentID) != nil) {
		return Item{}, false, ErrInvalid
	}
	if kind == "FOOD" && input.Status == "REJECTED" && utf8.RuneCountInString(input.Reason) < 8 {
		return Item{}, false, ErrInvalid
	}
	if input.Status == "REJECTED" || input.Status == "DECLINED" {
		if utf8.RuneCountInString(input.Reason) < 3 {
			return Item{}, false, ErrInvalid
		}
	}
	if (input.Status == "START" || input.Status == "COMPLETE_WITH_EVIDENCE") && input.Reason != "" {
		return Item{}, false, ErrInvalid
	}
	if input.Status == "START" {
		if kind != "SERVICE" || !regexp.MustCompile(`^[0-9]{6}$`).MatchString(input.OTP) || input.PhotoAssetID != "" {
			return Item{}, false, ErrInvalid
		}
	} else if input.OTP != "" {
		return Item{}, false, ErrInvalid
	}
	if input.Status == "COMPLETE_WITH_EVIDENCE" {
		if kind != "SERVICE" || uuid.Validate(input.PhotoAssetID) != nil {
			return Item{}, false, ErrInvalid
		}
	} else if input.PhotoAssetID != "" {
		return Item{}, false, ErrInvalid
	}
	ref, err := service.repo.Find(ctx, scope, kind, id)
	if err != nil {
		return Item{}, false, err
	}
	// Do not compare current revision/action here: domain idempotency must replay
	// the original result after a successful command followed by an ambiguous timeout.
	hash := sha256.Sum256([]byte(scopeDigest(scope) + ":" + kind + ":" + key))
	commandKey := "vq-" + hex.EncodeToString(hash[:])
	switch kind {
	case "PRODUCT":
		value, err := service.productOrder(scope, ref)
		if err != nil {
			return Item{}, false, err
		}
		_, ownErr := productItem(scope, value)
		if ownErr != nil {
			return Item{}, false, ownErr
		}
		if shipment, exists := order.FindVendorShipment(value, scope.VendorID); exists {
			if input.ShipmentID != "" && input.ShipmentID != shipment.ID {
				return Item{}, false, ErrNotFound
			}
			if !contains([]string{"ACCEPTED", "REJECTED", "PACKING", "READY_FOR_HANDOVER"}, input.Status) {
				return Item{}, false, ErrInvalid
			}
			shipments, supported := service.products.(order.ShipmentOrders)
			if !supported {
				return Item{}, false, ErrUnavailable
			}
			updated, replay, err := shipments.TransitionShipment(productScope(scope, ref), commandKey, id, shipment.ID, revision, order.Status(input.Status), "VENDOR", input.Reason)
			if err != nil {
				return Item{}, false, err
			}
			item, err := productItem(scope, updated)
			return item, replay, err
		}
		if input.ShipmentID != "" {
			return Item{}, false, ErrNotFound
		}
		for _, line := range value.Snapshot.Lines {
			if line.VendorID != scope.VendorID {
				return Item{}, false, ErrConflict
			}
		}

		if !contains([]string{"ACCEPTED", "REJECTED", "PACKING", "READY_FOR_HANDOVER"}, input.Status) {
			return Item{}, false, ErrInvalid
		}
		var updated order.Order
		var replay bool
		if input.Status == "REJECTED" {
			updated, replay, err = service.reject(ctx, productScope(scope, ref), commandKey, id, revision, input.Reason)
		} else {
			updated, replay, err = service.products.Transition(productScope(scope, ref), commandKey, id, revision, order.Status(input.Status), "VENDOR", input.Reason)
		}
		if err != nil {
			return Item{}, false, err
		}
		item, err := productItem(scope, updated)
		return item, replay, err
	case "FOOD":
		if !contains([]string{"ACCEPTED", "REJECTED", "PREPARING", "READY"}, input.Status) {
			return Item{}, false, ErrInvalid
		}
		value, replay, err := service.meals.RestaurantTransition(foodActor(scope), commandKey, id, revision, food.RestaurantTransitionRequest{Status: food.OrderStatus(input.Status), Reason: input.Reason})
		if err != nil {
			return Item{}, false, err
		}
		return foodItem(value), replay, nil
	case "SERVICE":
		var value booking.Booking
		var replay bool
		switch input.Status {
		case "START":
			value, replay, err = service.bookings.Start(bookingActor(scope), commandKey, id, revision, input.OTP)
		case "COMPLETE_WITH_EVIDENCE":
			value, replay, err = service.bookings.Complete(bookingActor(scope), commandKey, id, revision, input.PhotoAssetID)
		default:
			if !contains([]string{"ACCEPTED", "DECLINED", "PROVIDER_EN_ROUTE", "ARRIVED", "START_OTP_REQUIRED", "COMPLETION_EVIDENCE_REQUIRED"}, input.Status) {
				return Item{}, false, ErrInvalid
			}
			value, replay, err = service.bookings.ProviderTransition(bookingActor(scope), commandKey, id, revision, booking.Status(input.Status), input.Reason)
		}
		if err != nil {
			return Item{}, false, err
		}
		if value.Offering.ProviderID != scope.VendorID {
			return Item{}, false, ErrNotFound
		}
		return bookingItem(value), replay, nil
	}
	return Item{}, false, ErrInvalid
}
func productItem(scope Scope, value order.Order) (Item, error) {
	item := Item{ID: value.ID, Kind: "PRODUCT", Revision: value.Revision, Status: string(value.Status), Title: "Product order", CustomerLabel: "Customer", Total: order.Money{Currency: value.Snapshot.Total.Currency}, AllowedActions: []string{}, Lines: []Line{}, UpdatedAt: value.UpdatedAt}
	owned := 0
	for _, line := range value.Snapshot.Lines {
		if line.VendorID != scope.VendorID {
			continue
		}
		owned++
		item.Lines = append(item.Lines, Line{Name: line.ItemName, Variant: line.VariantName, Quantity: line.Quantity, Options: []string{}})
		amount := line.LineTotal.AmountMinor - line.DiscountMinor
		if value.Snapshot.ProductTaxTreatment == "EXCLUSIVE" {
			if line.TaxMinor > math.MaxInt64-amount {
				return Item{}, ErrUnavailable
			}
			amount += line.TaxMinor
		}
		if amount < 0 || amount > math.MaxInt64-item.Total.AmountMinor {
			return Item{}, ErrUnavailable
		}
		item.Total.AmountMinor += amount
	}
	if owned == 0 {
		return Item{}, ErrNotFound
	}
	snapshot := value.Snapshot
	hosted := scope.Country == "IN" && snapshot.PaymentMethod == "RAZORPAY" || scope.Country == "NG" && snapshot.PaymentMethod == "PAYSTACK"
	wallet := snapshot.PaymentMethod == "WALLET" && snapshot.Total.AmountMinor == 0 &&
		(snapshot.WalletApplied.AmountMinor > 0 || snapshot.CashTender != nil && snapshot.CashTender.Amount.AmountMinor > 0)
	carrierEligible := (hosted && snapshot.Total.AmountMinor > 0 || wallet) &&
		(snapshot.FulfillmentMode == "" || snapshot.FulfillmentMode == "STANDARD") && snapshot.QCommerceRoute == nil
	if shipment, exists := order.FindVendorShipment(value, scope.VendorID); exists {
		item.ShipmentID, item.Revision, item.Status, item.UpdatedAt, item.Total = shipment.ID, shipment.Revision, string(shipment.Status), shipment.UpdatedAt, shipment.Total
		item.carrierEligible = carrierEligible
		item.RefundState = shipment.RefundState
		item.AllowedActions = productActions(shipment.Status)
		return item, nil
	}
	if owned != len(value.Snapshot.Lines) {
		item.Title = "Product order — shipment planning required"
		return item, nil
	}
	item.carrierEligible = carrierEligible
	item.Total = value.Snapshot.Total
	switch value.Status {
	case order.StatusPlaced:
		item.AllowedActions = []string{"ACCEPTED", "REJECTED"}
	case order.StatusAccepted:
		item.AllowedActions = []string{"PACKING"}
	case order.StatusPacking:
		item.AllowedActions = []string{"READY_FOR_HANDOVER"}
	}
	return item, nil
}
func foodItem(value food.Order) Item {
	item := Item{ID: value.ID, Kind: "FOOD", Revision: value.Revision, Status: string(value.Status), Title: "Food order", CustomerLabel: "Customer", Total: order.Money{AmountMinor: value.Total.AmountMinor, Currency: value.Total.Currency}, AllowedActions: []string{}, Lines: []Line{}, UpdatedAt: value.UpdatedAt}
	for _, line := range value.Lines {
		options := make([]string, 0, len(line.Options))
		for _, option := range line.Options {
			options = append(options, option.Name)
		}
		item.Lines = append(item.Lines, Line{Name: line.Name, Quantity: line.Quantity, Options: options, Note: line.Note})
	}
	switch value.Status {
	case food.StatusPendingRestaurant:
		if value.Payment.Status == "CAPTURED" || value.Payment.Status == "RECONCILED" {
			item.AllowedActions = []string{"ACCEPTED", "REJECTED"}
		}
	case food.StatusAccepted:
		item.AllowedActions = []string{"PREPARING"}
	case food.StatusPreparing:
		item.AllowedActions = []string{"READY"}
	}
	return item
}
func bookingItem(value booking.Booking) Item {
	start := value.Slot.StartsAt
	item := Item{ID: value.ID, Kind: "SERVICE", Revision: value.Revision, Status: string(value.Status), Title: value.Offering.Name, CustomerLabel: "Customer", Total: order.Money{AmountMinor: value.Price.AmountMinor, Currency: value.Price.Currency}, AllowedActions: []string{}, Lines: []Line{}, StartsAt: &start, UpdatedAt: value.UpdatedAt}
	if booking.ProviderAddressVisible(value.Status) && value.ServiceAddress != nil {
		address := *value.ServiceAddress
		item.ServiceAddress = &address
	}
	switch value.Status {
	case booking.StatusRequested:
		item.AllowedActions = []string{"ACCEPTED", "DECLINED"}
	case booking.StatusAccepted:
		item.AllowedActions = []string{"PROVIDER_EN_ROUTE"}
	case booking.StatusProviderEnRoute:
		item.AllowedActions = []string{"ARRIVED"}
	case booking.StatusArrived:
		item.AllowedActions = []string{"START_OTP_REQUIRED"}
	case booking.StatusStartOTPRequired:
		item.AllowedActions = []string{"START"}
	case booking.StatusInProgress:
		item.AllowedActions = []string{"COMPLETION_EVIDENCE_REQUIRED"}
	case booking.StatusCompletionEvidenceRequired:
		item.AllowedActions = []string{"COMPLETE_WITH_EVIDENCE"}
	}
	if booking.ProviderAddressVisible(value.Status) && value.ServiceAddress == nil {
		item.AllowedActions = []string{}
	}
	return item
}

func (service *Service) productOrder(scope Scope, ref Reference) (order.Order, error) {
	if materializer, supported := service.products.(interface {
		EnsureShipments(order.Scope, string) (order.Order, error)
	}); supported {
		return materializer.EnsureShipments(productScope(scope, ref), ref.ID)
	}
	return service.products.Get(productScope(scope, ref), ref.ID)
}
func productActions(status order.Status) []string {
	switch status {
	case order.StatusPlaced:
		return []string{"ACCEPTED", "REJECTED"}
	case order.StatusAccepted:
		return []string{"PACKING"}
	case order.StatusPacking:
		return []string{"READY_FOR_HANDOVER"}
	default:
		return []string{}
	}
}
