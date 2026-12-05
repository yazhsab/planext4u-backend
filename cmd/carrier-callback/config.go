package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"

	"github.com/yazhsab/planext4u-backend/internal/carrier"
	"github.com/yazhsab/planext4u-backend/internal/carrierruntime"
	platformconfig "github.com/yazhsab/planext4u-backend/internal/platform/config"
)

type runtimeConfig struct {
	service                    platformconfig.Config
	enabled                    bool
	databaseFile, accountsFile string
}

func loadConfig(lookup func(string) (string, bool)) (runtimeConfig, error) {
	enabled, _ := lookup("CARRIER_CALLBACK_ENABLED")
	switch enabled {
	case "", "false":
		return runtimeConfig{}, nil
	case "true":
	default:
		return runtimeConfig{}, errUnavailable
	}
	for _, key := range []string{"CARRIER_CONSIGNMENT_VERIFIER_DATABASE_URL_FILE", "CARRIER_CONSIGNMENT_VERIFIER_KEYS_FILE"} {
		if value, _ := lookup(key); value != "" {
			return runtimeConfig{}, errUnavailable
		}
	}
	settings, err := platformconfig.LoadFrom(func(key string) (string, bool) {
		if value, exists := lookup(key); exists && value != "" {
			return value, true
		}
		switch key {
		case "SERVICE_NAME":
			return "planext4u-carrier-callback", true
		case "HTTP_ADDRESS":
			return "127.0.0.1:8095", true
		default:
			return "", false
		}
	})
	if err != nil {
		return runtimeConfig{}, errUnavailable
	}
	host, _, err := net.SplitHostPort(settings.HTTPAddress)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return runtimeConfig{}, errUnavailable
	}
	databaseFile, _ := lookup("CARRIER_CALLBACK_DATABASE_URL_FILE")
	accountsFile, _ := lookup("CARRIER_CALLBACK_ACCOUNTS_FILE")
	if databaseFile == "" || accountsFile == "" || databaseFile == accountsFile {
		return runtimeConfig{}, errUnavailable
	}
	return runtimeConfig{service: settings, enabled: true, databaseFile: databaseFile, accountsFile: accountsFile}, nil
}

type accountFile struct {
	AuthorityID  string `json:"authority_id"`
	GenerationID string `json:"generation_id"`
	TenantID     string `json:"tenant_id"`
	Country      string `json:"country"`
	SigningKey   []byte `json:"signing_key_base64"`
}

func loadAccounts(path string) ([]carrier.Authority, error) {
	payload, err := carrierruntime.ReadPrivateFile(path, 32<<10)
	if err != nil {
		return nil, err
	}
	defer clear(payload)
	var entries []accountFile
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&entries); err != nil || len(entries) == 0 || len(entries) > 32 {
		return nil, errUnavailable
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, errUnavailable
	}
	accounts := make([]carrier.Authority, len(entries))
	for i, entry := range entries {
		accounts[i] = carrier.Authority{ID: entry.AuthorityID, GenerationID: entry.GenerationID,
			TenantID: entry.TenantID, Country: entry.Country, SigningKey: entry.SigningKey}
	}
	return accounts, nil
}
