package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/franchisepayout"
)

type franchisePayoutConfig struct {
	url                *url.URL
	tokenFile, keyFile string
	timeout, interval  time.Duration
	development        bool
}

func loadFranchisePayoutConfig(lookup func(string) (string, bool), development bool) (franchisePayoutConfig, error) {
	get := func(key string) string { v, _ := lookup(key); return strings.TrimSpace(v) }
	c := franchisePayoutConfig{tokenFile: get("FRANCHISE_PAYOUT_TOKEN_FILE"), keyFile: get("FRANCHISE_PAYOUT_HMAC_KEY_FILE"), timeout: 10 * time.Second, interval: 5 * time.Second, development: development}
	for key, target := range map[string]*time.Duration{"FRANCHISE_PAYOUT_TIMEOUT": &c.timeout, "FRANCHISE_PAYOUT_POLL_INTERVAL": &c.interval} {
		if value := get(key); value != "" {
			duration, err := time.ParseDuration(value)
			if err != nil {
				return c, errors.New("invalid franchise payout duration")
			}
			*target = duration
		}
	}
	if c.timeout < time.Second || c.timeout > 30*time.Second || c.interval < time.Second || c.interval > time.Minute {
		return c, errors.New("franchise payout durations are outside limits")
	}
	raw := get("FRANCHISE_PAYOUT_PROVIDER_URL")
	if raw == "" {
		if c.tokenFile != "" || c.keyFile != "" {
			return c, errors.New("franchise payout provider settings must be configured together")
		}
		return c, nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") != "" || c.tokenFile == "" || c.keyFile == "" {
		return c, errors.New("invalid franchise payout provider settings")
	}
	ip := net.ParseIP(u.Hostname())
	loopback := strings.EqualFold(u.Hostname(), "localhost") || ip != nil && ip.IsLoopback()
	if u.Scheme != "https" && !(development && u.Scheme == "http" && loopback) {
		return c, errors.New("franchise payouts require HTTPS outside local development")
	}
	c.url = u
	return c, nil
}

func (c franchisePayoutConfig) provider() (franchisepayout.Provider, error) {
	if c.url == nil {
		return nil, nil
	}
	token, err := readRegularFile(c.tokenFile, 4096)
	if err != nil {
		return nil, err
	}
	key, err := readRegularFile(c.keyFile, 4096)
	if err != nil {
		return nil, err
	}
	return franchisepayout.NewHTTPProvider(franchisepayout.HTTPProviderConfig{BaseURL: c.url, Token: string(bytes.TrimSpace(token)), HMACSecret: bytes.TrimSpace(key), Timeout: c.timeout, Development: c.development})
}

func franchisePayoutLoop(ctx context.Context, logger *slog.Logger, service *franchisepayout.Service, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		for i := 0; i < 20 && ctx.Err() == nil; i++ {
			operation, cancel := context.WithTimeout(ctx, 45*time.Second)
			progress, err := service.RunOnce(operation)
			cancel()
			if err != nil {
				if ctx.Err() == nil {
					logger.Warn("franchise payout reconciliation will retry")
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
