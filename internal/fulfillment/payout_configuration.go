package fulfillment

import (
	"context"
	"github.com/yazhsab/planext4u-backend/internal/settlementsource"
	"sync"
)

type payoutConfiguration struct {
	mu         sync.RWMutex
	configured bool
	provider   PayoutProvider
	funding    settlementsource.Validator
}

func (c *payoutConfiguration) current() (bool, PayoutProvider, settlementsource.Validator) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.configured, c.provider, c.funding
}
func (s *PostgresService) SetPayoutProvider(provider PayoutProvider) {
	s.payoutConfiguration.mu.Lock()
	defer s.payoutConfiguration.mu.Unlock()
	s.payoutConfiguration.configured = true
	s.payoutConfiguration.provider = provider
}
func (s *PostgresService) SetPayoutFundingValidator(funding settlementsource.Validator) {
	s.payoutConfiguration.mu.Lock()
	defer s.payoutConfiguration.mu.Unlock()
	s.payoutConfiguration.configured = true
	s.payoutConfiguration.funding = funding
}
func (s *PostgresService) PayoutProviderConfigured() bool {
	_, p, f := s.payoutConfiguration.current()
	return p != nil && f != nil
}
func (s *PostgresService) PayoutReady(ctx context.Context) error {
	_, _, funding := s.payoutConfiguration.current()
	if funding == nil {
		return ErrPayoutAuthority
	}
	var ready bool
	err := s.pool.QueryRow(ctx, `SELECT bool_and(COALESCE(has_table_privilege(to_regclass(name),'SELECT'),false))
 FROM unnest(ARRAY[
 'fulfillment.settlement_payout_transfers','fulfillment.settlement_payout_receipts','fulfillment.settlement_payout_commands',
 'fulfillment.rider_earning_terms','fulfillment.settlement_task_origins','fulfillment.settlement_delivered_rider_sources',
 'fulfillment.settlement_accrual_scan','fulfillment.settlement_accrual_attempts',
 'fulfillment.payout_provider_reference_registry','bankverification.settlement_destinations','supply.settlement_vendor_payees',
 'ordering.settlement_catalog_sources','commerce.settlement_purchase_authority',
 'ordering.franchise_revenue_sources','food.franchise_revenue_sources','booking.franchise_revenue_sources',
 'ordering.franchise_cash_tenders','food.franchise_cash_tenders','booking.franchise_cash_tenders','booking.franchise_final_balance_receipts',
 'wallet.franchise_debit_receipts','wallet.cash_debit_receipts','wallet.cash_finance_accounts','wallet.cash_funding_requirements',
 'payment.franchise_payment_receipts','payment.cash_wallet_funding_facts','payment.hosted_initialization_authority',
 'food.settlement_sources','booking.settlement_sources','configuration.supplier_settlement_policies'
 ]) name`).Scan(&ready)
	if err != nil {
		return err
	}
	if !ready {
		return ErrPayoutAuthority
	}
	return nil
}
