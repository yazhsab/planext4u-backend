package order

import (
	"context"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Shipment is one merchant's immutable commercial allocation and independent
// fulfillment state. Total is gross; AmountDue excludes allocated wallet points.
type Shipment struct {
	CashWalletApplied     *Money          `json:"cash_wallet_applied,omitempty"`
	RefundState           string          `json:"refund_state,omitempty"`
	ID                    string          `json:"id"`
	VendorID              string          `json:"vendor_id"`
	Revision              int64           `json:"revision"`
	Status                Status          `json:"status"`
	Lines                 []LineSnapshot  `json:"lines"`
	Subtotal              Money           `json:"subtotal"`
	Discount              Money           `json:"discount"`
	ProductTax            Money           `json:"product_tax"`
	PlatformFee           Money           `json:"platform_fee"`
	PlatformFeeTax        Money           `json:"platform_fee_tax"`
	DeliveryFee           Money           `json:"delivery_fee"`
	MarketplaceCommission Money           `json:"marketplace_commission"`
	WalletApplied         Money           `json:"wallet_applied"`
	WalletPoints          int64           `json:"wallet_points"`
	AmountDue             Money           `json:"amount_due"`
	Total                 Money           `json:"total"`
	AllowedActions        []string        `json:"allowed_actions"`
	Timeline              []TimelineEvent `json:"timeline"`
	Proof                 *Proof          `json:"proof,omitempty"`
	CreatedAt             time.Time       `json:"created_at"`
	UpdatedAt             time.Time       `json:"updated_at"`
}

type ShipmentOrders interface {
	GetShipment(Scope, string, string) (Shipment, error)
	TransitionShipment(Scope, string, string, string, int64, Status, string, string) (Order, bool, error)
	RecordShipmentPOD(Scope, string, string, string, int64, Proof) (Order, bool, error)
}

// AllocateShipmentMoney distributes indivisible units exactly, using stable
// vendor ordering and largest remainders. It never uses floating point or an
// overflowing amount*weight intermediate.
func AllocateShipmentMoney(amount int64, weights []int64) ([]int64, error) {
	if amount < 0 || len(weights) == 0 {
		return nil, ErrInvalidRequest
	}
	sum := new(big.Int)
	for _, weight := range weights {
		if weight < 0 {
			return nil, ErrInvalidRequest
		}
		sum.Add(sum, big.NewInt(weight))
	}
	if sum.Sign() == 0 {
		weights = make([]int64, len(weights))
		for i := range weights {
			weights[i] = 1
		}
		sum.SetInt64(int64(len(weights)))
	}
	values := make([]int64, len(weights))
	remainders := make([]*big.Int, len(weights))
	left := amount
	for i, weight := range weights {
		product := new(big.Int).Mul(big.NewInt(amount), big.NewInt(weight))
		q, r := new(big.Int), new(big.Int)
		q.QuoRem(product, sum, r)
		values[i] = q.Int64()
		remainders[i] = r
		left -= values[i]
	}
	indices := make([]int, len(weights))
	for i := range indices {
		indices[i] = i
	}
	sort.SliceStable(indices, func(i, j int) bool { return remainders[indices[i]].Cmp(remainders[indices[j]]) > 0 })
	for i := int64(0); i < left; i++ {
		values[indices[int(i)]]++
	}
	return values, nil
}

// PlanShipments is shared by checkout validation and order creation. Single
// merchant orders retain the existing aggregate lifecycle for compatibility.
func PlanShipments(snapshot CheckoutSnapshot, orderID string, status Status, now time.Time) ([]Shipment, error) {
	if !validCashTender(snapshot, false) {
		return nil, ErrInvalidRequest
	}
	vendorsOnly := map[string]bool{}
	for _, line := range snapshot.Lines {
		vendorsOnly[line.VendorID] = true
	}
	if len(vendorsOnly) < 2 {
		return nil, nil
	}
	if snapshot.WalletPointValueMinor < 0 {
		return nil, ErrInvalidRequest
	}
	if snapshot.WalletAllocationVersion != "" && snapshot.WalletAllocationVersion != WalletAllocationPerUnit {
		return nil, ErrInvalidRequest
	}
	if snapshot.WalletApplied.AmountMinor > 0 {
		if snapshot.WalletPointValueMinor < 1 || snapshot.WalletApplied.AmountMinor%snapshot.WalletPointValueMinor != 0 {
			return nil, ErrInvalidRequest
		}
		allocated, err := AllocateWalletPoints(snapshot.Lines, snapshot.WalletApplied.AmountMinor/snapshot.WalletPointValueMinor, snapshot.WalletPointValueMinor, snapshot.ProductTaxTreatment)
		if err != nil {
			return nil, err
		}
		if snapshot.WalletAllocationVersion == WalletAllocationPerUnit {
			for i := range allocated {
				if allocated[i].WalletPoints != snapshot.Lines[i].WalletPoints {
					return nil, ErrInvalidRequest
				}
			}
		}
		snapshot.Lines = allocated
	} else {
		snapshot.Lines = append([]LineSnapshot(nil), snapshot.Lines...)
		for i := range snapshot.Lines {
			if snapshot.WalletAllocationVersion == WalletAllocationPerUnit && snapshot.Lines[i].WalletPoints != 0 {
				return nil, ErrInvalidRequest
			}
			snapshot.Lines[i].WalletPoints = 0
		}
	}
	byVendor := map[string][]LineSnapshot{}
	for _, line := range snapshot.Lines {
		byVendor[line.VendorID] = append(byVendor[line.VendorID], line)
	}
	if len(byVendor) < 2 {
		return nil, nil
	}
	vendors := make([]string, 0, len(byVendor))
	for vendor := range byVendor {
		vendors = append(vendors, vendor)
	}
	sort.Strings(vendors)
	shipments := make([]Shipment, len(vendors))
	weights := make([]int64, len(vendors))
	currency := snapshot.Total.Currency
	money := func(amount int64) Money { return Money{AmountMinor: amount, Currency: currency} }
	for i, vendor := range vendors {
		s := Shipment{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("order-shipment:"+orderID+":"+vendor)).String(), VendorID: vendor, Revision: 1, Status: status, Lines: append([]LineSnapshot(nil), byVendor[vendor]...), CreatedAt: now, UpdatedAt: now, Timeline: []TimelineEvent{{Status: status, Actor: "PLATFORM", CreatedAt: now}}}
		var subtotal, discount, tax, commission int64
		for _, line := range s.Lines {
			var ok bool
			if subtotal, ok = checkedAdd(subtotal, line.LineTotal.AmountMinor); !ok {
				return nil, ErrInvalidRequest
			}
			if discount, ok = checkedAdd(discount, line.DiscountMinor); !ok {
				return nil, ErrInvalidRequest
			}
			if snapshot.ProductTaxTreatment == "EXCLUSIVE" {
				if tax, ok = checkedAdd(tax, line.TaxMinor); !ok {
					return nil, ErrInvalidRequest
				}
			}
			if commission, ok = checkedAdd(commission, line.CommissionMinor); !ok {
				return nil, ErrInvalidRequest
			}
		}
		if discount > subtotal {
			return nil, ErrInvalidRequest
		}
		s.Subtotal, s.Discount, s.ProductTax, s.MarketplaceCommission = money(subtotal), money(discount), money(tax), money(commission)
		weight, ok := checkedAdd(subtotal-discount, tax)
		if !ok {
			return nil, ErrInvalidRequest
		}
		weights[i] = weight
		s.AllowedActions = shipmentActions(status)
		shipments[i] = s
	}
	fees, err := AllocateShipmentMoney(snapshot.PlatformFee.AmountMinor, weights)
	if err != nil {
		return nil, err
	}
	feeTaxes, err := AllocateShipmentMoney(snapshot.PlatformFeeTax.AmountMinor, weights)
	if err != nil {
		return nil, err
	}
	delivery, err := AllocateShipmentMoney(snapshot.DeliveryFee.AmountMinor, weights)
	if err != nil {
		return nil, err
	}
	grossWeights := make([]int64, len(shipments))
	var totalGross int64
	for i := range shipments {
		s := &shipments[i]
		s.PlatformFee, s.PlatformFeeTax, s.DeliveryFee = money(fees[i]), money(feeTaxes[i]), money(delivery[i])
		gross := weights[i]
		for _, amount := range []int64{fees[i], feeTaxes[i], delivery[i]} {
			var ok bool
			gross, ok = checkedAdd(gross, amount)
			if !ok {
				return nil, ErrInvalidRequest
			}
		}
		var ok bool
		totalGross, ok = checkedAdd(totalGross, gross)
		if !ok {
			return nil, ErrInvalidRequest
		}
		grossWeights[i] = gross
		s.Total = money(gross)
	}
	cashMinor := int64(0)
	if snapshot.CashTender != nil {
		cashMinor = snapshot.CashTender.Amount.AmountMinor
	}
	if totalGross-snapshot.WalletApplied.AmountMinor-cashMinor != snapshot.Total.AmountMinor {
		return nil, ErrInvalidRequest
	}
	for i := range shipments {
		s := &shipments[i]
		for _, line := range s.Lines {
			var ok bool
			s.WalletPoints, ok = checkedAdd(s.WalletPoints, line.WalletPoints)
			if !ok {
				return nil, ErrInvalidRequest
			}
		}
		applied, ok := checkedMultiply(s.WalletPoints, snapshot.WalletPointValueMinor)
		if !ok || applied > s.Total.AmountMinor {
			return nil, ErrInvalidRequest
		}
		s.WalletApplied = money(applied)
		cash, err := CashTenderForVendor(snapshot, s.VendorID)
		if err != nil || cash > s.Total.AmountMinor-applied {
			return nil, ErrInvalidRequest
		}
		if snapshot.CashTender != nil {
			amount := money(cash)
			s.CashWalletApplied = &amount
		}
		s.AmountDue = money(s.Total.AmountMinor - applied - cash)
	}
	return shipments, nil
}

