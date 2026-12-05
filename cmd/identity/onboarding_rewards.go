package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/identity"
	"github.com/yazhsab/planext4u-backend/internal/onboardingreward"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

func decodeOnboardingKeys(raw []byte) (onboardingreward.Keys, error) {
	var input struct {
		DeviceKeyBase64     string `json:"device_key_base64"`
		CurrentSigningKeyID string `json:"current_signing_key_id"`
		SigningKeys         []struct {
			ID        string `json:"id"`
			KeyBase64 string `json:"key_base64"`
		} `json:"signing_keys"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if len(raw) > 16384 || d.Decode(&input) != nil || d.Decode(new(any)) != io.EOF || len(input.SigningKeys) < 1 || len(input.SigningKeys) > 8 {
		return onboardingreward.Keys{}, errors.New("onboarding reward keyring is invalid")
	}
	device, err := base64.StdEncoding.Strict().DecodeString(input.DeviceKeyBase64)
	if err != nil || len(device) != 32 {
		return onboardingreward.Keys{}, errors.New("onboarding reward keyring is invalid")
	}
	keys := onboardingreward.Keys{DeviceKey: device, CurrentSigningKeyID: input.CurrentSigningKeyID, SigningKeys: map[string][]byte{}}
	for _, entry := range input.SigningKeys {
		key, err := base64.StdEncoding.Strict().DecodeString(entry.KeyBase64)
		if err != nil || len(key) != 32 || keys.SigningKeys[entry.ID] != nil {
			return onboardingreward.Keys{}, errors.New("onboarding reward keyring is invalid")
		}
		keys.SigningKeys[entry.ID] = key
	}
	if _, err := onboardingreward.WalletAuthority(keys); err != nil {
		return onboardingreward.Keys{}, errors.New("onboarding reward keyring is invalid")
	}
	return keys, nil
}

func configureOnboardingRewards(ctx context.Context, identityPool *pgxpool.Pool, config runtimeConfig) (*onboardingreward.Service, func(), error) {
	if config.onboardingRewardKeyringFile == "" {
		return nil, func() {}, nil
	}
	raw, err := readSecretFile(config.onboardingRewardKeyringFile, 16384)
	if err != nil {
		return nil, nil, errors.New("onboarding reward keyring is unavailable or invalid")
	}
	keys, err := decodeOnboardingKeys(raw)
	if err != nil {
		return nil, nil, err
	}
	dsn, err := readSecretFile(config.onboardingWalletURLFile, 4096)
	if err != nil {
		return nil, nil, errors.New("onboarding wallet database configuration is unavailable or invalid")
	}
	options, err := databaseConfig(strings.TrimSpace(string(dsn)), config)
	if err != nil {
		return nil, nil, err
	}
	// The identity owner never acquires wallet privileges. This independently
	// bounded pool uses a dedicated wallet runtime credential.
	walletPool, err := pgxpool.NewWithConfig(ctx, options)
	if err != nil {
		return nil, nil, errors.New("onboarding wallet database is unavailable")
	}
	cleanup := walletPool.Close
	authority, err := onboardingreward.WalletAuthority(keys)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	credit, err := wallet.NewOnboardingService(walletPool, time.Now, authority)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	service, err := onboardingreward.NewService(identityPool, time.Now, credit, keys)
	if err == nil {
		err = service.Ready(ctx)
	}
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return service, cleanup, nil
}

func onboardingRecoveryLoop(ctx context.Context, logger *slog.Logger, rewards *onboardingreward.Service) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		if _, err := rewards.RunOnce(ctx, 100); err != nil && ctx.Err() == nil {
			logger.Warn("registration reward recovery pending", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func observeRewardCompletion(ctx context.Context, logger *slog.Logger, rewards *onboardingreward.Service, actor identity.TrustedIdentity, onboarding bool) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, err := rewards.Register(ctx, actor)
	if err == nil && onboarding {
		_, err = rewards.CompleteOnboarding(ctx, actor)
	}
	if err != nil && !errors.Is(err, onboardingreward.ErrDisabled) && !errors.Is(err, onboardingreward.ErrIneligible) && ctx.Err() == nil {
		logger.Warn("registration reward completion pending", "error", err)
	}
}
