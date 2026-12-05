// Package settlementintegration configures the provider-neutral outgoing
// vendor/rider transfer worker. Missing credentials keep transfers unavailable.
package settlementintegration

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/settlementsource"
)

type Config struct {
	endpoint           *url.URL
	tokenFile, keyFile string
	timeout            time.Duration
	Interval           time.Duration
	development        bool
}

func Configure(service *fulfillment.PostgresService, lookup func(string) (string, bool), development bool) (Config, error) {
	c, err := Load(lookup, development)
	if err != nil {
		return c, err
	}
	provider, err := c.Provider()
	if err != nil {
		return c, err
	}
	service.SetPayoutFundingValidator(settlementsource.Validate)
	service.SetPayoutProvider(provider)
	return c, nil
}

func Load(lookup func(string) (string, bool), development bool) (Config, error) {
	get := func(key string) string { v, _ := lookup(key); return strings.TrimSpace(v) }
	c := Config{tokenFile: get("SETTLEMENT_PAYOUT_TOKEN_FILE"), keyFile: get("SETTLEMENT_PAYOUT_HMAC_KEY_FILE"), timeout: 10 * time.Second, Interval: 5 * time.Second, development: development}
	for key, target := range map[string]*time.Duration{"SETTLEMENT_PAYOUT_TIMEOUT": &c.timeout, "SETTLEMENT_PAYOUT_POLL_INTERVAL": &c.Interval} {
		if raw := get(key); raw != "" {
			v, e := time.ParseDuration(raw)
			if e != nil {
				return c, errors.New("invalid settlement payout duration")
			}
			*target = v
		}
	}
	if c.timeout < time.Second || c.timeout > 30*time.Second || c.Interval < time.Second || c.Interval > time.Minute {
		return c, errors.New("settlement payout duration is outside limits")
	}
	raw := get("SETTLEMENT_PAYOUT_PROVIDER_URL")
	if raw == "" {
		if c.tokenFile != "" || c.keyFile != "" {
			return c, errors.New("settlement payout settings must be configured together")
		}
		return c, nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" || strings.Trim(u.Path, "/") != "" || c.tokenFile == "" || c.keyFile == "" {
		return c, errors.New("invalid settlement payout provider settings")
	}
	ip := net.ParseIP(u.Hostname())
	loopback := strings.EqualFold(u.Hostname(), "localhost") || ip != nil && ip.IsLoopback()
	if u.Scheme != "https" && !(development && u.Scheme == "http" && loopback) {
		return c, errors.New("settlement payouts require HTTPS outside local development")
	}
	c.endpoint = u
	return c, nil
}

func (c Config) Provider() (fulfillment.PayoutProvider, error) {
	if c.endpoint == nil {
		return nil, nil
	}
	token, err := secret(c.tokenFile)
	if err != nil {
		return nil, err
	}
	key, err := secret(c.keyFile)
	if err != nil {
		return nil, err
	}
	return fulfillment.NewSettlementHTTPProvider(fulfillment.SettlementHTTPProviderConfig{BaseURL: c.endpoint, Token: string(bytes.TrimSpace(token)), HMACSecret: bytes.TrimSpace(key), Timeout: c.timeout, Development: c.development})
}

func secret(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("settlement payout credentials unavailable")
	}
	defer f.Close()
	i, err := f.Stat()
	if err != nil || !i.Mode().IsRegular() || i.Size() < 1 || i.Size() > 4096 {
		return nil, errors.New("settlement payout credentials invalid")
	}
	v, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(v) > 4096 {
		return nil, errors.New("settlement payout credentials invalid")
	}
	return v, nil
}

type Worker interface {
	RunPayoutOnce(context.Context) (bool, error)
}

type AccrualWorker interface {
	RunSettlementAccrualOnce(context.Context) (bool, error)
}

// Proven liabilities accrue even while the outgoing bank integration is paused.
func RunAccrual(ctx context.Context, logger *slog.Logger, worker AccrualWorker, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		for i := 0; i < 20 && ctx.Err() == nil; i++ {
			op, cancel := context.WithTimeout(ctx, 45*time.Second)
			progress, err := worker.RunSettlementAccrualOnce(op)
			cancel()
			if err != nil {
				if ctx.Err() == nil {
					logger.Warn("settlement source accrual will retry")
				}
				break
			}
			if !progress {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func Run(ctx context.Context, logger *slog.Logger, worker Worker, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		for i := 0; i < 20 && ctx.Err() == nil; i++ {
			op, cancel := context.WithTimeout(ctx, 45*time.Second)
			progress, err := worker.RunPayoutOnce(op)
			cancel()
			if err != nil {
				if ctx.Err() == nil {
					logger.Warn("settlement payout reconciliation will retry")
				}
				break
			}
			if !progress {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