func shipmentActions(status Status) []string {
	switch status {
	case StatusRejected:
		return []string{"VIEW_REFUND", "CONTACT_SUPPORT"}
	case StatusDeliveredPendingConfirmation:
		return []string{"CONFIRM_DELIVERY", "REPORT_ISSUE"}
	case StatusCompleted:
		return []string{"VIEW_RECEIPT", "CONTACT_SUPPORT"}
	case StatusAssigned, StatusPickedUp, StatusOutForDelivery:
		return []string{"VIEW_TRACKING", "CONTACT_RIDER", "CONTACT_SUPPORT"}
	case StatusPendingPayment:
		return []string{"CHECK_PAYMENT"}
	case StatusCancelled:
		return []string{"VIEW_DETAILS", "CONTACT_SUPPORT"}
	default:
		return []string{"VIEW_TRACKING", "CONTACT_SUPPORT"}
	}
}

func orderActions(value Order) []string {
	actions := allowedActions(value.Status, value.Return, value.Rating)
	if len(value.Shipments) == 0 {
		if value.Snapshot.CashTender != nil && (value.Status == StatusRefunded || value.Status == StatusReturnRejected) && canOpenShipmentReturn(value) {
			for _, quantity := range shipmentReturnQuantities(value) {
				if quantity > 0 {
					actions = append(actions, "REQUEST_RETURN")
					break
				}
			}
		}
		return actions
	}
	cancellable := true
	for _, s := range value.Shipments {
		rank := shipmentRank(s.Status)
		if rank < 0 || rank > shipmentRank(StatusPacking) {
			cancellable = false
		}
	}
	activeReturn := !canOpenShipmentReturn(value)
	result := make([]string, 0, len(actions)+2)
	for _, action := range actions {
		if action == "CONTACT_RIDER" {
			continue
		}
		if action == "REQUEST_CANCELLATION" && !cancellable {
			continue
		}
		if action == "REQUEST_RETURN" {
			continue
		}
		result = append(result, action)
	}
	if activeReturn {
		result = append(result, "VIEW_RETURN")
	} else {
		for _, quantity := range shipmentReturnQuantities(value) {
			if quantity > 0 {
				result = append(result, "REQUEST_RETURN")
				break
			}
		}
	}
	return result
}

