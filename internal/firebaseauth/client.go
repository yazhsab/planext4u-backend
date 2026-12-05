// Package firebaseauth initializes the Firebase Admin Auth client for one
// explicitly configured project. Credentials never come from a mobile request.
package firebaseauth

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"regexp"

	firebase "firebase.google.com/go/v4"
	"firebase.google.com/go/v4/auth"
	"google.golang.org/api/option"
)

var projectPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)

func ValidProjectID(project string) bool { return projectPattern.MatchString(project) }

func NewClient(project string, credentials []byte) (*auth.Client, error) {
	var config struct {
		Type           string `json:"type"`
		Project        string `json:"project_id"`
		TokenURI       string `json:"token_uri"`
		UniverseDomain string `json:"universe_domain"`
	}
	if !ValidProjectID(project) ||
		json.Unmarshal(credentials, &config) != nil ||
		config.Type != "service_account" || config.Project != project ||
		config.TokenURI != "https://oauth2.googleapis.com/token" ||
		(config.UniverseDomain != "" && config.UniverseDomain != "googleapis.com") ||
		os.Getenv("FIREBASE_AUTH_EMULATOR_HOST") != "" {
		return nil, errors.New("invalid Firebase Auth project or service account")
	}
	// The SDK can retain the constructor context in its OAuth token source.
	// Individual verification and user lookups carry their own deadlines.
	ctx := context.Background()
	app, err := firebase.NewApp(ctx, &firebase.Config{ProjectID: project},
		option.WithAuthCredentialsJSON(option.ServiceAccount, credentials))
	if err != nil {
		return nil, errors.New("could not initialize Firebase Auth")
	}
	client, err := app.Auth(ctx)
	if err != nil {
		return nil, errors.New("could not initialize Firebase Auth")
	}
	return client, nil
}
