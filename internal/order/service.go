package order

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
)

type replayRecord struct {
	fingerprint string
	value       Order
}

type Service struct {
	clock              func() time.Time
	notifier           Notifier
	mu                 sync.Mutex
	orders             map[string]Order
	requests           map[string]replayRecord
	notifications      map[string]Notification
	rejections         map[string]memoryRejection
	cancellations      map[string]memoryCancellation
	shipmentRejections map[string]memoryShipmentRejection
	returnRecoveries   map[string]memoryReturnRecovery
}

func NewService(clock func() time.Time) (*Service, error) {
	return NewServiceWithNotifier(clock, nil)
}

func NewServiceWithNotifier(clock func() time.Time, notifier Notifier) (*Service, error) {
	if clock == nil {
		return nil, ErrInvalidRequest
	}
	return &Service{clock: clock, notifier: notifier, orders: map[string]Order{}, requests: map[string]replayRecord{}, notifications: map[string]Notification{}, rejections: map[string]memoryRejection{}, cancellations: map[string]memoryCancellation{}, shipmentRejections: map[string]memoryShipmentRejection{}, returnRecoveries: map[string]memoryReturnRecovery{}}, nil
}

func (service *Service) Create(scope Scope, key string, snapshot CheckoutSnapshot, paymentCaptured bool) (Order, bool, error) {
	return service.createOrder(scope, key, snapshot, paymentCaptured, false)
}
func (service *Service) CreatePending(scope Scope, key string, snapshot CheckoutSnapshot) (Order, bool, error) {
	return service.createOrder(scope, key, snapshot, false, true)
}
func (service *Service) createOrder(scope Scope, idempotencyKey string, snapshot CheckoutSnapshot, paymentCaptured bool, staged bool) (Order, bool, error) {
	if !validScope(scope) || !safeID(idempotencyKey) || len(idempotencyKey) < 16 || !validSnapshot(snapshot) || !validQCommerceScope(scope, snapshot) {
		return Order{}, false, ErrInvalidRequest
	}
	fingerprint := snapshotFingerprint(snapshot, paymentCaptured)
	if staged {
		fingerprint += "\x00STAGED_PENDING"
	}
	requestKey := scopeKey(scope) + "\x00" + idempotencyKey
	service.mu.Lock()
	defer service.mu.Unlock()
	if value, replayed, err := service.replayLocked(requestKey, fingerprint); replayed || err != nil {
		return value, replayed, err
	}
	digest := sha256.Sum256([]byte(requestKey))
	now := service.clock().UTC()
	status := StatusPendingPayment
	if !staged && (paymentCaptured || snapshot.PaymentMethod == "COD") {
		status = StatusPlaced
	}
	value := Order{
		ID: "order-" + hex.EncodeToString(digest[:8]), Revision: 1, Status: status, Snapshot: cloneSnapshot(snapshot),
		AllowedActions: allowedActions(status, nil, nil), Timeline: []TimelineEvent{{Status: status, Actor: "PLATFORM", CreatedAt: now}}, CreatedAt: now, UpdatedAt: now, scope: scope,
	}
	shipments, err := PlanShipments(snapshot, value.ID, status, now)
	if err != nil {
		return Order{}, false, err
	}
	value.Shipments = shipments
	applyPlannedWalletSnapshot(&value)
	service.orders[value.ID] = cloneOrder(value)
	service.requests[requestKey] = replayRecord{fingerprint: fingerprint, value: cloneOrder(value)}
	service.queueNotificationLocked(value)
	return cloneOrder(value), false, nil
}

