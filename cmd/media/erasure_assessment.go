package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/yazhsab/planext4u-backend/internal/erasureassessment"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/sessionauthority"
)

type mediaErasureRuntime struct {
	assessment *media.ErasureAssessment
	handler    http.Handler
}

func configureMediaErasureAssessment(ctx context.Context, repository *media.PostgresRepository, objects *media.S3Adapter, lookup func(string) (string, bool), bound ...media.ErasureAssessmentOptions) (*mediaErasureRuntime, error) {
	invalid := errors.New("media erasure assessment requires a dedicated key and tenant-country scopes")
	if len(bound) > 1 {
		return nil, invalid
	}
	enabled, _ := lookup("MEDIA_ERASURE_ASSESSMENT_ENABLED")
	keyFile, _ := lookup("MEDIA_ERASURE_ASSESSMENT_HMAC_KEY_FILE")
	rawScopes, _ := lookup("MEDIA_ERASURE_ASSESSMENT_SCOPES_JSON")
	versions, _ := lookup("MEDIA_ERASURE_ASSESSMENT_VERSIONS_ENABLED")
	if versions != "" && versions != "false" && (versions != "true" || enabled != "true") {
		return nil, errors.New("media version observation requires the enabled media erasure assessment")
	}
	namespaces, _ := lookup("MEDIA_ERASURE_ASSESSMENT_OBSERVE_VERSION_NAMESPACE")
	if namespaces != "" && namespaces != "false" && (namespaces != "true" || enabled != "true") {
		return nil, errors.New("media version namespace observation requires the enabled media erasure assessment")
	}
	if enabled == "" || enabled == "false" {
		if keyFile != "" || rawScopes != "" {
			return nil, invalid
		}
		return nil, nil
	}
	if enabled != "true" || len(rawScopes) > 64<<10 || strings.TrimSpace(keyFile) != keyFile {
		return nil, invalid
	}
	var scopes []media.ErasureAssessmentScope
	decoder := json.NewDecoder(strings.NewReader(rawScopes))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&scopes) != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, invalid
	}
	key, err := sessionauthority.ReadKey(keyFile)
	if err != nil {
		return nil, invalid
	}
	options := media.ErasureAssessmentOptions{
		Scopes: scopes, ObserveVersions: versions == "true", ObserveVersionNamespace: namespaces == "true",
	}
	if len(bound) == 1 {
		options.DeliveryPhotoStorage = bound[0].DeliveryPhotoStorage
		options.SignatureOriginalStorage = bound[0].SignatureOriginalStorage
	}
	assessment, err := media.NewErasureAssessment(repository, objects, options)
	if err != nil {
		return nil, invalid
	}
	if err = assessment.Ready(ctx); err != nil {
		return nil, err
	}
	handler, err := erasureassessment.NewMediaServer(assessment, key)
	if err != nil {
		return nil, err
	}
	return &mediaErasureRuntime{assessment: assessment, handler: handler}, nil
}