func shipmentIndex(value Order, id string) int {
	for i := range value.Shipments {
		if value.Shipments[i].ID == id {
			return i
		}
	}
	return -1
}
func FindVendorShipment(value Order, vendor string) (Shipment, bool) {
	for _, shipment := range value.Shipments {
		if shipment.VendorID == vendor {
			return cloneShipment(shipment), true
		}
	}
	return Shipment{}, false
}
func cloneShipment(value Shipment) Shipment {
	if value.CashWalletApplied != nil {
		copy := *value.CashWalletApplied
		value.CashWalletApplied = &copy
	}
	value.Lines = append([]LineSnapshot(nil), value.Lines...)
	value.Timeline = append([]TimelineEvent(nil), value.Timeline...)
	value.AllowedActions = append([]string(nil), value.AllowedActions...)
	if value.Proof != nil {
		copy := *value.Proof
		value.Proof = &copy
	}
	return value
}

func shipmentRank(status Status) int {
	switch status {
	case StatusPendingPayment:
		return 0
	case StatusPlaced:
		return 1
	case StatusAccepted:
		return 2
	case StatusPacking:
		return 3
	case StatusReadyForHandover:
		return 4
	case StatusAssigned:
		return 5
	case StatusPickedUp:
		return 6
	case StatusOutForDelivery:
		return 7
	case StatusDeliveredPendingConfirmation:
		return 8
	case StatusCompleted:
		return 9
	}
	return -1
}
func aggregateShipments(value *Order, now time.Time) {
	if len(value.Shipments) == 0 {
		return
	}
	selected := StatusCompleted
	rank := 10
	rejected := 0
	cancelled := 0
	for _, shipment := range value.Shipments {
		if shipment.Status == StatusRejected {
			rejected++
			continue
		}
		if shipment.Status == StatusCancelled {
			cancelled++
			continue
		}
		r := shipmentRank(shipment.Status)
		if r < 0 {
			selected = shipment.Status
			rank = -1
			break
		}
		if r < rank {
			rank = r
			selected = shipment.Status
		}
	}
	if rejected+cancelled == len(value.Shipments) {
		selected = StatusRejected
		if cancelled > 0 {
			selected = StatusCancelled
		}
	}
	if value.Status != selected {
		value.Status = selected
		value.Timeline = append(value.Timeline, TimelineEvent{Status: selected, Actor: "PLATFORM", Reason: "Merchant shipment states updated", CreatedAt: now})
	}
	value.Proof = nil
}

