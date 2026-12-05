package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/carrier"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/vendorqueue"
)

type carrierGenerationSettings struct {
	AuthorityID  string `json:"authority_id"`
	GenerationID string `json:"generation_id"`
	TenantID     string `json:"tenant_id"`
	Country      string `json:"country"`
}

func loadCarrierRuntimeConfig(lookup func(string) (string, bool), tenant string, countries []string) (carrier.BinderConfig, error) {
	var config carrier.BinderConfig
	for _, key := range []string{
		"CARRIER_CALLBACK_ENABLED", "CARRIER_CALLBACK_DATABASE_URL_FILE", "CARRIER_CALLBACK_ACCOUNTS_FILE",
		"CARRIER_CONSIGNMENT_VERIFIER_ENABLED", "CARRIER_CONSIGNMENT_VERIFIER_DATABASE_URL_FILE", "CARRIER_CONSIGNMENT_VERIFIER_KEYS_FILE",
	} {
		if value, _ := lookup(key); value != "" {
			return config, errors.New("carrier ingress configuration belongs to the isolated listeners")
		}
	}
	flag, _ := lookup("CARRIER_PRODUCT_DELIVERY_ENABLED")
	raw, _ := lookup("CARRIER_PRODUCT_GENERATIONS")
	switch flag {
	case "", "false":
		if raw != "" {
			return config, errors.New("carrier generations require CARRIER_PRODUCT_DELIVERY_ENABLED")
		}
		return config, nil
	case "true":
	default:
		return config, errors.New("CARRIER_PRODUCT_DELIVERY_ENABLED must be true or false")
	}
	if len(raw) == 0 || len(raw) > 16<<10 {
		return config, errors.New("CARRIER_PRODUCT_GENERATIONS is invalid")
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	var entries []carrierGenerationSettings
	if decoder.Decode(&entries) != nil || decoder.Decode(&struct{}{}) != io.EOF || len(entries) == 0 || len(entries) > 32 {
		return config, errors.New("CARRIER_PRODUCT_GENERATIONS is invalid")
	}
	for _, entry := range entries {
		if tenant == "" || entry.TenantID != tenant || !slices.Contains(countries, entry.Country) {
			return carrier.BinderConfig{}, errors.New("carrier generation is outside the Transaction scope")
		}
		config.Generations = append(config.Generations, carrier.ProviderGeneration{
			AuthorityID: entry.AuthorityID, GenerationID: entry.GenerationID, TenantID: entry.TenantID, Country: entry.Country,
		})
	}
	config.Enabled = true
	config.RequireCheckoutFunding = true
	return config, nil
}

type carrierPageRecoverer interface {
	RecoverPage(context.Context, order.CarrierRecoveryScope, string, int) (order.CarrierRecoveryPage, error)
}

type carrierRecoverySchedule struct {
	scopes  []order.CarrierRecoveryScope
	cursors []string
	next    int
}

func (s *carrierRecoverySchedule) step(ctx context.Context, owner carrierPageRecoverer) (order.CarrierRecoveryPage, error) {
	index := s.next
	s.next = (index + 1) % len(s.scopes)
	page, err := owner.RecoverPage(ctx, s.scopes[index], s.cursors[index], 10)
	if err == nil {
		s.cursors[index] = page.NextCursor
	}
	return page, err
}

type carrierRuntime struct {
	binder   *carrier.Binder
	ack      *order.PostgresCarrierDeliveryAcknowledger
	vendor   *vendorqueue.CarrierBindingService
	schedule carrierRecoverySchedule
}

func openCarrierRuntime(config carrier.BinderConfig, pool *pgxpool.Pool, orders *order.PostgresService) (*carrierRuntime, error) {
	if !config.Enabled {
		return nil, nil
	}
	binder, err := carrier.NewBinder(config, pool)
	if err != nil {
		return nil, err
	}
	ack, err := order.NewPostgresCarrierDeliveryAcknowledger(orders, binder)
	if err != nil {
		return nil, err
	}
	vendor, err := vendorqueue.NewCarrierBindingService(pool, binder)
	if err != nil {
		return nil, err
	}
	runtime := &carrierRuntime{binder: binder, ack: ack, vendor: vendor}
	runtime.schedule.cursors = make([]string, len(config.Generations))
	for _, gen := range config.Generations {
		runtime.schedule.scopes = append(runtime.schedule.scopes, order.CarrierRecoveryScope{
			TenantID: gen.TenantID, Country: gen.Country, AuthorityID: gen.AuthorityID, GenerationID: gen.GenerationID,
		})
	}
	return runtime, nil
}

func (r *carrierRuntime) Ready(ctx context.Context) error {
	for _, check := range []func(context.Context) error{r.binder.Ready, r.ack.Ready, r.vendor.Ready, r.vendor.HandoffReady} {
		if err := check(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (r *carrierRuntime) Run(ctx context.Context, logger *slog.Logger, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
		page, err := r.schedule.step(attempt, r.ack)
		cancel()
		if ctx.Err() == nil {
			if err != nil || page.Deferred > 0 {
				logger.Warn("carrier delivery acknowledgments pending", "processed", page.Acknowledged, "deferred", page.Deferred)
			} else if page.Acknowledged > 0 {
				logger.Info("carrier deliveries acknowledged", "count", page.Acknowledged)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
