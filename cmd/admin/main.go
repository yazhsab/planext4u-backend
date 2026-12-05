package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/adcashevidence"
	"github.com/yazhsab/planext4u-backend/internal/adgeography"
	"github.com/yazhsab/planext4u-backend/internal/adminops"
	"github.com/yazhsab/planext4u-backend/internal/adminpolicy"
	"github.com/yazhsab/planext4u-backend/internal/adminshell"
	"github.com/yazhsab/planext4u-backend/internal/adreconciliation"
	"github.com/yazhsab/planext4u-backend/internal/advertising"
	"github.com/yazhsab/planext4u-backend/internal/audiences"
	"github.com/yazhsab/planext4u-backend/internal/audit"
	"github.com/yazhsab/planext4u-backend/internal/classifiedgeo"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/configcms"
	"github.com/yazhsab/planext4u-backend/internal/erasureassessment"
	"github.com/yazhsab/planext4u-backend/internal/erasurepolicy"
	"github.com/yazhsab/planext4u-backend/internal/franchise"
	"github.com/yazhsab/planext4u-backend/internal/franchisepayout"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/governance"
	"github.com/yazhsab/planext4u-backend/internal/onboardingreward"
	"github.com/yazhsab/planext4u-backend/internal/organization"
	"github.com/yazhsab/planext4u-backend/internal/participants"
	platformconfig "github.com/yazhsab/planext4u-backend/internal/platform/config"
	"github.com/yazhsab/planext4u-backend/internal/platform/logging"
	"github.com/yazhsab/planext4u-backend/internal/platform/readiness"
	"github.com/yazhsab/planext4u-backend/internal/platform/server"
	"github.com/yazhsab/planext4u-backend/internal/platform/telemetry"
	"github.com/yazhsab/planext4u-backend/internal/promotions"
	"github.com/yazhsab/planext4u-backend/internal/qcommerce"
	"github.com/yazhsab/planext4u-backend/internal/qcommercedispatch"
	"github.com/yazhsab/planext4u-backend/internal/settlementintegration"
	"github.com/yazhsab/planext4u-backend/internal/social"
	"github.com/yazhsab/planext4u-backend/internal/supplierterms"
	"github.com/yazhsab/planext4u-backend/internal/supply"
	"github.com/yazhsab/planext4u-backend/internal/support"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
)

var version = "dev"

type runtimeConfig struct {
	advertising         advertising.RuntimeConfig
	rewardPolicyLimits  wallet.RewardPolicy
	service             platformconfig.Config
	databaseURLFile     string
	databaseURL         string
	databaseMaxConns    int32
	databaseMinConns    int32
	databaseMaxLifetime time.Duration
	exchangeSecretFile  string
	allowedOrigins      []string
	sessionTTL          time.Duration
	exchangeMaxSkew     time.Duration
	cleanupInterval     time.Duration
	cacheTTL            time.Duration
	requireMFA          bool
}

func main() { os.Exit(run()) }

