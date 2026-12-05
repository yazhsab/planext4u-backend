package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"net"
	"path/filepath"

	"github.com/yazhsab/planext4u-backend/internal/carrier"
	"github.com/yazhsab/planext4u-backend/internal/carrierruntime"
	platformconfig "github.com/yazhsab/planext4u-backend/internal/platform/config"
)

type runtimeConfig struct {
	service                platformconfig.Config
	enabled                bool
	databaseFile, keysFile string
}

func loadConfig(lookup func(string) (string, bool)) (runtimeConfig, error) {
	flag, _ := lookup("CARRIER_CONSIGNMENT_VERIFIER_ENABLED")
	switch flag {
	case "", "false":
		return runtimeConfig{}, nil
	case "true":
	default:
		return runtimeConfig{}, carrierruntime.ErrUnavailable
	}
	for _, name := range []string{"CARRIER_CALLBACK_DATABASE_URL_FILE", "CARRIER_CALLBACK_ACCOUNTS_FILE"} {
		if value, _ := lookup(name); value != "" {
			return runtimeConfig{}, carrierruntime.ErrUnavailable
		}
	}
	settings, err := platformconfig.LoadFrom(func(key string) (string, bool) {
		if value, ok := lookup(key); ok && value != "" {
			return value, true
		}
		switch key {
		case "SERVICE_NAME":
			return "planext4u-carrier-consignment-verifier", true
		case "HTTP_ADDRESS":
			return "127.0.0.1:8096", true
		default:
			return "", false
		}
	})
	if err != nil {
		return runtimeConfig{}, carrierruntime.ErrUnavailable
	}
	host, _, err := net.SplitHostPort(settings.HTTPAddress)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return runtimeConfig{}, carrierruntime.ErrUnavailable
	}
	databaseFile, _ := lookup("CARRIER_CONSIGNMENT_VERIFIER_DATABASE_URL_FILE")
	keysFile, _ := lookup("CARRIER_CONSIGNMENT_VERIFIER_KEYS_FILE")
	if !filepath.IsAbs(databaseFile) || !filepath.IsAbs(keysFile) || filepath.Clean(databaseFile) == filepath.Clean(keysFile) {
		return runtimeConfig{}, carrierruntime.ErrUnavailable
	}
	return runtimeConfig{service: settings, enabled: true, databaseFile: databaseFile, keysFile: keysFile}, nil
}

type keyFile struct {
	AuthorityID  string `json:"authority_id"`
	GenerationID string `json:"generation_id"`
	TenantID     string `json:"tenant_id"`
	Country      string `json:"country"`
	VendorID     string `json:"vendor_id"`
	PublicKey    []byte `json:"verification_key_base64"`
}

func loadPublicKeys(path string) ([]carrier.ConsignmentEvidenceAuthority, error) {
	body, err := carrierruntime.ReadPrivateFile(path, 32<<10)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	var entries []keyFile
	if decoder.Decode(&entries) != nil || decoder.Decode(&struct{}{}) != io.EOF || len(entries) < 1 || len(entries) > 32 {
		return nil, carrierruntime.ErrUnavailable
	}
	keys := make([]carrier.ConsignmentEvidenceAuthority, 0, len(entries))
	for _, entry := range entries {
		if len(entry.PublicKey) != ed25519.PublicKeySize {
			return nil, carrierruntime.ErrUnavailable
		}
		keys = append(keys, carrier.ConsignmentEvidenceAuthority{ID: entry.AuthorityID, GenerationID: entry.GenerationID,
			TenantID: entry.TenantID, Country: entry.Country, VendorID: entry.VendorID, VerificationKey: ed25519.PublicKey(entry.PublicKey)})
	}
	return keys, nil
}
