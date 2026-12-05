package payment

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
)

// A top-up becomes a spendable liability after funding. Refunding its original
// instrument through the generic payment API could otherwise duplicate money.
// Only the wallet can authorize compensation for a never-credited top-up.
// An absent wallet migration fails closed during a rolling deployment.
func authorizeCashWalletFundingRefund(ctx context.Context, tx pgx.Tx, scope Scope, value Payment, amount Money) error {
	if !strings.HasPrefix(value.OrderReference, "cash-topup-") {
		return nil
	}
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('wallet.cash_funding_refund_authorizations') IS NOT NULL`).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return ErrInvalidTransition
	}
	var authorized bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM wallet.cash_funding_refund_authorizations WHERE payment_id=$1 AND tenant_id=$2 AND country=$3 AND customer_identity_id=$4 AND expected_order_reference=$5 AND amount_minor=$6 AND currency=$7)`, value.ID, scope.TenantID, scope.Country, scope.CustomerID, value.OrderReference, amount.AmountMinor, amount.Currency).Scan(&authorized); err != nil {
		return err
	}
	if !authorized {
		return ErrInvalidTransition
	}
	return nil
}