func run() int {
	runtime, err := loadRuntimeConfig(os.LookupEnv)
	if err != nil {
		slog.Error("invalid administrator service settings", "error", err)
		return 2
	}
	logger, err := logging.New(os.Stdout, runtime.service.LogLevel)
	if err != nil {
		slog.Error("invalid logging configuration", "error", err)
		return 2
	}
	databaseURL, err := loadDatabaseURL(runtime)
	if err != nil {
		logger.Error("load administrator database configuration", "error", "database secret is unavailable or invalid")
		return 2
	}
	poolConfig, err := databaseConfig(databaseURL, runtime)
	if err != nil {
		logger.Error("configure administrator database", "error", err)
		return 2
	}
	startup, cancelStartup := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelStartup()
	pool, err := pgxpool.NewWithConfig(startup, poolConfig)
	if err != nil {
		logger.Error("create administrator database pool", "error", "database configuration is invalid")
		return 2
	}
	defer pool.Close()
	if err := pool.Ping(startup); err != nil {
		logger.Error("connect administrator database", "error", "database is unavailable")
		return 1
	}
	advertisingRuntime, err := advertising.OpenRuntime(startup, poolConfig, "planext4u_admin_runtime", runtime.advertising, runtime.service.Environment == platformconfig.EnvironmentDevelopment)
	if err != nil {
		logger.Error("configure advertising runtime", "error", "advertising configuration is invalid or unavailable")
		return 2
	}
	defer advertisingRuntime.Close()
	exchangeSecret, err := readRegularFile(runtime.exchangeSecretFile, 4096)
	exchangeSecret = bytes.TrimSpace(exchangeSecret)
	if err != nil || len(exchangeSecret) < 32 {
		logger.Error("load administrator session exchange key", "error", "session exchange key is unavailable or invalid")
		return 2
	}

	sessions, err := adminshell.NewPostgresSessionStore(pool, time.Now)
	if err != nil {
		logger.Error("configure administrator sessions", "error", err)
		return 2
	}
	configurationRepository, err := configcms.NewPostgresRepository(pool)
	if err != nil {
		logger.Error("configure administrator CMS repository", "error", err)
		return 2
	}
	configurationCache, err := configcms.NewCachedRepository(configurationRepository, runtime.cacheTTL, time.Now)
	if err != nil {
		logger.Error("configure administrator CMS cache", "error", err)
		return 2
	}
	publisher, err := configcms.NewPublisher(configurationRepository, configurationCache, nil, time.Now)
	if err != nil {
		logger.Error("configure administrator CMS publication", "error", err)
		return 2
	}
	publication, err := configcms.NewPublicationServiceWithWorkspace(configurationRepository, configurationRepository, configurationRepository, publisher, time.Now)
	if err != nil {
		logger.Error("configure administrator CMS publication service", "error", err)
		return 2
	}
	cmsExecutor, err := configcms.NewAdminOperationExecutor(publication)
	if err != nil {
		logger.Error("configure administrator CMS command executor", "error", err)
		return 2
	}
	domainExecutor, err := adminops.NewPostgresDomainExecutor(pool, time.Now)
	if err != nil {
		logger.Error("configure administrator domain executor", "error", err)
		return 2
	}
	controlExecutor, err := adminops.NewPostgresControlPlaneExecutor(pool, time.Now)
	if err != nil {
		logger.Error("configure published control plane executor", "error", err)
		return 2
	}
	cmsRoute := adminops.ExecuteFunc(func(principal adminops.Principal, change adminops.Change) error {
		if change.Command.Action == adminops.ActionCMSPublish {
			return cmsExecutor.Execute(principal, change)
		}
		return domainExecutor.Execute(principal, change)
	})
	franchiseService, err := franchise.NewService(pool, time.Now)
	if err != nil {
		logger.Error("configure franchise finance", "error", err)
		return 2
	}
	retainedRuntime, err := loadRetainedReturnsConfig(os.LookupEnv)
	if err != nil {
		logger.Error("configure retained return accounting", "error", err)
		return 2
	}
	if retainedRuntime.enabled {
		if err = franchiseService.EnableRetainedReturns(startup); err != nil {
			logger.Error("check retained return accounting authority", "error", err)
			return 1
		}
	}
	payoutRuntime, err := loadFranchisePayoutConfig(os.LookupEnv, runtime.service.Environment == platformconfig.EnvironmentDevelopment)
	if err != nil {
		logger.Error("configure franchise payout integration", "error", err)
		return 2
	}
	payoutProvider, err := payoutRuntime.provider()
	if err != nil {
		logger.Error("load franchise payout integration", "error", "provider credentials are unavailable or invalid")
		return 2
	}
	payoutService, err := franchisepayout.NewService(pool, payoutProvider, time.Now)
	if err != nil {
		logger.Error("configure durable franchise payouts", "error", err)
		return 2
	}
	franchiseExecutor, err := adminops.NewFranchiseExecutorWithPayouts(franchiseService, payoutService, domainExecutor, time.Now)
	if err != nil {
		logger.Error("configure governed franchise executor", "error", err)
		return 2
	}
	organizationService, err := organization.NewService(pool, time.Now)
	if err != nil {
		logger.Error("configure organization service", "error", err)
		return 2
	}
	organizationExecutor, err := adminops.NewOrganizationExecutor(organizationService, controlExecutor, time.Now)
	if err != nil {
		logger.Error("configure governed organization executor", "error", err)
		return 2
	}
	policyService, err := adminpolicy.NewService(pool, time.Now)
	if err != nil {
		logger.Error("configure administrator access policy", "error", err)
		return 2
	}
	franchiseExecutor.SetRetainedCostAuthorizer(policyService)
	promotionEnabled, err := promotionsEnabled(os.LookupEnv)
	if err != nil {
		logger.Error("configure campaign publication")
		return 2
	}
	promotionService, err := promotions.NewService(pool, time.Now)
	if err != nil {
		logger.Error("configure campaign authority")
		return 2
	}
	if err = promotionReady(startup, promotionEnabled, promotionService); err != nil {
		logger.Error("check campaign publication authority")
		return 1
	}
	promotionExecutor, err := adminops.NewPromotionsExecutor(promotionService, policyService, promotionEnabled, time.Now)
	if err != nil {
		logger.Error("configure governed campaigns")
		return 2
	}
	policyExecutor, err := adminpolicy.NewExecutor(policyService, controlExecutor)
	if err != nil {
		logger.Error("configure governed access policy executor", "error", err)
		return 2
	}
	participantService, err := participants.NewService(pool, time.Now)
	if err != nil {
		logger.Error("configure participant lifecycle", "error", err)
		return 2
	}
	participantExecutor, err := adminops.NewParticipantsExecutor(participantService, policyExecutor, time.Now)
	if err != nil {
		logger.Error("configure governed participant lifecycle", "error", err)
		return 2
	}
	audienceService, err := audiences.NewService(pool, time.Now)
	if err != nil {
		logger.Error("configure audience grouping", "error", err)
		return 2
	}
	audienceExecutor, err := adminops.NewAudiencesExecutor(audienceService, participantExecutor, time.Now)
	if err != nil {
		logger.Error("configure governed audience grouping", "error", err)
		return 2
	}
	commercialGeoService, err := commercialgeo.NewService(pool, time.Now)
	if err != nil {
		logger.Error("configure commercial geography", "error", err)
		return 2
	}
	commercialGeoExecutor, err := adminops.NewCommercialGeoExecutor(commercialGeoService, organizationExecutor, time.Now)
	if err != nil {
		logger.Error("configure governed commercial geography", "error", err)
		return 2
	}
	qcommerceService, err := qcommerce.NewService(pool, time.Now)
	if err != nil {
		logger.Error("configure warehouse and hub authority", "error", err)
		return 2
	}
	if err := configureAdminNewActivity(startup, os.LookupEnv, commercialGeoService, qcommerceService); err != nil {
		logger.Error("configure prospective activity authority", "error", err)
		return 2
	}
	facilityExecutor, err := adminops.NewQcommerceExecutor(qcommerceService, commercialGeoExecutor, time.Now)
	if err != nil {
		logger.Error("configure governed warehouse inventory", "error", err)
		return 2
	}
	classifiedGeography, err := classifiedgeo.NewService(pool, time.Now)
	if err != nil {
		logger.Error("configure district and neighborhood authority", "error", err)
		return 2
	}
	classifiedExecutor, err := adminops.NewClassifiedGeoExecutor(classifiedGeography, facilityExecutor, time.Now)
	if err != nil {
		logger.Error("configure governed district and neighborhood authority", "error", err)
		return 2
	}
	settlementService, err := fulfillment.NewPostgresService(pool, time.Now)
	if err != nil {
		logger.Error("configure settlement authority", "error", err)
		return 2
	}
	if _, err := settlementintegration.Configure(settlementService, os.LookupEnv, runtime.service.Environment == platformconfig.EnvironmentDevelopment); err != nil {
		logger.Error("configure verified settlement transfers", "error", "provider configuration is unavailable or invalid")
		return 2
	}
	settlementExecutor, err := adminops.NewSettlementExecutor(settlementService, domainExecutor, time.Now)
	if err != nil {
		logger.Error("configure governed settlement authority", "error", err)
		return 2
	}
	supplierPolicyService, err := supplierterms.NewService(pool, time.Now)
	if err != nil {
		logger.Error("configure original supplier agreements", "error", err)
		return 2
	}
	supplierPolicyExecutor, err := adminops.NewSupplierTermsExecutor(supplierPolicyService, settlementExecutor, time.Now)
	if err != nil {
		logger.Error("configure governed supplier agreements", "error", err)
		return 2
	}
	qdispatchService, err := qcommercedispatch.NewService(pool, time.Now, qcommercedispatch.Options{})
	if err != nil {
		logger.Error("configure warehouse dispatch policy", "error", err)
		return 2
	}
	qdispatchExecutor, err := adminops.NewQCommerceDispatchExecutor(qdispatchService, supplierPolicyExecutor, time.Now)
	if err != nil {
		logger.Error("configure governed warehouse dispatch policy", "error", err)
		return 2
	}
	registrationRewardPolicies, err := onboardingreward.NewPolicyService(pool, time.Now)
	if err != nil {
		logger.Error("configure registration reward policies", "error", err)
		return 2
	}
	creatorRewardPolicies, err := social.NewPostgresService(pool, time.Now, nil)
	if err != nil {
		logger.Error("configure creator reward policies", "error", err)
		return 2
	}
	if err := creatorRewardPolicies.SetCreatorPolicyLimits(runtime.rewardPolicyLimits); err != nil {
		logger.Error("configure creator reward policy limits", "error", err)
		return 2
	}
	rewardPolicyExecutor, err := adminops.NewRewardPoliciesExecutor(registrationRewardPolicies, creatorRewardPolicies, audienceExecutor, time.Now)
	if err != nil {
		logger.Error("configure governed reward policies", "error", err)
		return 2
	}
	advertisingExecutor, err := adminops.NewAdvertisingExecutor(advertisingRuntime.Service, rewardPolicyExecutor, time.Now)
	if err != nil {
		logger.Error("configure governed advertising")
		return 2
	}
	var advertisingPolicyExecutor adminops.Executor = advertisingExecutor
	var cashEvidence adcashevidence.Reader
	cashClient, cashScopes, err := configureAdvertisingCash(os.LookupEnv, runtime.service.Environment == platformconfig.EnvironmentDevelopment)
	if err != nil {
		logger.Error("configure advertising cash reconciliation", "error", err)
		return 2
	}
	if cashClient != nil {
		defer cashClient.CloseIdleConnections()
		cashEvidence = cashClient
	}
	geographyClient, cashScopes, err := configureAdvertisingGeography(os.LookupEnv, runtime.service.Environment == platformconfig.EnvironmentDevelopment, cashScopes)
	if err != nil {
		logger.Error("configure advertising geographic revenue")
		return 2
	}
	geographyPool, err := openAdvertisingGeographyPool(startup, poolConfig)
	if err != nil {
		logger.Error("configure advertising geographic database")
		return 2
	}
	defer geographyPool.Close()
	geographyService, err := adgeography.NewReadService(geographyPool)
	if err != nil {
		logger.Error("configure advertising geographic history")
		return 2
	}
	if geographyClient != nil {
		defer geographyClient.CloseIdleConnections()
		geographyService, err = adgeography.NewService(geographyPool, geographyClient, os.Getenv("ADVERTISING_GEOGRAPHY_AUTHORITY_ID"))
		if err != nil {
			logger.Error("configure advertising geographic evidence")
			return 2
		}
	}
	cashService := adreconciliation.NewService(geographyPool, cashEvidence)
	if cashClient != nil {
		cashExecutor, configureErr := adminops.NewAdvertisingCashExecutor(cashService, cashScopes, policyService, advertisingPolicyExecutor, time.Now)
		err = configureErr
		if err != nil {
			logger.Error("configure governed advertising cash reconciliation", "error", err)
			return 2
		}
		if geographyClient != nil {
			if err = cashExecutor.EnableGeography(geographyService); err != nil {
				logger.Error("configure governed advertising geographic revenue")
				return 2
			}
		}
		advertisingPolicyExecutor = cashExecutor
	}
	erasureEnabled, err := erasureRegistryEnabled(os.LookupEnv)
	if err != nil {
		logger.Error("configure erasure policy registry")
		return 2
	}
	erasureService, err := erasurepolicy.NewService(pool)
	if err != nil {
		logger.Error("configure erasure policy registry")
		return 2
	}
	policyService.SetErasureRegistryEnabled(erasureEnabled)
	preferenceErasureEnabled, err := notificationPreferenceErasureEnabled(os.LookupEnv, erasureEnabled)
	if err != nil {
		logger.Error("configure notification preference erasure", "error", err)
		return 2
	}
	erasureService.SetNotificationPreferenceErasureEnabled(preferenceErasureEnabled)
	policyService.SetNotificationPreferenceErasureEnabled(preferenceErasureEnabled)
	addressErasureEnabled, err := erasureActionEnabled(os.LookupEnv, erasureEnabled, "DATA_ERASURE_SAVED_ADDRESSES_ENABLED")
	if err != nil {
		logger.Error("configure saved address erasure", "error", err)
		return 2
	}
	privateMediaErasureEnabled, err := erasureActionEnabled(os.LookupEnv, erasureEnabled, "DATA_ERASURE_PRIVATE_MEDIA_VERSIONS_ENABLED")
	if err != nil {
		logger.Error("configure private media version erasure", "error", err)
		return 2
	}
	erasureService.SetCountryErasureEnabled(addressErasureEnabled, privateMediaErasureEnabled)
	policyService.SetCountryErasureEnabled(addressErasureEnabled, privateMediaErasureEnabled)
	readyIdentityErasureEnabled, err := erasureActionEnabled(os.LookupEnv, privateMediaErasureEnabled, "DATA_ERASURE_READY_IDENTITY_DOCUMENTS_ENABLED")
	if err != nil {
		logger.Error("configure ready identity document erasure", "error", err)
		return 2
	}
	erasureService.SetReadyIdentityDocumentErasureEnabled(readyIdentityErasureEnabled)
	policyService.SetReadyIdentityDocumentErasureEnabled(readyIdentityErasureEnabled)
	unusedSignatureErasureEnabled, err := erasureActionEnabled(os.LookupEnv, privateMediaErasureEnabled, "DATA_ERASURE_UNUSED_DELIVERY_SIGNATURES_ENABLED")
	if err != nil {
		logger.Error("configure unused delivery signature erasure", "error", err)
		return 2
	}
	erasureService.SetUnusedDeliverySignatureErasureEnabled(unusedSignatureErasureEnabled)
	policyService.SetUnusedDeliverySignatureErasureEnabled(unusedSignatureErasureEnabled)
	unusedPhotoTombstoneEnabled, err := erasureActionEnabled(os.LookupEnv, privateMediaErasureEnabled, "DATA_ERASURE_UNUSED_DELIVERY_PHOTO_TOMBSTONES_ENABLED")
	if err != nil {
		logger.Error("configure unused delivery photo tombstones", "error", err)
		return 2
	}
	erasureService.SetUnusedDeliveryPhotoTombstoneEnabled(unusedPhotoTombstoneEnabled)
	policyService.SetUnusedDeliveryPhotoTombstoneEnabled(unusedPhotoTombstoneEnabled)
	boundPhotoErasureEnabled, err := erasureActionEnabled(os.LookupEnv, privateMediaErasureEnabled, "DATA_ERASURE_BOUND_DELIVERY_PHOTOS_ENABLED")
	if err != nil {
		logger.Error("configure bound delivery photo erasure", "error", err)
		return 2
	}
	erasureService.SetBoundDeliveryPhotoErasureEnabled(boundPhotoErasureEnabled)
	policyService.SetBoundDeliveryPhotoErasureEnabled(boundPhotoErasureEnabled)
	boundSignatureErasureEnabled, err := erasureActionEnabled(os.LookupEnv, privateMediaErasureEnabled, "DATA_ERASURE_BOUND_DELIVERY_SIGNATURES_ENABLED")
	if err != nil {
		logger.Error("configure bound delivery signature erasure", "error", err)
		return 2
	}
	erasureService.SetBoundDeliverySignatureErasureEnabled(boundSignatureErasureEnabled)
	policyService.SetBoundDeliverySignatureErasureEnabled(boundSignatureErasureEnabled)
	boundSignatureRecoveryEnabled, err := erasureActionEnabled(os.LookupEnv, privateMediaErasureEnabled, "DATA_ERASURE_BOUND_SIGNATURE_RESTORE_RECOVERY_ENABLED")
	if err != nil {
		logger.Error("configure bound delivery signature restore recovery", "error", err)
		return 2
	}
	erasureService.SetBoundDeliverySignatureRestoreRecoveryEnabled(boundSignatureRecoveryEnabled)
	policyService.SetBoundDeliverySignatureRestoreRecoveryEnabled(boundSignatureRecoveryEnabled)
	boundPhotoRecoveryEnabled, err := erasureActionEnabled(os.LookupEnv, privateMediaErasureEnabled, "DATA_ERASURE_BOUND_DELIVERY_PHOTO_RESTORE_RECOVERY_ENABLED")
	if err != nil {
		logger.Error("configure bound delivery photo restore recovery", "error", err)
		return 2
	}
	erasureService.SetBoundDeliveryPhotoRestoreRecoveryEnabled(boundPhotoRecoveryEnabled)
	policyService.SetBoundDeliveryPhotoRestoreRecoveryEnabled(boundPhotoRecoveryEnabled)
	erasureExecutor, err := adminops.NewErasureExecutor(erasureService, policyService, advertisingPolicyExecutor, erasureEnabled, time.Now)
	if err != nil {
		logger.Error("configure governed erasure policy executor")
		return 2
	}
	var erasureReader *erasurepolicy.Service
	if erasureEnabled {
		erasureReader = erasureService
	}
	assessmentClient, err := configureIdentityErasureAssessment(os.LookupEnv, erasureEnabled, runtime.service.Environment == platformconfig.EnvironmentDevelopment)
	if err != nil {
		logger.Error("configure administrator identity erasure assessment", "error", err)
		return 2
	}
	var identityErasureAssessment erasureassessment.Reader
	if assessmentClient != nil {
		identityErasureAssessment = assessmentClient
		defer assessmentClient.CloseIdleConnections()
	}
	mediaAssessmentClient, err := configureMediaErasureAssessment(os.LookupEnv, erasureEnabled, runtime.service.Environment == platformconfig.EnvironmentDevelopment)
	if err != nil {
		logger.Error("configure administrator media erasure assessment", "error", err)
		return 2
	}
	var mediaErasureAssessment erasureassessment.MediaReader
	if mediaAssessmentClient != nil {
		mediaErasureAssessment = mediaAssessmentClient
		defer mediaAssessmentClient.CloseIdleConnections()
	}
	campaignExecutor := adminops.Executor(domainExecutor)
	if promotionEnabled {
		campaignExecutor = promotionExecutor
	}
	vendorPromotions, err := supply.NewPostgresService(pool, time.Now)
	if err != nil {
		logger.Error("configure vendor promotion review")
		return 2
	}
	campaignExecutor, err = adminops.NewVendorPromotionReviewExecutor(vendorPromotions, policyService, campaignExecutor, time.Now)
	if err != nil {
		logger.Error("configure governed vendor promotion review")
		return 2
	}
	router, err := adminops.NewRoutingExecutor(domainExecutor, map[adminops.Domain]adminops.Executor{
		adminops.DomainCampaign:     campaignExecutor,
		adminops.DomainFranchise:    franchiseExecutor,
		adminops.DomainSettlement:   qdispatchExecutor,
		adminops.DomainCMS:          cmsRoute,
		adminops.DomainPolicy:       erasureExecutor,
		adminops.DomainCountry:      classifiedExecutor,
		adminops.DomainIntelligence: controlExecutor,
		adminops.DomainContent:      controlExecutor,
		adminops.DomainEmergency:    controlExecutor,
	})
	if err != nil {
		logger.Error("configure administrator domain routing", "error", err)
		return 2
	}
	operations, err := adminops.NewPostgresService(pool, time.Now, router)
	if err != nil {
		logger.Error("configure administrator operations", "error", err)
		return 2
	}
	carrierApprovalsEnabled := false
	if raw, present := os.LookupEnv("CARRIER_CONSIGNMENT_APPROVAL_ENABLED"); present {
		switch raw {
		case "true":
			carrierApprovalsEnabled = true
		case "false":
		default:
			logger.Error("configure carrier consignment approval", "error", "invalid feature flag")
			return 2
		}
	}
	if carrierApprovalsEnabled && operations.EnableCarrierConsignmentApprovals(policyService, geographyPool) != nil {
		logger.Error("configure carrier consignment approval")
		return 2
	}
	boostRatePublicationEnabled := false
	if raw, present := os.LookupEnv("VENDOR_BOOST_RATE_PUBLICATION_ENABLED"); present {
		boostRatePublicationEnabled, err = strconv.ParseBool(strings.TrimSpace(raw))
		if err != nil {
			logger.Error("configure vendor BOOST rate publication", "error", "invalid feature flag")
			return 2
		}
	}
	if err := operations.EnableSegmentedPush(policyService); err != nil {
		logger.Error("configure segmented push approval", "error", err)
		return 2
	}
	if err := operations.EnableOrderEmailPublication(policyService); err != nil {
		logger.Error("configure order email template publication", "error", err)
		return 2
	}
	if boostRatePublicationEnabled && operations.EnableVendorBoostRates(policyService) != nil {
		logger.Error("configure vendor BOOST rate publication")
		return 2
	}
	var boostRateReader *adminshell.PostgresVendorBoostRateReader
	var boostRateWorkspace adminshell.VendorBoostRateReader
	if boostRatePublicationEnabled {
		boostRateReader, err = adminshell.NewPostgresVendorBoostRateReader(pool)
		if err != nil {
			logger.Error("configure vendor Boost rate head reader")
			return 2
		}
		boostRateWorkspace = boostRateReader
	}
	bankReplacementEnabled, err := supply.VendorBankReplacementEnabled(os.LookupEnv)
	if err != nil {
		logger.Error("configure vendor bank replacement", "error", "invalid feature flag")
		return 2
	}
	var bankReplacementReader adminshell.VendorBankReplacementReader
	var bankReplacementReady func(context.Context) error
	if bankReplacementEnabled {
		owner, err := supply.NewVendorBankReplacementService(pool)
		if err != nil || owner.Ready(startup) != nil || operations.EnableVendorBankReplacement(owner, policyService) != nil {
			logger.Error("configure vendor bank replacement", "error", "owner schema or grants are unavailable")
			return 2
		}
		bankReplacementReader = owner
		bankReplacementReady = owner.Ready
	}
	auditRepository, err := audit.NewPostgresRepository(pool)
	if err != nil {
		logger.Error("configure administrator audit repository", "error", err)
		return 2
	}
	auditService, err := audit.NewService(auditRepository, time.Now)
	if err != nil {
		logger.Error("configure administrator audit service", "error", err)
		return 2
	}
	authoring, err := configcms.NewAuthoringService(configurationRepository, time.Now)
	if err != nil {
		logger.Error("configure administrator CMS authoring", "error", err)
		return 2
	}
	workspaceAuthoring, err := configcms.NewWorkspaceAuthoringService(configurationRepository, time.Now)
	if err != nil {
		logger.Error("configure administrator CMS workspace authoring", "error", err)
		return 2
	}
	governanceService, err := governance.NewPostgresService(pool, time.Now)
	if err != nil {
		logger.Error("configure durable governance dashboard", "error", err)
		return 2
	}
	reportService, err := adminshell.NewPostgresReportService(pool, time.Now, exchangeSecret)
	if err != nil {
		logger.Error("configure governed report service", "error", err)
		return 2
	}
	supportRepository, err := support.NewPostgresRepository(pool)
	if err != nil {
		logger.Error("configure administrator support repository", "error", err)
		return 2
	}
	supportService, err := support.NewService(supportRepository, time.Now)
	if err != nil {
		logger.Error("configure administrator support service", "error", err)
		return 2
	}
	emailDeliveries, err := adminshell.NewPostgresEmailDeliveryReview(pool, policyService)
	if err != nil {
		logger.Error("configure administrator email delivery review", "error", err)
		return 2
	}
	adminHandler, err := adminshell.NewHandler(adminshell.Config{
		EmailDeliveries:       emailDeliveries,
		RegistrationRewards:   registrationRewardPolicies,
		Advertising:           advertisingRuntime.Service,
		AdvertisingCash:       cashService,
		AdvertisingCashScopes: cashScopes,
		AdvertisingGeography:  geographyService,
		CreatorRewards:        creatorRewardPolicies,
		Facilities:            qcommerceService,
		FacilityCycleCounts:   qcommerceService,
		Audiences:             audienceService,
		Participants:          participantService,
		CommercialGeography:   commercialGeoService,
		Organization:          organizationService,
		Policy:                policyService,
		Franchise:             franchiseService,
		RetainedReturns:       franchiseService,
		Promotions:            promotionService, PromotionsEnabled: promotionEnabled,
		VendorPromotionReviews: vendorPromotions,
		VendorBoostRates:       boostRateWorkspace,
		VendorBankReplacements: bankReplacementReader,
		ErasureRegistry:        erasureReader,

		IdentityErasureAssessment: identityErasureAssessment,
		MediaErasureAssessment:    mediaErasureAssessment,

		FranchisePayouts:    payoutService,
		Settlements:         settlementService,
		SupplierPolicies:    supplierPolicyService,
		QCommerceDispatch:   qdispatchService,
		ClassifiedGeography: classifiedGeography,
		Sessions:            sessions, Audit: auditService, Operations: operations, CMS: authoring, CMSWorkspace: workspaceAuthoring, Governance: governanceService, Support: supportService, Reports: reportService, Clock: time.Now, Logger: logger,
		AllowedOrigins: runtime.allowedOrigins, RequireMFA: runtime.requireMFA,
		AllowLoopbackHTTP: runtime.service.Environment == platformconfig.EnvironmentDevelopment,
	})
	if err != nil {
		logger.Error("configure administrator API", "error", err)
		return 2
	}
	governanceHandler, err := governance.NewHandler(governanceService)
	if err != nil {
		logger.Error("configure governance API", "error", err)
		return 2
	}
	exchangeHandler, err := adminshell.NewSessionExchangeHandler(adminshell.SessionExchangeConfig{
		Sessions: sessions, Secret: exchangeSecret, Clock: time.Now, SessionTTL: runtime.sessionTTL,
		MaxSkew: runtime.exchangeMaxSkew, RequireMFA: runtime.requireMFA,
	})
	if err != nil {
		logger.Error("configure administrator session exchange", "error", err)
		return 2
	}
	signInHandler, err := configureOIDCSignIn(startup, os.LookupEnv, runtime, sessions, policyService, exchangeSecret)
	if err != nil {
		logger.Error("configure administrator sign-in", "error", err)
		return 2
	}
	application := http.NewServeMux()
	application.Handle("/internal/v1/admin-sessions", exchangeHandler)
	application.Handle("/admin/api/v1/auth/", signInHandler)
	application.Handle("/admin/", adminHandler)
	application.Handle("/v1/governance/", governanceHandler)

	exportSources, err := configureAccountExportSources(startup, pool, os.LookupEnv)
	if err != nil {
		logger.Error("configure account export sources", "error", "source authentication, owner schema or configuration unavailable")
		return 2
	}

	checks := []readiness.Check{
		{Name: "database", Run: pool.Ping},
		{Name: "admin sessions", Run: sessions.Ready},
		{Name: "admin operations", Run: operations.Ready},
		{Name: "domain approvals", Run: domainExecutor.Ready},
		{Name: "control approvals", Run: controlExecutor.Ready},
		{Name: "advertising", Run: advertisingRuntime.Ready},
		{Name: "advertising geography reads", Run: geographyService.ReadyRead},
		{Name: "franchise", Run: franchiseService.Ready},
		{Name: "franchise payouts", Run: payoutService.Ready},
		{Name: "organization", Run: organizationService.Ready},
		{Name: "admin policy", Run: policyService.Ready},
		{Name: "participants", Run: participantService.Ready},
		{Name: "commercial geography", Run: commercialGeoService.Ready},
		{Name: "audiences", Run: audienceService.Ready},
		{Name: "quick commerce", Run: qcommerceService.Ready},
		{Name: "settlement payouts", Run: settlementService.PayoutReady},
		{Name: "configuration", Run: configurationRepository.Ready},
		{Name: "audit", Run: auditRepository.Ready},
		{Name: "governance", Run: governanceService.Ready},
		{Name: "support", Run: supportRepository.Ready},
		{Name: "email deliveries", Run: emailDeliveries.Ready},
		{Name: "segmented push", Run: emailDeliveries.SegmentedPushReady},
		{Name: "reports", Run: reportService.Ready},
		{Name: "supplier policy", Run: supplierPolicyService.Ready},
		{Name: "quick commerce dispatch", Run: qdispatchService.Ready},
		{Name: "classified geography", Run: classifiedGeography.Ready},
		{Name: "registration rewards", Run: registrationRewardPolicies.Ready},
		{Name: "creator rewards", Run: creatorRewardPolicies.CreatorPolicyReady},
		{Name: "vendor promotion reviews", Run: vendorPromotions.PromotionReviewReady},
		{Name: "promotions", Run: func(ctx context.Context) error {
			return promotionReady(ctx, promotionEnabled, promotionService)
		}},
		{Name: "retained returns", Run: func(ctx context.Context) error {
			return retainedRuntime.ready(ctx, franchiseService)
		}},
	}
	if carrierApprovalsEnabled {
		checks = append(checks, readiness.Check{Name: "carrier approvals", Run: operations.CarrierConsignmentApprovalsReady})
	}
	if boostRatePublicationEnabled {
		checks = append(checks,
			readiness.Check{Name: "vendor boost rate approvals", Run: operations.VendorBoostRatesReady},
			readiness.Check{Name: "vendor boost rate reader", Run: boostRateReader.Ready},
		)
	}
	if bankReplacementReady != nil {
		checks = append(checks, readiness.Check{Name: "vendor bank replacement", Run: bankReplacementReady})
	}
	if cashClient != nil {
		checks = append(checks, readiness.Check{Name: "advertising cash", Run: cashService.Ready})
		for _, optional := range []struct {
			flag  string
			check readiness.Check
		}{
			{"ADVERTISING_CASH_NETTING_ENABLED", readiness.Check{Name: "advertising netting", Run: cashService.ReadyNetting}},
			{"ADVERTISING_ZERO_CASH_SETTLEMENTS_ENABLED", readiness.Check{Name: "advertising zero cash", Run: cashService.ReadyZeroCash}},
			{"ADVERTISING_SPLIT_CREDIT_SETTLEMENTS_ENABLED", readiness.Check{Name: "advertising split credits", Run: cashService.ReadySplitCredits}},
			{"ADVERTISING_SPLIT_CREDIT_DEBITS_ENABLED", readiness.Check{Name: "advertising split debits", Run: cashService.ReadySplitCreditAdjustments}},
			{"ADVERTISING_FEE_TAX_STATEMENTS_ENABLED", readiness.Check{Name: "advertising fee and tax", Run: cashService.ReadyFeeTax}},
		} {
			if os.Getenv(optional.flag) == "true" {
				checks = append(checks, optional.check)
			}
		}
	} else {
		checks = append(checks, readiness.Check{Name: "advertising cash reads", Run: cashService.ReadyRead})
	}
	if geographyClient != nil {
		checks = append(checks, readiness.Check{Name: "advertising geography", Run: geographyService.Ready})
	}
	if erasureEnabled {
		checks = append(checks, readiness.Check{Name: "account erasure", Run: erasureService.Ready})
	}
	for _, check := range exportSources.ReadinessChecks() {
		checks = append(checks, readiness.Check{Name: "account export", Run: check})
	}
	dependenciesReady := readiness.New(poolConfig.MaxConns, checks)
	if err := dependenciesReady(startup); err != nil {
		logger.Error("check administrator dependencies", "error", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go sessionCleanupLoop(ctx, logger, sessions, runtime.cleanupInterval)
	go advertising.RunWorkers(ctx, logger, advertisingRuntime, "", nil, time.Minute)
	go audienceRefreshLoop(ctx, logger, audienceService)
	if retainedRuntime.enabled {
		go retainedReturnsLoop(ctx, logger, franchiseService, retainedRuntime.interval)
	}
	if payoutService.ProviderConfigured() {
		go franchisePayoutLoop(ctx, logger, payoutService, payoutRuntime.interval)
	}
	traceRatio := 1.0
	if runtime.service.Environment == platformconfig.EnvironmentProduction {
		traceRatio = 0.10
	}
	observability, err := telemetry.Setup(ctx, telemetry.Config{
		ServiceName: runtime.service.ServiceName, ServiceVersion: version,
		Environment: string(runtime.service.Environment), TraceRatio: traceRatio,
	})
	if err != nil {
		logger.Error("initialize telemetry", "error", err)
		return 1
	}
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), runtime.service.ShutdownTimeout)
		defer cancel()
		if err := observability.Shutdown(shutdown); err != nil {
			logger.Warn("flush telemetry", "error", err)
		}
	}()
	httpServer := server.New(runtime.service, logger, version,
		server.WithTelemetry(observability), server.WithApplication(exportSources.Wrap(application), exportSources.Route(adminRoute)), server.WithReadiness(dependenciesReady))
	logger.Info("administrator service starting", "environment", runtime.service.Environment, "address", runtime.service.HTTPAddress)
	if err := httpServer.Serve(ctx); err != nil {
		logger.Error("administrator service stopped unexpectedly", "error", err)
		return 1
	}
	logger.Info("administrator service stopped")
	return 0
}

