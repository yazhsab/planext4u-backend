package main

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/sessionauthority"
)

// Cash and geographic accounting execute as the restricted runtime role, including
// when the deployment login inherits additional roles for other Admin modules.
func openAdvertisingGeographyPool(ctx context.Context, base *pgxpool.Config) (*pgxpool.Pool, error) {
	if base == nil {
		return nil, errors.New("advertising geographic database configuration is required")
	}
	config := base.Copy()
	config.MinConns = 0
	if config.MaxConns > 4 {
		config.MaxConns = 4
	}
	previous := config.AfterConnect
	config.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		if previous != nil {
			if err := previous(ctx, conn); err != nil {
				return err
			}
		}
		if _, err := conn.Exec(ctx, `SET ROLE planext4u_admin_runtime`); err != nil {
			return err
		}
		var role string
		if err := conn.QueryRow(ctx, `SELECT current_user`).Scan(&role); err != nil {
			return err
		}
		if role != "planext4u_admin_runtime" {
			return errors.New("advertising geographic runtime role unavailable")
		}
		return nil
	}
	return pgxpool.NewWithConfig(ctx, config)
}

func configureAdvertisingGeography(lookup func(string) (string, bool), development bool, scopes adminops.AdvertisingCashScopeLookup) (*adcashevidence.GeographyClient, adminops.AdvertisingCashScopeLookup, error) {
	invalid := errors.New("advertising geographic revenue requires separately verified cash and complete independent geographic evidence")
	get := func(name string) string { v, _ := lookup(name); return v }
	flag := get("ADVERTISING_GEOGRAPHIC_REVENUE_ENABLED")
	inputs := []string{get("ADVERTISING_GEOGRAPHY_BASE_URL"), get("ADVERTISING_GEOGRAPHY_AUTHORITY_ID"), get("ADVERTISING_GEOGRAPHY_HMAC_KEY_FILE")}
	if flag == "" || flag == "false" {
		for _, v := range inputs {
			if v != "" {
				return nil, nil, invalid
			}
		}
		return nil, scopes, nil
	}
	if flag != "true" || scopes == nil || get("ADVERTISING_CASH_RECONCILIATION_ENABLED") != "true" {
		return nil, nil, invalid
	}
	for _, v := range inputs {
		if v == "" || strings.TrimSpace(v) != v {
			return nil, nil, invalid
		}
	}
	configs := make([]adcashevidence.AuthorityConfig, 0, 3)
	for _, prefix := range []string{"ADVERTISING_GEOGRAPHY", "ADVERTISING_CASH_REMITTANCE", "ADVERTISING_CASH_BANK"} {
		key, err := sessionauthority.ReadKey(get(prefix + "_HMAC_KEY_FILE"))
		if err != nil {
			return nil, nil, invalid
		}
		configs = append(configs, adcashevidence.AuthorityConfig{BaseURL: get(prefix + "_BASE_URL"), ID: get(prefix + "_AUTHORITY_ID"), Key: key})
	}
	client, err := adcashevidence.NewGeographyClient(configs[0], configs[1], configs[2], development)
	if err != nil {
		return nil, nil, invalid
	}
	return client, func(tenant, country string) (adminops.AdvertisingCashBinding, bool) {
		b, ok := scopes(tenant, country)
		if ok {
			b.GeographicAuthorityID = configs[0].ID
		}
		return b, ok
	}, nil
}
