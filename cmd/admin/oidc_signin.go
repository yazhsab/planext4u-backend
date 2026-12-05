package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/yazhsab/planext4u-backend/internal/adminshell"
	platformconfig "github.com/yazhsab/planext4u-backend/internal/platform/config"
)

func configureOIDCSignIn(ctx context.Context, lookup func(string) (string, bool), runtime runtimeConfig,
	sessions *adminshell.PostgresSessionStore, policy adminshell.PolicyReader, flowKey []byte) (http.Handler, error) {
	issuer := requiredValue(lookup, "ADMIN_OIDC_ISSUER")
	clientID := requiredValue(lookup, "ADMIN_OIDC_CLIENT_ID")
	secretFile := requiredValue(lookup, "ADMIN_OIDC_CLIENT_SECRET_FILE")
	subjectsFile := requiredValue(lookup, "ADMIN_OIDC_SUBJECTS_FILE")
	redirectURI := requiredValue(lookup, "ADMIN_OIDC_REDIRECT_URI")
	acr := requiredValue(lookup, "ADMIN_OIDC_MFA_ACR")
	values := []string{issuer, clientID, secretFile, subjectsFile, redirectURI}
	if !slices.ContainsFunc(values, func(value string) bool { return value != "" }) && acr == "" {
		return adminshell.UnconfiguredOIDCSignInHandler(), nil
	}
	if slices.Contains(values, "") {
		return nil, errors.New("administrator OIDC settings are incomplete")
	}
	redirect, err := url.Parse(redirectURI)
	if err != nil || !slices.Contains(runtime.allowedOrigins, redirect.Scheme+"://"+redirect.Host) {
		return nil, errors.New("administrator OIDC redirect origin must be an allowed portal origin")
	}
	secret, err := readRegularFile(secretFile, 4096)
	if err != nil || len(bytes.TrimSpace(secret)) == 0 {
		return nil, errors.New("administrator OIDC client secret is unavailable")
	}
	rawSubjects, err := readRegularFile(subjectsFile, 256*1024)
	if err != nil {
		return nil, errors.New("administrator OIDC subject file is unavailable")
	}
	var subjects []adminshell.OIDCSubject
	decoder := json.NewDecoder(bytes.NewReader(rawSubjects))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&subjects) != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("administrator OIDC subject file is invalid")
	}
	return adminshell.NewOIDCSignInHandler(ctx, adminshell.OIDCSignInConfig{
		Issuer: issuer, ClientID: clientID, ClientSecret: strings.TrimSpace(string(secret)),
		RedirectURI: redirectURI, MFAACR: acr,
		AllowLoopbackHTTP: runtime.service.Environment == platformconfig.EnvironmentDevelopment,
		Subjects:          subjects, FlowKey: flowKey, Sessions: sessions, Policy: policy, Clock: time.Now,
		SessionTTL: runtime.sessionTTL,
	})
}