func sessionCleanupLoop(ctx context.Context, logger *slog.Logger, sessions *adminshell.PostgresSessionStore, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if purged, err := sessions.PurgeExpired(ctx, 1000); err != nil && ctx.Err() == nil {
			logger.Warn("purge expired administrator sessions", "error", err)
		} else if purged > 0 {
			logger.Info("purged expired administrator sessions", "count", purged)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func loadRuntimeConfig(lookup func(string) (string, bool)) (runtimeConfig, error) {
	wrappedLookup := func(key string) (string, bool) {
		switch key {
		case "SERVICE_NAME":
			if value, ok := lookup(key); ok && strings.TrimSpace(value) != "" {
				return value, true
			}
			return "planext4u-admin", true
		case "HTTP_ADDRESS":
			if value, ok := lookup(key); ok && strings.TrimSpace(value) != "" {
				return value, true
			}
			return ":8090", true
		default:
			return lookup(key)
		}
	}
	base, err := platformconfig.LoadFrom(wrappedLookup)
	if err != nil {
		return runtimeConfig{}, err
	}
	advertisingConfig, err := advertising.LoadRuntime(lookup)
	if err != nil {
		return runtimeConfig{}, errors.New("advertising settings are invalid")
	}
	result := runtimeConfig{
		advertising: advertisingConfig,
		service:     base, databaseURLFile: requiredValue(lookup, "DATABASE_URL_FILE"), databaseURL: requiredValue(lookup, "DATABASE_URL"),
		exchangeSecretFile: requiredValue(lookup, "ADMIN_EXCHANGE_SECRET_FILE"), allowedOrigins: splitCSV(requiredValue(lookup, "ADMIN_ALLOWED_ORIGINS")),
		databaseMaxConns: 50, databaseMinConns: 5, databaseMaxLifetime: 30 * time.Minute,
		sessionTTL: 8 * time.Hour, exchangeMaxSkew: time.Minute, cleanupInterval: 5 * time.Minute, cacheTTL: time.Minute, requireMFA: true,
	}
	result.rewardPolicyLimits, err = loadRewardPolicyLimits(lookup)
	if err != nil {
		return runtimeConfig{}, err
	}
	for key, destination := range map[string]*time.Duration{
		"DATABASE_MAX_LIFETIME": &result.databaseMaxLifetime, "ADMIN_SESSION_TTL": &result.sessionTTL,
		"ADMIN_EXCHANGE_MAX_SKEW": &result.exchangeMaxSkew, "ADMIN_SESSION_CLEANUP_INTERVAL": &result.cleanupInterval,
		"ADMIN_CMS_CACHE_TTL": &result.cacheTTL,
	} {
		if value, ok := lookup(key); ok && strings.TrimSpace(value) != "" {
			parsed, parseErr := time.ParseDuration(strings.TrimSpace(value))
			if parseErr != nil {
				return runtimeConfig{}, fmt.Errorf("%s must be a duration", key)
			}
			*destination = parsed
		}
	}
	for key, destination := range map[string]*int32{"DATABASE_MAX_CONNS": &result.databaseMaxConns, "DATABASE_MIN_CONNS": &result.databaseMinConns} {
		if value, ok := lookup(key); ok && strings.TrimSpace(value) != "" {
			parsed, parseErr := strconv.ParseInt(strings.TrimSpace(value), 10, 32)
			if parseErr != nil {
				return runtimeConfig{}, fmt.Errorf("%s must be an integer", key)
			}
			*destination = int32(parsed)
		}
	}
	if value, ok := lookup("ADMIN_REQUIRE_MFA"); ok && strings.TrimSpace(value) != "" {
		result.requireMFA, err = strconv.ParseBool(strings.TrimSpace(value))
		if err != nil {
			return runtimeConfig{}, errors.New("ADMIN_REQUIRE_MFA must be a boolean")
		}
	}
	if (result.databaseURLFile == "") == (result.databaseURL == "") || result.exchangeSecretFile == "" || len(result.allowedOrigins) == 0 ||
		result.databaseMaxConns < 1 || result.databaseMaxConns > 500 || result.databaseMinConns < 0 || result.databaseMinConns > result.databaseMaxConns ||
		result.databaseMaxLifetime < time.Minute || result.databaseMaxLifetime > 24*time.Hour || result.sessionTTL < 5*time.Minute || result.sessionTTL > 24*time.Hour ||
		result.exchangeMaxSkew < time.Second || result.exchangeMaxSkew > 5*time.Minute || result.cleanupInterval < time.Minute || result.cleanupInterval > time.Hour ||
		result.cacheTTL < time.Second || result.cacheTTL > time.Hour || base.Environment == platformconfig.EnvironmentProduction && !result.requireMFA {
		return runtimeConfig{}, errors.New("required administrator service settings are missing or outside their safe range")
	}
	return result, nil
}

func loadDatabaseURL(runtime runtimeConfig) (string, error) {
	if runtime.databaseURL != "" {
		return runtime.databaseURL, nil
	}
	value, err := readRegularFile(runtime.databaseURLFile, 4096)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(value)), nil
}

func databaseConfig(value string, runtime runtimeConfig) (*pgxpool.Config, error) {
	parsedURL, err := url.Parse(value)
	if err != nil || (parsedURL.Scheme != "postgres" && parsedURL.Scheme != "postgresql") || parsedURL.Host == "" {
		return nil, errors.New("database URL is invalid")
	}
	if runtime.service.Environment != platformconfig.EnvironmentDevelopment && parsedURL.Query().Get("sslmode") != "verify-full" {
		return nil, errors.New("database URL must use sslmode=verify-full outside development")
	}
	config, err := pgxpool.ParseConfig(value)
	if err != nil {
		return nil, errors.New("database URL is invalid")
	}
	if runtime.service.Environment != platformconfig.EnvironmentDevelopment && config.ConnConfig.TLSConfig == nil {
		return nil, errors.New("database URL must require TLS outside development")
	}
	config.MaxConns, config.MinConns, config.MaxConnLifetime = runtime.databaseMaxConns, runtime.databaseMinConns, runtime.databaseMaxLifetime
	config.MaxConnIdleTime, config.HealthCheckPeriod = 5*time.Minute, 30*time.Second
	return config, nil
}

func readRegularFile(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > limit {
		return nil, errors.New("file is invalid")
	}
	return io.ReadAll(io.LimitReader(file, limit))
}

func requiredValue(lookup func(string) (string, bool), key string) string {
	value, _ := lookup(key)
	return strings.TrimSpace(value)
}

func splitCSV(value string) []string {
	result := []string{}
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			result = append(result, item)
		}
	}
	return result
}