func (service *Service) Get(scope Scope, orderID string) (Order, error) {
	if !validScope(scope) || !safeID(orderID) {
		return Order{}, ErrInvalidRequest
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	value, exists := service.orders[orderID]
	if !exists || value.scope != scope {
		return Order{}, ErrOrderNotFound
	}
	return cloneOrder(value), nil
}

func (service *Service) List(scope Scope) ([]Order, error) {
	if !validScope(scope) {
		return nil, ErrInvalidRequest
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	values := make([]Order, 0, len(service.orders))
	for _, value := range service.orders {
		if value.scope == scope {
			values = append(values, cloneOrder(value))
		}
	}
	sort.Slice(values, func(i, j int) bool { return values[i].CreatedAt.After(values[j].CreatedAt) })
	return values, nil
}

func (service *Service) Transition(scope Scope, idempotencyKey, orderID string, expectedRevision int64, target Status, actor, reason string) (Order, bool, error) {
	if !validScope(scope) || !validCommand(idempotencyKey, orderID, actor) || expectedRevision < 1 || (reason != "" && (len(reason) > 500 || strings.TrimSpace(reason) != reason)) {
		return Order{}, false, ErrInvalidRequest
	}
	fingerprint := fmt.Sprintf("transition\x00%s\x00%d\x00%s\x00%s\x00%s", orderID, expectedRevision, target, actor, reason)
	return service.mutate(scope, idempotencyKey, fingerprint, orderID, expectedRevision, func(value *Order) error {
		return applyAggregateTransition(value, target, actor, reason, service.clock().UTC())
	})
}

func (service *Service) RequestReturn(scope Scope, idempotencyKey, orderID string, expectedRevision int64, lines []ReturnLine, reason string) (Order, bool, error) {
	normalized, err := normalizeReturn(lines)
	if err != nil || !safeReason(reason) {
		return Order{}, false, ErrInvalidRequest
	}
	fingerprint := fmt.Sprintf("return\x00%s\x00%d\x00%v\x00%s", orderID, expectedRevision, normalized, reason)
	return service.mutate(scope, idempotencyKey, fingerprint, orderID, expectedRevision, func(value *Order) error {
		if len(value.Shipments) == 0 && value.Status != StatusCompleted && value.Status != StatusDeliveredPendingConfirmation && !(value.Snapshot.CashTender != nil && (value.Status == StatusRefunded || value.Status == StatusReturnRejected) && canOpenShipmentReturn(*value)) {
			return ErrInvalidTransition
		}
		if len(value.Shipments) > 0 && !canOpenShipmentReturn(*value) {
			return ErrInvalidTransition
		}
		if err := validateShipmentReturn(*value, normalized); err != nil {
			return err
		}
		refund, err := refundableForOrder(*value, normalized)
		if err != nil {
			return err
		}
		digest := sha256.Sum256([]byte(value.ID + "\x00" + idempotencyKey))
		now := service.clock().UTC()
		syncReturnHistory(value)
		value.Return = &ReturnCase{ID: "return-" + hex.EncodeToString(digest[:8]), Status: StatusReturnRequested, Lines: normalized, Reason: reason, RefundAmount: refund, CreatedAt: now, UpdatedAt: now}
		if len(value.Shipments) == 0 {
			value.Status = StatusReturnRequested
		}
		value.Timeline = append(value.Timeline, TimelineEvent{Status: StatusReturnRequested, Actor: "CUSTOMER", Reason: reason, CreatedAt: now})
		return nil
	})
}

func (service *Service) DecideReturn(scope Scope, idempotencyKey, orderID string, expectedRevision int64, approved bool, reason string) (Order, bool, error) {
	target := StatusReturnRejected
	if approved {
		target = StatusReturnApproved
	}
	fingerprint := fmt.Sprintf("return-decision\x00%s\x00%d\x00%t\x00%s", orderID, expectedRevision, approved, reason)
	return service.mutate(scope, idempotencyKey, fingerprint, orderID, expectedRevision, func(value *Order) error {
		if value.Return == nil || (len(value.Shipments) == 0 && value.Status != StatusReturnRequested) || (len(value.Shipments) > 0 && value.Return.Status != StatusReturnRequested) {
			return ErrInvalidTransition
		}
		now := service.clock().UTC()
		if len(value.Shipments) == 0 {
			value.Status = target
		}
		value.Return.Status = target
		value.Return.UpdatedAt = now
		value.Timeline = append(value.Timeline, TimelineEvent{Status: target, Actor: "ADMIN", Reason: reason, CreatedAt: now})
		return nil
	})
}

func (service *Service) RecordPOD(scope Scope, idempotencyKey, orderID string, expectedRevision int64, proof Proof) (Order, bool, error) {
	if !validProof(proof) {
		return Order{}, false, ErrProofRequired
	}
	fingerprint := fmt.Sprintf("pod\x00%s\x00%d\x00%+v", orderID, expectedRevision, proof)
	return service.mutate(scope, idempotencyKey, fingerprint, orderID, expectedRevision, func(value *Order) error {
		if len(value.Shipments) > 0 || value.Status != StatusOutForDelivery {
			return ErrInvalidTransition
		}
		now := service.clock().UTC()
		copy := proof
		value.Proof = &copy
		value.Status = StatusDeliveredPendingConfirmation
		value.Timeline = append(value.Timeline, TimelineEvent{Status: value.Status, Actor: "RIDER", CreatedAt: now})
		return nil
	})
}

func (service *Service) RecordRefund(scope Scope, idempotencyKey, orderID string, expectedRevision int64, refundReference string, amount Money) (Order, bool, error) {
	if !safeID(refundReference) || !validMoney(amount) {
		return Order{}, false, ErrInvalidRequest
	}
	fingerprint := fmt.Sprintf("refund\x00%s\x00%d\x00%s\x00%d", orderID, expectedRevision, refundReference, amount.AmountMinor)
	return service.mutate(scope, idempotencyKey, fingerprint, orderID, expectedRevision, func(value *Order) error {
		if value.Return == nil || (len(value.Shipments) == 0 && value.Status != StatusReturned) || (len(value.Shipments) > 0 && value.Return.Status != StatusReturned) || amount != value.Return.RefundAmount {
			return ErrInvalidTransition
		}
		now := service.clock().UTC()
		value.Return.RefundReference = refundReference
		value.Return.Status = StatusRefunded
		value.Return.UpdatedAt = now
		if len(value.Shipments) == 0 {
			value.Status = StatusRefunded
		}
		value.Timeline = append(value.Timeline, TimelineEvent{Status: StatusRefunded, Actor: "PLATFORM", CreatedAt: now})
		return nil
	})
}

func (service *Service) Rate(scope Scope, idempotencyKey, orderID string, expectedRevision int64, score int, comment string) (Order, bool, error) {
	if score < 1 || score > 5 || len(comment) > 1000 || strings.TrimSpace(comment) != comment {
		return Order{}, false, ErrInvalidRequest
	}
	fingerprint := fmt.Sprintf("rating\x00%s\x00%d\x00%d\x00%s", orderID, expectedRevision, score, comment)
	return service.mutate(scope, idempotencyKey, fingerprint, orderID, expectedRevision, func(value *Order) error {
		if value.Status != StatusCompleted || value.Rating != nil {
			return ErrInvalidTransition
		}
		value.Rating = &Rating{Score: score, Comment: comment, CreatedAt: service.clock().UTC()}
		return nil
	})
}

func (service *Service) mutate(scope Scope, idempotencyKey, fingerprint, orderID string, expectedRevision int64, apply func(*Order) error) (Order, bool, error) {
	if !validScope(scope) || !safeID(idempotencyKey) || len(idempotencyKey) < 16 || !safeID(orderID) || expectedRevision < 1 {
		return Order{}, false, ErrInvalidRequest
	}
	requestKey := scopeKey(scope) + "\x00" + idempotencyKey
	service.mu.Lock()
	defer service.mu.Unlock()
	if value, replayed, err := service.replayLocked(requestKey, fingerprint); replayed || err != nil {
		return value, replayed, err
	}
	value, exists := service.orders[orderID]
	if !exists || value.scope != scope {
		return Order{}, false, ErrOrderNotFound
	}
	if value.Revision != expectedRevision {
		return Order{}, false, ErrRevisionConflict
	}
	if err := apply(&value); err != nil {
		return Order{}, false, err
	}
	syncReturnHistory(&value)
	value.Revision++
	value.UpdatedAt = service.clock().UTC()
	value.AllowedActions = orderActions(value)
	service.orders[orderID] = cloneOrder(value)
	service.queueReturnRecoveryLocked(value)
	service.queueRejectionLocked(value)
	service.queueCancellationLocked(value)
	service.requests[requestKey] = replayRecord{fingerprint: fingerprint, value: cloneOrder(value)}
	service.queueNotificationLocked(value)
	return cloneOrder(value), false, nil
}

// ProcessNotifications drains durable order-notification intents. A provider
// failure never rolls back an accepted order transition; the intent remains
// pending and can be retried safely by a worker.
func (service *Service) ProcessNotifications(ctx context.Context, limit int) (int, error) {
	if service.notifier == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalidRequest
	}
	service.mu.Lock()
	ids := make([]string, 0, len(service.notifications))
	for id, value := range service.notifications {
		if value.DeliveredAt == nil {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	if len(ids) > limit {
		ids = ids[:limit]
	}
	service.mu.Unlock()
	delivered := 0
	for _, id := range ids {
		service.mu.Lock()
		value := service.notifications[id]
		if value.DeliveredAt != nil {
			service.mu.Unlock()
			continue
		}
		value.Attempts++
		service.notifications[id] = value
		service.mu.Unlock()
		if err := service.notifier.Send(ctx, value); err != nil {
			service.mu.Lock()
			value = service.notifications[id]
			value.LastError = "NOTIFICATION_PROVIDER_FAILED"
			service.notifications[id] = value
			service.mu.Unlock()
			continue
		}
		now := service.clock().UTC()
		service.mu.Lock()
		value = service.notifications[id]
		value.DeliveredAt, value.LastError = &now, ""
		service.notifications[id] = value
		service.mu.Unlock()
		delivered++
	}
	return delivered, nil
}

func (service *Service) PendingNotifications(scope Scope) ([]Notification, error) {
	if !validScope(scope) {
		return nil, ErrInvalidRequest
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	result := []Notification{}
	for _, value := range service.notifications {
		if value.TenantID == scope.TenantID && value.Country == scope.Country && value.CustomerID == scope.CustomerID && value.DeliveredAt == nil {
			result = append(result, value)
		}
	}
	sort.Slice(result, func(left, right int) bool { return result[left].CreatedAt.Before(result[right].CreatedAt) })
	return result, nil
}

func (service *Service) queueNotificationLocked(value Order) {
	id := fmt.Sprintf("order-notification-%s-%d", value.ID, value.Revision)
	if _, exists := service.notifications[id]; exists {
		return
	}
	service.notifications[id] = Notification{ID: id, TenantID: value.scope.TenantID, Country: value.scope.Country, CustomerID: value.scope.CustomerID, OrderID: value.ID, Status: value.Status, Revision: value.Revision, CreatedAt: service.clock().UTC()}
}

func (service *Service) replayLocked(key, fingerprint string) (Order, bool, error) {
	replay, exists := service.requests[key]
	if !exists {
		return Order{}, false, nil
	}
	if replay.fingerprint != fingerprint {
		return Order{}, false, ErrIdempotencyConflict
	}
	return cloneOrder(replay.value), true, nil
}

func canTransition(current, target Status, actor string) bool {
	allowed := map[Status]map[Status]string{
		StatusPendingPayment:   {StatusPlaced: "PLATFORM", StatusCancelRequested: "CUSTOMER", StatusCancelled: "PLATFORM"},
		StatusPlaced:           {StatusAccepted: "VENDOR", StatusRejected: "VENDOR", StatusCancelRequested: "CUSTOMER"},
		StatusAccepted:         {StatusPacking: "VENDOR", StatusCancelRequested: "CUSTOMER"},
		StatusPacking:          {StatusReadyForHandover: "VENDOR", StatusCancelRequested: "CUSTOMER"},
		StatusReadyForHandover: {StatusAssigned: "PLATFORM"}, StatusAssigned: {StatusPickedUp: "RIDER"},
		StatusPickedUp: {StatusOutForDelivery: "RIDER"}, StatusDeliveredPendingConfirmation: {StatusCompleted: "CUSTOMER"},
		StatusCancelRequested: {StatusCancelled: "PLATFORM"}, StatusReturnApproved: {StatusReturned: "PLATFORM"},
	}
	required, exists := allowed[current][target]
	return exists && required == actor
}

func allowedActions(status Status, returnCase *ReturnCase, rating *Rating) []string {
	switch status {
	case StatusRejected:
		return []string{"VIEW_REFUND", "CONTACT_SUPPORT"}
	case StatusPendingPayment:
		return []string{"CHECK_PAYMENT", "RETRY_PAYMENT", "CANCEL"}
	case StatusPlaced, StatusAccepted, StatusPacking:
		return []string{"VIEW_TRACKING", "REQUEST_CANCELLATION", "CONTACT_SUPPORT"}
	case StatusReadyForHandover, StatusAssigned, StatusPickedUp, StatusOutForDelivery:
		return []string{"VIEW_TRACKING", "CONTACT_RIDER", "CONTACT_SUPPORT"}
	case StatusDeliveredPendingConfirmation:
		return []string{"CONFIRM_DELIVERY", "REQUEST_RETURN", "REPORT_ISSUE"}
	case StatusCompleted:
		actions := []string{"VIEW_RECEIPT", "REQUEST_RETURN"}
		if rating == nil {
			actions = append(actions, "RATE_ORDER")
		}
		return actions
	case StatusReturnRequested, StatusReturnApproved, StatusReturned:
		return []string{"VIEW_RETURN", "CONTACT_SUPPORT"}
	case StatusReturnRejected:
		return []string{"VIEW_RETURN", "APPEAL_RETURN", "CONTACT_SUPPORT"}
	case StatusRefunded:
		return []string{"VIEW_REFUND", "VIEW_RECEIPT"}
	default:
		_ = returnCase
		return []string{"VIEW_DETAILS", "CONTACT_SUPPORT"}
	}
}

func validSnapshot(value CheckoutSnapshot) bool {
	if !validCashTender(value, true) || !validQCommerceSnapshot(value) {
		return false
	}
	if value.WalletAllocationVersion != "" {
		if value.WalletAllocationVersion != WalletAllocationPerUnit || value.WalletPointValueMinor < 1 || value.WalletApplied.AmountMinor < 0 || value.WalletApplied.AmountMinor%value.WalletPointValueMinor != 0 {
			return false
		}
		allocated, err := AllocateWalletPoints(value.Lines, value.WalletApplied.AmountMinor/value.WalletPointValueMinor, value.WalletPointValueMinor, value.ProductTaxTreatment)
		if err != nil {
			return false
		}
		for i := range allocated {
			if allocated[i].WalletPoints != value.Lines[i].WalletPoints {
				return false
			}
		}
	}
	if value.CartRevision < 0 || len(value.Lines) == 0 || !safeID(value.Address.AddressID) || !safeID(value.Delivery.SlotID) || !value.Delivery.WindowEnd.After(value.Delivery.WindowStart) || !safeID(value.PricingPolicyVersion) || !safeID(value.CommercialPolicyVersion) || !safeID(value.ReservationID) || !safeID(value.PaymentID) || !safeID(value.PaymentMethod) || (value.ProductTaxTreatment != "INCLUSIVE" && value.ProductTaxTreatment != "EXCLUSIVE") {
		return false
	}
	for _, money := range []Money{value.Subtotal, value.Discount, value.Tax, value.Fees, value.ProductTax, value.PlatformFee, value.PlatformFeeTax, value.DeliveryFee, value.MarketplaceCommission, value.WalletRedemptionLimit, value.WalletApplied, value.Total, value.Delivery.Fee} {
		if !validMoney(money) || money.Currency != value.Total.Currency {
			return false
		}
	}
	var subtotal, productTax, commission int64
	for _, line := range value.Lines {
		lineAmount, amountOK := checkedMultiply(line.UnitPrice.AmountMinor, int64(line.Quantity))
		if !safeID(line.VariantID) || !safeID(line.ItemID) || !safeID(line.VendorID) || !safeID(line.VendorTier) || line.Quantity < 1 || !validMoney(line.UnitPrice) || !validMoney(line.LineTotal) || !amountOK || line.LineTotal.AmountMinor != lineAmount || line.TaxMinor < 0 || line.DiscountMinor < 0 || line.DiscountMinor > line.LineTotal.AmountMinor || line.CommissionBasisPoints < 0 || line.CommissionBasisPoints > 10000 || line.WalletRedemptionBasisPoints < 0 || line.WalletRedemptionBasisPoints > 10000 || line.CommissionMinor < 0 || (line.CommercialRuleSource != "PLAN_DEFAULT" && line.CommercialRuleSource != "VENDOR_OVERRIDE" && line.CommercialRuleSource != "PRODUCT_OVERRIDE") {
			return false
		}
		expectedCommission, amountOK := checkedBasisPoints(line.LineTotal.AmountMinor, line.CommissionBasisPoints)
		if !amountOK || line.CommissionMinor != expectedCommission {
			return false
		}
		if subtotal, amountOK = checkedAdd(subtotal, line.LineTotal.AmountMinor); !amountOK {
			return false
		}
		if productTax, amountOK = checkedAdd(productTax, line.TaxMinor); !amountOK {
			return false
		}
		if commission, amountOK = checkedAdd(commission, line.CommissionMinor); !amountOK {
			return false
		}
	}
	chargedProductTax := value.ProductTax.AmountMinor
	if value.ProductTaxTreatment == "INCLUSIVE" {
		chargedProductTax = 0
	}
	fees, feesOK := checkedAdd(value.PlatformFee.AmountMinor, value.DeliveryFee.AmountMinor)
	tax, taxOK := checkedAdd(chargedProductTax, value.PlatformFeeTax.AmountMinor)
	if !feesOK || !taxOK || value.Discount.AmountMinor > value.Subtotal.AmountMinor || value.WalletApplied.AmountMinor > value.WalletRedemptionLimit.AmountMinor {
		return false
	}
	total, totalOK := checkedAdd(value.Subtotal.AmountMinor-value.Discount.AmountMinor, value.Tax.AmountMinor)
	if totalOK {
		total, totalOK = checkedAdd(total, value.Fees.AmountMinor)
	}
	if !totalOK || value.WalletApplied.AmountMinor > total {
		return false
	}
	total -= value.WalletApplied.AmountMinor
	if value.CashTender != nil {
		if value.CashTender.Amount.AmountMinor > total {
			return false
		}
		total -= value.CashTender.Amount.AmountMinor
	}
	return subtotal == value.Subtotal.AmountMinor && productTax == chargedProductTax && commission == value.MarketplaceCommission.AmountMinor &&
		value.DeliveryFee == value.Delivery.Fee && value.Fees.AmountMinor == fees && value.Tax.AmountMinor == tax && value.Total.AmountMinor == total
}

func checkedAdd(left, right int64) (int64, bool) {
	if left < 0 || right < 0 || right > math.MaxInt64-left {
		return 0, false
	}
	return left + right, true
}

func checkedMultiply(left, right int64) (int64, bool) {
	if left < 0 || right < 0 || (left != 0 && right > math.MaxInt64/left) {
		return 0, false
	}
	return left * right, true
}

func checkedBasisPoints(amount, basisPoints int64) (int64, bool) {
	if amount < 0 || basisPoints < 0 || basisPoints > 10000 || (basisPoints != 0 && amount > (math.MaxInt64-5000)/basisPoints) {
		return 0, false
	}
	return (amount*basisPoints + 5000) / 10000, true
}

func refundable(snapshot CheckoutSnapshot, lines []ReturnLine) (Money, error) {
	return refundableWithPrior(snapshot, lines, nil)
}

func normalizeReturn(lines []ReturnLine) ([]ReturnLine, error) {
	if len(lines) == 0 || len(lines) > 100 {
		return nil, ErrInvalidRequest
	}
	values := map[string]int{}
	for _, line := range lines {
		if !safeID(line.VariantID) || line.Quantity < 1 || line.Quantity > 999 {
			return nil, ErrInvalidRequest
		}
		values[line.VariantID] += line.Quantity
	}
	ids := make([]string, 0, len(values))
	for id := range values {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	result := make([]ReturnLine, 0, len(ids))
	for _, id := range ids {
		result = append(result, ReturnLine{VariantID: id, Quantity: values[id]})
	}
	return result, nil
}

func validProof(value Proof) bool {
	return safeID(value.PolicyVersion) && (safeID(value.PhotoAssetID) || value.OTPVerified || (!value.SignedAt.IsZero() && safeReason(value.RecipientName)))
}
func validCommand(key, orderID, actor string) bool {
	return safeID(key) && len(key) >= 16 && safeID(orderID) && (actor == "CUSTOMER" || actor == "VENDOR" || actor == "RIDER" || actor == "PLATFORM" || actor == "ADMIN")
}
func validMoney(value Money) bool {
	return value.AmountMinor >= 0 && len(value.Currency) == 3 && strings.ToUpper(value.Currency) == value.Currency
}
func validScope(scope Scope) bool {
	return safeID(scope.TenantID) && safeID(scope.CustomerID) && len(scope.Country) == 2 && strings.ToUpper(scope.Country) == scope.Country
}
func safeReason(value string) bool {
	return value != "" && len(value) <= 500 && strings.TrimSpace(value) == value
}
func safeID(value string) bool {
	if value == "" || len(value) > 128 || strings.TrimSpace(value) != value {
		return false
	}
	for _, character := range value {
		if (character < 'A' || character > 'Z') && (character < 'a' || character > 'z') && (character < '0' || character > '9') && !strings.ContainsRune("._:-", character) {
			return false
		}
	}
	return true
}
func scopeKey(scope Scope) string {
	return scope.TenantID + "\x00" + scope.Country + "\x00" + scope.CustomerID
}
func snapshotFingerprint(value CheckoutSnapshot, paid bool) string {
	// Preserve pre-shipment successful creation receipts when the historical
	// snapshot had no wallet denomination. New nonzero values remain bound.
	var formatted strings.Builder
	formatted.WriteByte('{')
	typeOf, fields := reflect.TypeOf(value), reflect.ValueOf(value)
	first := true
	for i := 0; i < fields.NumField(); i++ {
		name := typeOf.Field(i).Name
		if name == "CashTender" && value.CashTender == nil {
			continue
		}
		if name == "QCommerceRoute" && value.QCommerceRoute == nil || name == "FulfillmentMode" && (value.FulfillmentMode == "" || value.FulfillmentMode == "STANDARD") {
			continue
		}
		if name == "WalletPointValueMinor" && value.WalletPointValueMinor == 0 {
			continue
		}
		if (name == "CheckoutReference" || name == "WalletAllocationVersion") && fields.Field(i).Kind() == reflect.String && fields.Field(i).String() == "" {
			continue
		}
		if !first {
			formatted.WriteByte(' ')
		}
		first = false
		if name == "Lines" {
			formatted.WriteString("Lines:[")
			for index, line := range value.Lines {
				if index > 0 {
					formatted.WriteByte(' ')
				}
				formatted.WriteByte('{')
				lineType, lineFields := reflect.TypeOf(line), reflect.ValueOf(line)
				firstLine := true
				for j := 0; j < lineFields.NumField(); j++ {
					fieldName := lineType.Field(j).Name
					if fieldName == "WalletPoints" && line.WalletPoints == 0 {
						continue
					}
					if !firstLine {
						formatted.WriteByte(' ')
					}
					firstLine = false
					_, _ = fmt.Fprintf(&formatted, "%s:%+v", fieldName, lineFields.Field(j).Interface())
				}
				formatted.WriteByte('}')
			}
			formatted.WriteByte(']')
			continue
		}
		_, _ = fmt.Fprintf(&formatted, "%s:%+v", name, fields.Field(i).Interface())
	}
	formatted.WriteByte('}')
	return fmt.Sprintf("%s\x00%t", formatted.String(), paid)
}

func cloneSnapshot(value CheckoutSnapshot) CheckoutSnapshot {
	value.QCommerceRoute = cloneQCommerceRoute(value.QCommerceRoute)
	value.CashTender = cloneCashTender(value.CashTender)
	value.Lines = append([]LineSnapshot(nil), value.Lines...)
	return value
}
func cloneOrder(value Order) Order {
	if value.Returns != nil {
		history := make([]ReturnCase, len(value.Returns))
		for i := range value.Returns {
			history[i] = cloneReturnCase(value.Returns[i])
		}
		value.Returns = history
	}
	if value.Shipments != nil {
		shipments := make([]Shipment, len(value.Shipments))
		for i := range value.Shipments {
			shipments[i] = cloneShipment(value.Shipments[i])
		}
		value.Shipments = shipments
	}
	value.Snapshot = cloneSnapshot(value.Snapshot)
	value.AllowedActions = append([]string(nil), value.AllowedActions...)
	value.Timeline = append([]TimelineEvent(nil), value.Timeline...)
	if value.Proof != nil {
		copy := *value.Proof
		value.Proof = &copy
	}
	if value.Return != nil {
		copy := *value.Return
		copy.Lines = append([]ReturnLine(nil), value.Return.Lines...)
		value.Return = &copy
	}
	if value.Rating != nil {
		copy := *value.Rating
		value.Rating = &copy
	}
	return value
}