func applyShipmentTransition(value *Order, id string, revision int64, target Status, actor, reason string, proof *Proof, now time.Time) error {
	index := shipmentIndex(*value, id)
	if index < 0 {
		return ErrOrderNotFound
	}
	s := &value.Shipments[index]
	if s.Revision != revision {
		return ErrRevisionConflict
	}
	if proof != nil {
		if s.Status != StatusOutForDelivery || actor != "RIDER" || !validProof(*proof) {
			return ErrProofRequired
		}
		copy := *proof
		s.Proof = &copy
		target = StatusDeliveredPendingConfirmation
	} else if !canTransition(s.Status, target, actor) {
		return ErrInvalidTransition
	}
	// Monetary recovery is explicit; a merchant cannot cancel/return another
	// shipment by passing an aggregate customer/platform transition here.
	if actor == "VENDOR" && target != StatusAccepted && target != StatusRejected && target != StatusPacking && target != StatusReadyForHandover {
		return ErrInvalidTransition
	}
	if actor == "VENDOR" && target == StatusRejected && len(reason) < 3 {
		return ErrInvalidRequest
	}
	if actor == "CUSTOMER" && target != StatusCompleted {
		return ErrInvalidTransition
	}
	s.Status = target
	if target == StatusRejected {
		s.RefundState = "PENDING"
	}
	s.Revision++
	s.UpdatedAt = now
	s.AllowedActions = shipmentActions(target)
	s.Timeline = append(s.Timeline, TimelineEvent{Status: target, Actor: actor, Reason: reason, CreatedAt: now})
	aggregateShipments(value, now)
	return nil
}

func applyAggregateTransition(value *Order, target Status, actor, reason string, now time.Time) error {
	if len(value.Shipments) > 0 && target == StatusReturned {
		if actor != "PLATFORM" || value.Return == nil || value.Return.Status != StatusReturnApproved {
			return ErrInvalidTransition
		}
		value.Return.Status, value.Return.UpdatedAt = StatusReturned, now
		value.Timeline = append(value.Timeline, TimelineEvent{Status: StatusReturned, Actor: actor, Reason: reason, CreatedAt: now})
		return nil
	}
	if !canTransition(value.Status, target, actor) {
		return ErrInvalidTransition
	}
	if len(value.Shipments) > 0 {
		if actor == "VENDOR" || actor == "RIDER" || target == StatusAssigned {
			return ErrInvalidTransition
		}
		for _, s := range value.Shipments {
			if target == StatusCancelRequested && (s.Status == StatusRejected || shipmentRank(s.Status) > shipmentRank(StatusPacking) || shipmentRank(s.Status) < 0) {
				return ErrInvalidTransition
			}
			if target == StatusCompleted && s.Status != StatusRejected && s.Status != StatusCancelled && s.Status != StatusDeliveredPendingConfirmation && s.Status != StatusCompleted {
				return ErrInvalidTransition
			}
		}
		for i := range value.Shipments {
			s := &value.Shipments[i]
			if s.Status == StatusRejected || s.Status == StatusCancelled || s.Status == StatusCompleted {
				continue
			}
			s.Status = target
			s.Revision++
			s.UpdatedAt = now
			s.AllowedActions = shipmentActions(target)
			s.Timeline = append(s.Timeline, TimelineEvent{Status: target, Actor: actor, Reason: reason, CreatedAt: now})
		}
	}
	value.Status = target
	value.Timeline = append(value.Timeline, TimelineEvent{Status: target, Actor: actor, Reason: reason, CreatedAt: now})
	return nil
}