func adminRoute(request *http.Request) string {
	path := request.URL.Path
	switch {
	case path == "/admin/api/v1/vendor-bank-replacement-requests", path == "/admin/api/v1/promotions/vendor-boost-rates", path == adminshell.EmailDeliveriesPath, path == adminshell.OrderEmailTemplatesPath, path == adminshell.SegmentedPushPath, path == adminshell.BroadcastAudiencesPath:
		return path
	case strings.HasPrefix(path, adminshell.EmailDeliveriesPath+"/"):
		return adminshell.EmailDeliveriesPath + "/{delivery_id}"
	case strings.HasPrefix(path, "/admin/api/v1/vendor-bank-replacement-requests/"):
		return "/admin/api/v1/vendor-bank-replacement-requests/{proposal_id}"
	case strings.HasPrefix(path, "/v1/governance/"):
		return "/v1/governance/{resource}"
	case path == "/internal/v1/admin-sessions", path == adminshell.AdminOIDCLoginPath, path == adminshell.AdminOIDCCallbackPath:
		return path
	case path == "/admin/api/v1/session", path == "/admin/api/v1/session/country", path == "/admin/api/v1/audit/events",
		path == "/admin/api/v1/operations", path == "/admin/api/v1/operations/audit", path == "/admin/api/v1/governance", path == "/admin/api/v1/support/tickets", path == "/admin/api/v1/cms/pages",
		path == "/admin/api/v1/cms/workspace", path == "/admin/api/v1/cms/workspace/draft", path == "/admin/api/v1/reports":
		return path
	default:
		parts := strings.Split(strings.Trim(path, "/"), "/")
		if len(parts) == 6 && strings.Join(parts[:4], "/") == "admin/api/v1/operations" && parts[4] != "" && (parts[5] == "approve" || parts[5] == "reject") {
			return "/admin/api/v1/operations/{change_id}/{action}"
		}
		if len(parts) == 7 && strings.Join(parts[:5], "/") == "admin/api/v1/cms/pages" && parts[5] != "" && parts[6] == "draft" {
			return "/admin/api/v1/cms/pages/{page_id}/draft"
		}
		if len(parts) == 5 && strings.Join(parts[:4], "/") == "admin/api/v1/reports" && parts[4] != "" {
			return "/admin/api/v1/reports/{report_id}"
		}
		if len(parts) == 6 && strings.Join(parts[:4], "/") == "admin/api/v1/reports" && parts[4] != "" && parts[5] == "exports" {
			return "/admin/api/v1/reports/{report_id}/exports"
		}
		if len(parts) == 5 && strings.Join(parts[:4], "/") == "admin/api/v1/report-exports" && parts[4] != "" {
			return "/admin/api/v1/report-exports/{export_id}"
		}
		if len(parts) == 6 && strings.Join(parts[:4], "/") == "admin/api/v1/report-exports" && parts[4] != "" && parts[5] == "download" {
			return "/admin/api/v1/report-exports/{export_id}/download"
		}
		return "unmatched"
	}
}
