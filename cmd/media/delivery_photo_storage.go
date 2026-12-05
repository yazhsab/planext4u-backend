package main

import (
	"context"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/google/uuid"
	"github.com/yazhsab/planext4u-backend/internal/media"
)

type deliveryPhotoRuntimeConfig struct {
	binding                              media.DeliveryPhotoStorageBinding
	scannerURL, processorURL             *url.URL
	scannerTokenFile, processorTokenFile string
}

func deliveryPhotoStorageConfig(lookup func(string) (string, bool), legacyBucket string) (deliveryPhotoRuntimeConfig, error) {
	var cfg deliveryPhotoRuntimeConfig
	value := func(name string) string { return requiredValue(lookup, "MEDIA_DELIVERY_PHOTO_"+name) }
	switch value("STORAGE_ENABLED") {
	case "", "false":
		return cfg, nil
	case "true":
	default:
		return cfg, media.ErrInvalidRequest
	}
	tenant, tErr := uuid.Parse(value("TENANT_ID"))
	generation, gErr := uuid.Parse(value("NAMESPACE_ID"))
	if tErr != nil || gErr != nil || tenant.String() != value("TENANT_ID") || generation.String() != value("NAMESPACE_ID") {
		return cfg, media.ErrInvalidRequest
	}
	cfg.binding = media.DeliveryPhotoStorageBinding{GenerationID: generation, TenantID: tenant, Country: value("COUNTRY"), Partition: value("AWS_PARTITION"), AccountID: value("AWS_ACCOUNT_ID"), Region: value("AWS_REGION"),
		OriginalBucket: value("ORIGINAL_BUCKET"), ProcessedBucket: value("PROCESSED_BUCKET"), KeyPrefix: "tenants/" + tenant.String() + "/owners/",
		UploadRoleARN: value("UPLOAD_ROLE_ARN"), ProcessorRoleARN: value("PROCESSOR_ROLE_ARN"), ErasureRoleARN: value("ERASURE_ROLE_ARN")}
	if _, err := cfg.binding.Fingerprint(); err != nil {
		return deliveryPhotoRuntimeConfig{}, err
	}
	for _, bucket := range []string{cfg.binding.OriginalBucket, cfg.binding.ProcessedBucket} {
		if bucket == legacyBucket || bucket == requiredValue(lookup, "MEDIA_SIGNATURE_ORIGINAL_BUCKET") {
			return deliveryPhotoRuntimeConfig{}, media.ErrInvalidRequest
		}
	}
	var err error
	cfg.scannerURL, err = parseEndpoint(value("SCANNER_URL"))
	if err != nil || cfg.scannerURL.Scheme != "https" {
		return deliveryPhotoRuntimeConfig{}, media.ErrInvalidRequest
	}
	cfg.processorURL, err = parseEndpoint(value("PROCESSOR_URL"))
	if err != nil || cfg.processorURL.Scheme != "https" {
		return deliveryPhotoRuntimeConfig{}, media.ErrInvalidRequest
	}
	cfg.scannerTokenFile, cfg.processorTokenFile = value("SCANNER_TOKEN_FILE"), value("PROCESSOR_TOKEN_FILE")
	if !filepath.IsAbs(cfg.scannerTokenFile) || !filepath.IsAbs(cfg.processorTokenFile) || cfg.scannerTokenFile == cfg.processorTokenFile {
		return deliveryPhotoRuntimeConfig{}, media.ErrInvalidRequest
	}
	return cfg, nil
}

func configureDeliveryPhotoStorage(ctx context.Context, lookup func(string) (string, bool), runtime runtimeConfig, repository *media.PostgresRepository, service *media.Service, legacyScannerToken string) (*media.S3DeliveryPhotoStorage, error) {
	cfg, err := deliveryPhotoStorageConfig(lookup, runtime.bucket)
	if err != nil || cfg.scannerURL == nil {
		return nil, err
	}
	if err := repository.DeliveryPhotoStorageReady(ctx, cfg.binding); err != nil {
		return nil, err
	}
	scannerToken, err := readRegularFile(cfg.scannerTokenFile, 4096)
	if err != nil {
		return nil, media.ErrInvalidRequest
	}
	processorToken, err := readRegularFile(cfg.processorTokenFile, 4096)
	if err != nil {
		return nil, media.ErrInvalidRequest
	}
	scanToken, processToken := strings.TrimSpace(string(scannerToken)), strings.TrimSpace(string(processorToken))
	if scanToken == strings.TrimSpace(legacyScannerToken) || processToken == strings.TrimSpace(legacyScannerToken) || scanToken == processToken {
		return nil, media.ErrInvalidRequest
	}
	scanner, err := media.NewHTTPMalwareScanner(cfg.scannerURL, &http.Client{Timeout: runtime.scannerTimeout}, scanToken)
	if err != nil {
		return nil, err
	}
	processor, err := media.NewHTTPDeliveryPhotoProcessor(cfg.processorURL, &http.Client{Timeout: 30 * time.Second}, processToken)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 6 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	base, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(cfg.binding.Region), awsconfig.WithHTTPClient(client))
	if err != nil {
		return nil, err
	}
	storage, err := media.NewS3DeliveryPhotoStorage(ctx, base, cfg.binding, time.Now)
	if err != nil {
		return nil, err
	}
	if err := service.SetDeliveryPhotoStorage(storage, scanner, processor); err != nil {
		return nil, err
	}
	return storage, nil
}
