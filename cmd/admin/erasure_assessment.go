package main

import (
	"bytes"
	"fmt"

	"github.com/yazhsab/planext4u-backend/internal/erasureassessment"
	"github.com/yazhsab/planext4u-backend/internal/sessionauthority"
)

func configureIdentityErasureAssessment(lookup func(string) (string, bool), registryEnabled, development bool) (*erasureassessment.Client, error) {
	base, _ := lookup("IDENTITY_ERASURE_ASSESSMENT_BASE_URL")
	keyFile, _ := lookup("IDENTITY_ERASURE_ASSESSMENT_HMAC_KEY_FILE")
	if base == "" && keyFile == "" {
		return nil, nil
	}
	if !registryEnabled || base == "" || keyFile == "" {
		return nil, fmt.Errorf("identity erasure assessment requires the enabled registry, source origin and dedicated key file")
	}
	key, err := sessionauthority.ReadKey(keyFile)
	if err != nil {
		return nil, fmt.Errorf("load dedicated identity erasure assessment key: %w", err)
	}
	return erasureassessment.NewClient(base, key, development)
}

func configureMediaErasureAssessment(lookup func(string) (string, bool), registryEnabled, development bool) (*erasureassessment.MediaClient, error) {
	base, _ := lookup("MEDIA_ERASURE_ASSESSMENT_BASE_URL")
	keyFile, _ := lookup("MEDIA_ERASURE_ASSESSMENT_HMAC_KEY_FILE")
	if base == "" && keyFile == "" {
		return nil, nil
	}
	if !registryEnabled || base == "" || keyFile == "" {
		return nil, fmt.Errorf("media erasure assessment requires the enabled registry, source origin and dedicated key file")
	}
	key, err := sessionauthority.ReadKey(keyFile)
	if err != nil {
		return nil, fmt.Errorf("load dedicated media erasure assessment key: %w", err)
	}
	if identityKeyFile, _ := lookup("IDENTITY_ERASURE_ASSESSMENT_HMAC_KEY_FILE"); identityKeyFile != "" {
		identityKey, err := sessionauthority.ReadKey(identityKeyFile)
		if err != nil || bytes.Equal(bytes.TrimRight(key, "\x00"), bytes.TrimRight(identityKey, "\x00")) {
			return nil, fmt.Errorf("media and identity erasure assessments require different keys")
		}
	}
	return erasureassessment.NewMediaClient(base, key, development)
}
