package main

import (
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/sessionauthority"
)

func configureAdvertisingCash(lookup func(string) (string, bool), development bool) (*adcashevidence.Client, adminops.AdvertisingCashScopeLookup, error) {
	invalid := errors.New("advertising cash reconciliation requires complete independent evidence and account bindings")
	get := func(name string) string { value, _ := lookup(name); return value }
	flag := get("ADVERTISING_CASH_RECONCILIATION_ENABLED")
	adjustments := get("ADVERTISING_CASH_ADJUSTMENTS_ENABLED")
	netting := get("ADVERTISING_CASH_NETTING_ENABLED")
	zeroCash := get("ADVERTISING_ZERO_CASH_SETTLEMENTS_ENABLED")
	splitCredits := get("ADVERTISING_SPLIT_CREDIT_SETTLEMENTS_ENABLED")
	splitDebits := get("ADVERTISING_SPLIT_CREDIT_DEBITS_ENABLED")
	feeTax := get("ADVERTISING_FEE_TAX_STATEMENTS_ENABLED")
	if (feeTax != "" && feeTax != "false" && feeTax != "true") || (feeTax == "true" && flag != "true") {
		return nil, nil, invalid
	}
	if (splitDebits != "" && splitDebits != "false" && splitDebits != "true") || (splitDebits == "true" && flag != "true") {
		return nil, nil, invalid
	}
	if (splitCredits != "" && splitCredits != "false" && splitCredits != "true") || (splitCredits == "true" && flag != "true") {
		return nil, nil, invalid
	}
	if (zeroCash != "" && zeroCash != "false" && zeroCash != "true") || (zeroCash == "true" && flag != "true") {
		return nil, nil, invalid
	}
	if (adjustments != "" && adjustments != "false" && adjustments != "true") || (adjustments == "true" && flag != "true") {
		return nil, nil, invalid
	}
	if (netting != "" && netting != "false" && netting != "true") || (netting == "true" && flag != "true") {
		return nil, nil, invalid
	}
	inputs := []string{
		get("ADVERTISING_CASH_REMITTANCE_BASE_URL"), get("ADVERTISING_CASH_REMITTANCE_AUTHORITY_ID"), get("ADVERTISING_CASH_REMITTANCE_HMAC_KEY_FILE"),
		get("ADVERTISING_CASH_BANK_BASE_URL"), get("ADVERTISING_CASH_BANK_AUTHORITY_ID"), get("ADVERTISING_CASH_BANK_HMAC_KEY_FILE"), get("ADVERTISING_CASH_SCOPES_JSON"),
	}
	if flag == "" || flag == "false" {
		for _, v := range inputs {
			if v != "" {
				return nil, nil, invalid
			}
		}
		return nil, nil, nil
	}
	if flag != "true" {
		return nil, nil, invalid
	}
	for _, v := range inputs {
		if v == "" || strings.TrimSpace(v) != v {
			return nil, nil, invalid
		}
	}
	bindings, err := parseAdvertisingCashScopes(inputs[6], inputs[1], inputs[4])
	if err != nil {
		return nil, nil, invalid
	}
	remittanceKey, err := sessionauthority.ReadKey(inputs[2])
	if err != nil {
		return nil, nil, invalid
	}
	bankKey, err := sessionauthority.ReadKey(inputs[5])
	if err != nil {
		return nil, nil, invalid
	}
	client, err := adcashevidence.NewClient(
		adcashevidence.AuthorityConfig{BaseURL: inputs[0], ID: inputs[1], Key: remittanceKey},
		adcashevidence.AuthorityConfig{BaseURL: inputs[3], ID: inputs[4], Key: bankKey}, development,
	)
	if err != nil {
		return nil, nil, invalid
	}
	return client, func(tenantID, country string) (adminops.AdvertisingCashBinding, bool) {
		binding, ok := bindings(tenantID, country)
		binding.AdjustmentsEnabled = ok && adjustments == "true"
		binding.NettingEnabled = ok && country == "IN" && netting == "true"
		binding.ZeroCashEnabled = ok && country == "IN" && zeroCash == "true"
		binding.SplitCreditsEnabled = ok && country == "IN" && splitCredits == "true"
		binding.SplitDebitsEnabled = ok && country == "IN" && splitDebits == "true"
		binding.FeeTaxEnabled = ok && country == "IN" && feeTax == "true"
		return binding, ok
	}, nil
}

func parseAdvertisingCashScopes(raw, remittanceAuthority, bankAuthority string) (adminops.AdvertisingCashScopeLookup, error) {
	invalid := errors.New("invalid advertising cash scope binding")
	if len(raw) > 64*1024 || !adcashevidence.ValidReference(remittanceAuthority) || !adcashevidence.ValidReference(bankAuthority) || remittanceAuthority == bankAuthority {
		return nil, invalid
	}
	var inputs []struct {
		TenantID            string `json:"tenant_id"`
		CountryCode         string `json:"country_code"`
		Provider            string `json:"provider"`
		PublisherID         string `json:"publisher_id"`
		SettlementAccountID string `json:"settlement_account_id"`
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&inputs) != nil || dec.Decode(new(any)) != io.EOF || len(inputs) == 0 || len(inputs) > 100 {
		return nil, invalid
	}
	bindings := make(map[[2]string]adminops.AdvertisingCashBinding, len(inputs))
	boundAccounts := make(map[[3]string]bool, len(inputs))
	for _, i := range inputs {
		tenant, err := uuid.Parse(i.TenantID)
		if err != nil || tenant == uuid.Nil || tenant.String() != i.TenantID {
			return nil, invalid
		}
		scope := adcashevidence.Scope{TenantID: i.TenantID, CountryCode: i.CountryCode, Provider: i.Provider, PublisherID: i.PublisherID, SettlementAccountID: i.SettlementAccountID}
		key := [2]string{scope.TenantID, scope.CountryCode}
		account := [3]string{scope.Provider, scope.PublisherID, scope.SettlementAccountID}
		if _, exists := bindings[key]; exists || boundAccounts[account] || !adcashevidence.ValidScope(scope) {
			return nil, invalid
		}
		boundAccounts[account] = true
		bindings[key] = adminops.AdvertisingCashBinding{Scope: scope, RemittanceAuthorityID: remittanceAuthority, BankAuthorityID: bankAuthority}
	}
	return func(tenant, country string) (adminops.AdvertisingCashBinding, bool) {
		binding, ok := bindings[[2]string{tenant, country}]
		return binding, ok
	}, nil
}
