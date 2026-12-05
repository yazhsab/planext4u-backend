package main

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/firebaseauth"
	"github.com/yazhsab/planext4u-backend/internal/notification"
)

type emailRuntime struct {
	provider, apiKeyFile                   string
	from, region, project, authCredentials string
}

func loadEmailRuntime(lookup func(string) (string, bool)) (emailRuntime, error) {
	config := emailRuntime{
		provider:        strings.ToLower(requiredValue(lookup, "EMAIL_PROVIDER")),
		region:          requiredValue(lookup, "SES_REGION"),
		project:         requiredValue(lookup, "FIREBASE_AUTH_PROJECT_ID"),
		authCredentials: requiredValue(lookup, "FIREBASE_AUTH_SERVICE_ACCOUNT_FILE"),
	}
	sesFrom := requiredValue(lookup, "SES_FROM_EMAIL")
	resendFrom := requiredValue(lookup, "RESEND_FROM_EMAIL")
	config.apiKeyFile = requiredValue(lookup, "RESEND_API_KEY_FILE")
	if config.provider == "" && sesFrom == "" && config.region == "" && resendFrom == "" && config.apiKeyFile == "" {
		return emailRuntime{}, nil
	}
	if config.provider == "" {
		if resendFrom != "" || config.apiKeyFile != "" {
			config.provider = "resend"
		} else {
			config.provider = "ses"
		}
	}
	switch config.provider {
	case "ses":
		config.from = sesFrom
		if resendFrom != "" || config.apiKeyFile != "" || config.from == "" ||
			!regexp.MustCompile(`^[a-z]{2}-[a-z]+-[0-9]+$`).MatchString(config.region) {
			return emailRuntime{}, errors.New("SES email requires sender and region without Resend settings")
		}
	case "resend":
		config.from = resendFrom
		if sesFrom != "" || config.region != "" || config.from == "" || !filepath.IsAbs(config.apiKeyFile) {
			return emailRuntime{}, errors.New("Resend email requires sender and absolute API key file without SES settings")
		}
	default:
		return emailRuntime{}, errors.New("EMAIL_PROVIDER must be ses or resend")
	}
	if !firebaseauth.ValidProjectID(config.project) || !filepath.IsAbs(config.authCredentials) ||
		requiredValue(lookup, "NOTIFICATION_CONTACTABILITY_ENABLED") != "true" ||
		requiredValue(lookup, "FIREBASE_AUTH_EMULATOR_HOST") != "" {
		return emailRuntime{}, errors.New("email requires Firebase Auth credentials and current contactability checks without an emulator")
	}
	return config, nil
}

func configureEmail(ctx context.Context, pool *pgxpool.Pool, config emailRuntime, pushProject string, timeout time.Duration) (notification.Provider, error) {
	if pushProject != "" && config.project != pushProject {
		return nil, errors.New("Firebase Auth and push must use the same project")
	}
	if err := emailRecipientReady(ctx, pool); err != nil {
		return nil, err
	}
	credentials, err := readRegularFile(config.authCredentials, 64*1024)
	if err != nil {
		return nil, errors.New("Firebase Auth credentials are unavailable")
	}
	users, err := firebaseauth.NewClient(config.project, credentials)
	if err != nil {
		return nil, err
	}
	if config.provider == "resend" {
		key, err := readRegularFile(config.apiKeyFile, 4096)
		if err != nil {
			return nil, errors.New("Resend API key file is unavailable")
		}
		return notification.NewResendEmailProvider(config.from, users, strings.TrimSpace(string(key)), timeout)
	}
	settings, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(config.region),
		awsconfig.WithHTTPClient(&http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}),
		awsconfig.WithRetryer(func() aws.Retryer { return aws.NopRetryer{} }))
	if err != nil {
		return nil, errors.New("SES client configuration is unavailable")
	}
	sender := sesv2.NewFromConfig(settings, func(o *sesv2.Options) {
		o.BaseEndpoint = nil
	})
	return notification.NewSESEmailProvider(config.from, users, sender, timeout)
}

func emailRecipientReady(ctx context.Context, pool *pgxpool.Pool) error {
	var uid *string
	if err := pool.QueryRow(ctx, `SELECT identity.notification_firebase_recipient(
		'00000000-0000-0000-0000-000000000000','IN','email-readiness-probe')`).Scan(&uid); err != nil || uid != nil {
		return errors.New("verified email recipient authority is unavailable")
	}
	return nil
}