func validShipmentCommand(scope Scope, key, orderID, shipmentID string, revision int64, actor, reason string) bool {
	return validScope(scope) && validCommand(key, orderID, actor) && safeID(shipmentID) && revision > 0 && len(reason) <= 500 && strings.TrimSpace(reason) == reason
}
func shipmentFingerprint(orderID, shipmentID string, revision int64, target Status, actor, reason string, proof *Proof) string {
	return fmt.Sprintf("shipment\x00%s\x00%s\x00%d\x00%s\x00%s\x00%s\x00%+v", orderID, shipmentID, revision, target, actor, reason, proof)
}

func (service *Service) GetShipment(scope Scope, orderID, id string) (Shipment, error) {
	value, err := service.Get(scope, orderID)
	if err != nil {
		return Shipment{}, err
	}
	index := shipmentIndex(value, id)
	if index < 0 {
		return Shipment{}, ErrOrderNotFound
	}
	return cloneShipment(value.Shipments[index]), nil
}

// EnsureShipments upgrades only unfulfilled legacy metadata. Historical
// fulfillment and unknown wallet denominations are never inferred.
func (service *Service) EnsureShipments(scope Scope, orderID string) (Order, error) {
	if !validScope(scope) || !safeID(orderID) {
		return Order{}, ErrInvalidRequest
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	value, exists := service.orders[orderID]
	if !exists || value.scope != scope {
		return Order{}, ErrOrderNotFound
	}
	if len(value.Shipments) > 0 || (value.Status != StatusPendingPayment && value.Status != StatusPlaced) || (value.Snapshot.WalletApplied.AmountMinor > 0 && (value.Snapshot.WalletPointValueMinor <= 0 || value.Snapshot.WalletAllocationVersion != WalletAllocationPerUnit)) {
		return cloneOrder(value), nil
	}
	shipments, err := PlanShipments(value.Snapshot, value.ID, value.Status, service.clock().UTC())
	if err != nil {
		return Order{}, err
	}
	if len(shipments) == 0 {
		return cloneOrder(value), nil
	}
	value.Shipments = shipments
	applyPlannedWalletSnapshot(&value)
	value.Revision++
	value.UpdatedAt = service.clock().UTC()
	service.orders[value.ID] = cloneOrder(value)
	return cloneOrder(value), nil
}
func (service *Service) TransitionShipment(scope Scope, key, orderID, id string, revision int64, target Status, actor, reason string) (Order, bool, error) {
	if !validShipmentCommand(scope, key, orderID, id, revision, actor, reason) {
		return Order{}, false, ErrInvalidRequest
	}
	return service.mutateShipment(scope, key, orderID, id, revision, target, actor, reason, nil)
}
func (service *Service) RecordShipmentPOD(scope Scope, key, orderID, id string, revision int64, proof Proof) (Order, bool, error) {
	if !validShipmentCommand(scope, key, orderID, id, revision, "RIDER", "") || !validProof(proof) {
		return Order{}, false, ErrProofRequired
	}
	return service.mutateShipment(scope, key, orderID, id, revision, StatusDeliveredPendingConfirmation, "RIDER", "", &proof)
}
func (service *Service) mutateShipment(scope Scope, key, orderID, id string, revision int64, target Status, actor, reason string, proof *Proof) (Order, bool, error) {
	service.mu.Lock()
	defer service.mu.Unlock()
	requestKey := scopeKey(scope) + "\x00" + key
	fingerprint := shipmentFingerprint(orderID, id, revision, target, actor, reason, proof)
	if value, replayed, err := service.replayLocked(requestKey, fingerprint); replayed || err != nil {
		return value, replayed, err
	}
	value, exists := service.orders[orderID]
	if !exists || value.scope != scope {
		return Order{}, false, ErrOrderNotFound
	}
	value = cloneOrder(value)
	if err := applyShipmentTransition(&value, id, revision, target, actor, reason, proof, service.clock().UTC()); err != nil {
		return Order{}, false, err
	}
	value.Revision++
	value.UpdatedAt = service.clock().UTC()
	value.AllowedActions = orderActions(value)
	service.orders[value.ID] = cloneOrder(value)
	service.requests[requestKey] = replayRecord{fingerprint: fingerprint, value: cloneOrder(value)}
	service.queueShipmentRejectionLocked(value)
	service.queueNotificationLocked(value)
	return cloneOrder(value), false, nil
}

type ShipmentRejectionIntent struct {
	Scope                                Scope
	OrderID, ShipmentID, VendorID, Token string
	Attempts                             int
}
type ShipmentRejectionQueue interface {
	ClaimShipmentRejection(context.Context) (ShipmentRejectionIntent, bool, error)
	FinishShipmentRejection(context.Context, ShipmentRejectionIntent, bool) error
}
type memoryShipmentRejection struct {
	intent           ShipmentRejectionIntent
	due, leasedUntil time.Time
	complete         bool
}

func (service *Service) queueShipmentRejectionLocked(value Order) {
	for _, s := range value.Shipments {
		if s.Status == StatusRejected {
			if _, exists := service.shipmentRejections[s.ID]; !exists {
				service.shipmentRejections[s.ID] = memoryShipmentRejection{intent: ShipmentRejectionIntent{Scope: value.scope, OrderID: value.ID, ShipmentID: s.ID, VendorID: s.VendorID}, due: s.UpdatedAt}
			}
		}
	}
}
func (service *Service) ClaimShipmentRejection(ctx context.Context) (ShipmentRejectionIntent, bool, error) {
	if ctx == nil {
		return ShipmentRejectionIntent{}, false, ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return ShipmentRejectionIntent{}, false, err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	now := service.clock().UTC()
	for id, record := range service.shipmentRejections {
		if record.complete || record.due.After(now) || record.leasedUntil.After(now) {
			continue
		}
		record.intent.Token = uuid.NewString()
		record.intent.Attempts++
		record.leasedUntil = now.Add(time.Minute)
		service.shipmentRejections[id] = record
		return record.intent, true, nil
	}
	return ShipmentRejectionIntent{}, false, nil
}
func (service *Service) FinishShipmentRejection(ctx context.Context, intent ShipmentRejectionIntent, complete bool) error {
	if ctx == nil {
		return ErrInvalidRequest
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	service.mu.Lock()
	defer service.mu.Unlock()
	record, exists := service.shipmentRejections[intent.ShipmentID]
	if !exists || record.intent.Token != intent.Token || record.intent.Scope != intent.Scope || record.intent.OrderID != intent.OrderID || record.intent.VendorID != intent.VendorID {
		return ErrRevisionConflict
	}
	if complete {
		value, exists := service.orders[intent.OrderID]
		if !exists || value.scope != intent.Scope {
			return ErrOrderNotFound
		}
		value = cloneOrder(value)
		index := shipmentIndex(value, intent.ShipmentID)
		if index < 0 || value.Shipments[index].VendorID != intent.VendorID || value.Shipments[index].Status != StatusRejected {
			return ErrInvalidTransition
		}
		markShipmentRefund(&value, index, service.clock().UTC())
		service.orders[value.ID] = cloneOrder(value)
	}
	record.complete = complete
	record.intent.Token = ""
	record.leasedUntil = time.Time{}
	record.due = service.clock().UTC().Add(time.Second * time.Duration(1<<min(intent.Attempts, 8)))
	service.shipmentRejections[intent.ShipmentID] = record
	return nil
}

func markShipmentRefund(value *Order, index int, now time.Time) {
	s := &value.Shipments[index]
	s.RefundState = "REFUNDED"
	if value.Snapshot.PaymentMethod == "COD" {
		s.RefundState = "CANCELLED"
	} else if s.AmountDue.AmountMinor == 0 {
		s.RefundState = "NO_PAYMENT_DUE"
		if s.WalletPoints > 0 {
			s.RefundState = "WALLET_REVERSED"
		}
		if s.CashWalletApplied != nil && s.CashWalletApplied.AmountMinor > 0 {
			s.RefundState = "CASH_WALLET_REFUNDED"
		}
	}
	s.Revision++
	s.UpdatedAt = now
	value.Revision++
	value.UpdatedAt = now
}

func validateShipmentReturn(value Order, lines []ReturnLine) error {
	if len(value.Shipments) == 0 && value.Snapshot.CashTender == nil {
		return nil
	}
	eligible := shipmentReturnQuantities(value)
	for _, line := range lines {
		if line.Quantity > eligible[line.VariantID] {
			return ErrInvalidRequest
		}
	}
	return nil
}
func cloneReturnCase(value ReturnCase) ReturnCase {
	value.Lines = append([]ReturnLine(nil), value.Lines...)
	return value
}
func syncReturnHistory(value *Order) {
	if (len(value.Shipments) == 0 && value.Snapshot.CashTender == nil) || value.Return == nil {
		return
	}
	for i := range value.Returns {
		if value.Returns[i].ID == value.Return.ID {
			value.Returns[i] = cloneReturnCase(*value.Return)
			return
		}
	}
	value.Returns = append(value.Returns, cloneReturnCase(*value.Return))
}
func canOpenShipmentReturn(value Order) bool {
	return value.Return == nil || value.Return.Status == StatusReturnRejected || value.Return.Status == StatusRefunded
}
func shipmentReturnQuantities(value Order) map[string]int {
	eligible := map[string]int{}
	if len(value.Shipments) == 0 && value.Snapshot.CashTender != nil {
		for _, line := range value.Snapshot.Lines {
			eligible[line.VariantID] += line.Quantity
		}
	}
	for _, s := range value.Shipments {
		if s.Status != StatusCompleted && s.Status != StatusDeliveredPendingConfirmation {
			continue
		}
		for _, line := range s.Lines {
			eligible[line.VariantID] += line.Quantity
		}
	}
	cases := value.Returns
	if len(cases) == 0 && value.Return != nil {
		cases = []ReturnCase{*value.Return}
	}
	for _, c := range cases {
		if c.Status == StatusReturnRejected {
			continue
		}
		for _, line := range c.Lines {
			eligible[line.VariantID] -= line.Quantity
		}
	}
	return eligible
}

func refundableForOrder(value Order, lines []ReturnLine) (Money, error) {
	if len(value.Shipments) == 0 && value.Snapshot.CashTender == nil {
		return refundable(value.Snapshot, lines)
	}
	prior := map[string]int{}
	cases := value.Returns
	if len(cases) == 0 && value.Return != nil {
		cases = []ReturnCase{*value.Return}
	}
	for _, c := range cases {
		if c.Status == StatusReturnRejected {
			continue
		}
		for _, line := range c.Lines {
			prior[line.VariantID] += line.Quantity
		}
	}
	return refundableWithPrior(value.Snapshot, lines, prior)
}
func refundableWithPrior(snapshot CheckoutSnapshot, lines []ReturnLine, prior map[string]int) (Money, error) {
	requested := map[string]int{}
	for _, line := range lines {
		requested[line.VariantID] = line.Quantity
	}
	var amount int64
	for _, line := range snapshot.Lines {
		quantity := requested[line.VariantID]
		if quantity == 0 {
			continue
		}
		previous := prior[line.VariantID]
		if quantity < 0 || previous < 0 || previous > line.Quantity || quantity > line.Quantity-previous {
			return Money{}, ErrInvalidRequest
		}
		before, err := refundableLineQuantity(snapshot, line, previous)
		if err != nil {
			return Money{}, err
		}
		after, err := refundableLineQuantity(snapshot, line, previous+quantity)
		if err != nil {
			return Money{}, err
		}
		if after < before {
			return Money{}, ErrInvalidRequest
		}
		var ok bool
		amount, ok = checkedAdd(amount, after-before)
		if !ok {
			return Money{}, ErrInvalidRequest
		}
		delete(requested, line.VariantID)
	}
	if len(requested) != 0 {
		return Money{}, ErrInvalidRequest
	}
	return Money{AmountMinor: amount, Currency: snapshot.Total.Currency}, nil
}
func refundableLineQuantity(snapshot CheckoutSnapshot, line LineSnapshot, quantity int) (int64, error) {
	if quantity < 0 || quantity > line.Quantity || line.Quantity < 1 || line.DiscountMinor < 0 || line.TaxMinor < 0 {
		return 0, ErrInvalidRequest
	}
	base, ok := checkedMultiply(line.UnitPrice.AmountMinor, int64(quantity))
	if !ok {
		return 0, ErrInvalidRequest
	}
	discount := new(big.Int).Mul(big.NewInt(line.DiscountMinor), big.NewInt(int64(quantity)))
	discount.Quo(discount, big.NewInt(int64(line.Quantity)))
	if discount.Int64() > base {
		return 0, ErrInvalidRequest
	}
	amount := base - discount.Int64()
	if snapshot.ProductTaxTreatment == "EXCLUSIVE" {
		tax := new(big.Int).Mul(big.NewInt(line.TaxMinor), big.NewInt(int64(quantity)))
		tax.Quo(tax, big.NewInt(int64(line.Quantity)))
		amount, ok = checkedAdd(amount, tax.Int64())
		if !ok {
			return 0, ErrInvalidRequest
		}
	}
	return amount, nil
}

// ShipmentReturnAmounts calculates each parcel's current and prior returned
// product value from immutable prices and case order. Fees are not returned by
// the goods-return policy. Cumulative differences conserve odd minor units.
type ShipmentReturnAmounts struct {
	ShipmentID        string
	Current, Previous Money
}

func ReturnAmountsByShipment(value Order, returnID string) ([]ShipmentReturnAmounts, error) {
	if len(value.Shipments) == 0 {
		return nil, ErrInvalidRequest
	}
	prior := map[string]int{}
	var target ReturnCase
	found := false
	cases := value.Returns
	if len(cases) == 0 && value.Return != nil {
		cases = []ReturnCase{*value.Return}
	}
	for _, c := range cases {
		if c.ID == returnID {
			target = c
			found = true
			break
		}
		if c.Status == StatusReturnRejected {
			continue
		}
		for _, line := range c.Lines {
			prior[line.VariantID] += line.Quantity
		}
	}
	if !found {
		return nil, ErrReturnNotFound
	}
	requested := map[string]int{}
	for _, line := range target.Lines {
		requested[line.VariantID] = line.Quantity
	}
	result := make([]ShipmentReturnAmounts, 0, len(value.Shipments))
	var total int64
	for _, shipment := range value.Shipments {
		item := ShipmentReturnAmounts{ShipmentID: shipment.ID, Current: Money{Currency: value.Snapshot.Total.Currency}, Previous: Money{Currency: value.Snapshot.Total.Currency}}
		for _, line := range shipment.Lines {
			before, err := refundableLineQuantity(value.Snapshot, line, prior[line.VariantID])
			if err != nil {
				return nil, err
			}
			var ok bool
			item.Previous.AmountMinor, ok = checkedAdd(item.Previous.AmountMinor, before)
			if !ok {
				return nil, ErrInvalidRequest
			}
			qty := requested[line.VariantID]
			if qty == 0 {
				continue
			}
			if shipment.Status == StatusRejected || shipment.Status == StatusCancelled {
				return nil, ErrInvalidRequest
			}
			after, err := refundableLineQuantity(value.Snapshot, line, prior[line.VariantID]+qty)
			if err != nil || after < before {
				return nil, ErrInvalidRequest
			}
			item.Current.AmountMinor, ok = checkedAdd(item.Current.AmountMinor, after-before)
			if !ok {
				return nil, ErrInvalidRequest
			}
			delete(requested, line.VariantID)
		}
		var ok bool
		total, ok = checkedAdd(total, item.Current.AmountMinor)
		if !ok {
			return nil, ErrInvalidRequest
		}
		result = append(result, item)
	}
	if len(requested) != 0 || total != target.RefundAmount.AmountMinor || target.RefundAmount.Currency != value.Snapshot.Total.Currency {
		return nil, ErrInvalidRequest
	}
	return result, nil
}

func applyPlannedWalletSnapshot(value *Order) {
	if len(value.Shipments) == 0 {
		return
	}
	points := map[string]int64{}
	for _, shipment := range value.Shipments {
		for _, line := range shipment.Lines {
			points[line.VariantID] = line.WalletPoints
		}
	}
	for i := range value.Snapshot.Lines {
		value.Snapshot.Lines[i].WalletPoints = points[value.Snapshot.Lines[i].VariantID]
	}
	value.Snapshot.WalletAllocationVersion = WalletAllocationPerUnit
}
