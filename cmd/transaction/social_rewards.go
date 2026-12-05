package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"

	"github.com/yazhsab/planext4u-backend/internal/social"
)

type creatorKeyFile struct {
	CurrentKeyID string `json:"current_key_id"`
	Keys         []struct {
		ID        string `json:"id"`
		KeyBase64 string `json:"key_base64"`
	} `json:"keys"`
}

func decodeCreatorKeys(raw []byte) (map[string][]byte, string, error) {
	var input creatorKeyFile
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if len(raw) > 16384 || d.Decode(&input) != nil || d.Decode(new(any)) != io.EOF || len(input.Keys) < 1 || len(input.Keys) > 8 {
		return nil, "", errors.New("creator reward keyring is invalid")
	}
	keys := make(map[string][]byte, len(input.Keys))
	for _, entry := range input.Keys {
		key, err := base64.StdEncoding.Strict().DecodeString(entry.KeyBase64)
		if err != nil || len(key) != 32 || entry.ID == "" || keys[entry.ID] != nil {
			return nil, "", errors.New("creator reward keyring is invalid")
		}
		keys[entry.ID] = key
	}
	if keys[input.CurrentKeyID] == nil {
		return nil, "", errors.New("creator reward keyring is invalid")
	}
	return keys, input.CurrentKeyID, nil
}

func configureCreatorRewards(ctx context.Context, service *social.PostgresService, path string) error {
	if path == "" {
		service.EnableCreatorRewards(false)
		return nil
	}
	raw, err := readSecret(path, 16384)
	if err != nil {
		return errors.New("creator reward keyring is unavailable or invalid")
	}
	keys, current, err := decodeCreatorKeys(raw)
	if err != nil {
		return err
	}
	if err = service.SetCreatorDeviceKeys(keys, current); err != nil {
		return errors.New("creator reward keyring is invalid")
	}
	if err = service.CreatorRewardsReady(ctx); err != nil {
		return err
	}
	service.EnableCreatorRewards(true)
	return nil
}
