package checkout

import (
	"math/big"

	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/payment"
)

// Returned goods use their purchased parcel's wallet allocation and immutable
// cumulative return history. Current policy changes cannot change a credit.
func shipmentReturnWallet(value order.Order) (int64, int64, error) {
	if value.Return == nil || value.Snapshot.WalletPointValueMinor < 1 {
		return 0, 0, ErrInvalidRequest
	}
	if value.Snapshot.WalletAllocationVersion == order.WalletAllocationPerUnit {
		points, err := order.ReturnWalletPoints(value, value.Return.ID)
		if err != nil {
			return 0, 0, err
		}
		minor := new(big.Int).Mul(big.NewInt(points), big.NewInt(value.Snapshot.WalletPointValueMinor))
		if !minor.IsInt64() || minor.Sign() < 0 || minor.Int64() > value.Return.RefundAmount.AmountMinor {
			return 0, 0, payment.ErrReconciliation
		}
		return points, minor.Int64(), nil
	}
	amounts, err := order.ReturnAmountsByShipment(value, value.Return.ID)
	if err != nil {
		return 0, 0, err
	}
	shipments := map[string]order.Shipment{}
	for _, shipment := range value.Shipments {
		shipments[shipment.ID] = shipment
	}
	points := new(big.Int)
	for _, item := range amounts {
		if item.Current.AmountMinor == 0 {
			continue
		}
		shipment, found := shipments[item.ShipmentID]
		if !found || shipment.Total.AmountMinor < 1 || shipment.Total.AmountMinor < item.Previous.AmountMinor || item.Current.AmountMinor > shipment.Total.AmountMinor-item.Previous.AmountMinor {
			return 0, 0, ErrInvalidRequest
		}
		before := new(big.Int).Quo(new(big.Int).Mul(big.NewInt(shipment.WalletPoints), big.NewInt(item.Previous.AmountMinor)), big.NewInt(shipment.Total.AmountMinor))
		after := new(big.Int).Quo(new(big.Int).Mul(big.NewInt(shipment.WalletPoints), big.NewInt(item.Previous.AmountMinor+item.Current.AmountMinor)), big.NewInt(shipment.Total.AmountMinor))
		points.Add(points, new(big.Int).Sub(after, before))
	}
	if !points.IsInt64() {
		return 0, 0, ErrInvalidRequest
	}
	minor := new(big.Int).Mul(points, big.NewInt(value.Snapshot.WalletPointValueMinor))
	if !minor.IsInt64() || minor.Sign() < 0 || minor.Int64() > value.Return.RefundAmount.AmountMinor {
		return 0, 0, payment.ErrReconciliation
	}
	return points.Int64(), minor.Int64(), nil
}
