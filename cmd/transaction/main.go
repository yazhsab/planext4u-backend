package main

import (
	"context"
	"encoding/json"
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

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/advertising"
	"github.com/yazhsab/planext4u-backend/internal/bankverification"
	"github.com/yazhsab/planext4u-backend/internal/booking"
	"github.com/yazhsab/planext4u-backend/internal/bookingbalance"
	"github.com/yazhsab/planext4u-backend/internal/carrier"
	"github.com/yazhsab/planext4u-backend/internal/checkout"
	"github.com/yazhsab/planext4u-backend/internal/commerce"
	"github.com/yazhsab/planext4u-backend/internal/commercialgeo"
	"github.com/yazhsab/planext4u-backend/internal/deliverysync"
	"github.com/yazhsab/planext4u-backend/internal/emergency"
	"github.com/yazhsab/planext4u-backend/internal/food"
	"github.com/yazhsab/planext4u-backend/internal/fulfillment"
	"github.com/yazhsab/planext4u-backend/internal/inventory"
	"github.com/yazhsab/planext4u-backend/internal/localverticals"
	"github.com/yazhsab/planext4u-backend/internal/media"
	"github.com/yazhsab/planext4u-backend/internal/onboardingreward"
	"github.com/yazhsab/planext4u-backend/internal/order"
	"github.com/yazhsab/planext4u-backend/internal/ownerauthority"
	"github.com/yazhsab/planext4u-backend/internal/participantguard"
	"github.com/yazhsab/planext4u-backend/internal/payment"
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
	"github.com/yazhsab/planext4u-backend/internal/vendorqueue"
	"github.com/yazhsab/planext4u-backend/internal/wallet"
	"github.com/yazhsab/planext4u-backend/internal/walletcash"
)

var version = "dev"

type providerRuntime struct {
	publicKey     string
	apiSecretFile string
	webhookFile   string
	baseURL       *url.URL
}

type hostedBridgeRuntime struct {
	URL                  *url.URL
	TokenFile, ReturnURL string
	Hosts                []string
}

type runtimeConfig struct {
	newActivity                                   bool
	verifiedServiceLocation                       bool
	advertising                                   advertising.RuntimeConfig
	carrierDelivery                               carrier.BinderConfig
	cashRefundProviderURL                         *url.URL
	cashRefundTokenFile, cashRefundWebhookKeyFile string
	ownerVerification                             hostedBridgeRuntime
	marketplacePlan                               hostedBridgeRuntime
	valuationProviderURL                          *url.URL
	valuationProviderTokenFile                    string
	service                                       platformconfig.Config
	databaseURLFile                               string
	databaseURL                                   string
	databaseMaxConns                              int32
	databaseMinConns                              int32
	databaseMaxLifetime                           time.Duration
	tenantID                                      string
	countries                                     []string
	walletProgramFile                             string
	paymentRecoveryCursorKeyFile                  string
	bookingOTPKeyFile                             string
	emergencyDataKeyFile                          string
	localContactKeyFile                           string
	rewardPolicy                                  wallet.RewardPolicy
	providerTimeout                               time.Duration
	razorpay                                      providerRuntime
	paystack                                      providerRuntime
	notificationURL                               *url.URL
	mediaURL                                      *url.URL
	privateReadKeyFile                            string
	callRelayKeyFile                              string
	creatorRewardKeyringFile                      string
	socialICEProviderURL                          *url.URL
	socialICEProviderTokenFile                    string
	bankProviderURL                               *url.URL
	bankProviderTokenFile                         string
	bankReturnURL                                 string
	bankHostedHosts                               []string
	notificationSecretFile                        string
	workerInterval                                time.Duration
	reconciliationAge                             time.Duration
	exactRiderDutyRequired                        bool
}

type walletProgramFile struct {
	ReferralBaseURL string `json:"referral_base_url"`
	RefillOffers    []struct {
		ID             string       `json:"id"`
		Country        string       `json:"country"`
		Points         int64        `json:"points"`
		BonusPoints    int64        `json:"bonus_points"`
		Price          wallet.Money `json:"price"`
		PaymentMethods []string     `json:"payment_methods"`
		ExpiresAfter   string       `json:"expires_after"`
	} `json:"refill_offers"`
	Campaigns []wallet.RewardCampaign `json:"campaigns"`
}

func main() { os.Exit(run()) }

func run() int {
	runtime, err := loadRuntimeConfig(os.LookupEnv)
	if err != nil {
		slog.Error("invalid transaction service settings", "error", err)
		return 2
	}
	logger, err := logging.New(os.Stdout, runtime.service.LogLevel)
	if err != nil {
		slog.Error("invalid logging configuration", "error", err)
		return 2
	}
	databaseURL, err := loadDatabaseURL(runtime)
	if err != nil {
		logger.Error("load transaction database configuration", "error", "database secret is unavailable or invalid")
		return 2
	}
	poolConfig, err := databaseConfig(databaseURL, runtime)
	if err != nil {
		logger.Error("configure transaction database", "error", err)
		return 2
	}
	startup, cancelStartup := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelStartup()
	pool, err := pgxpool.NewWithConfig(startup, poolConfig)
	if err != nil {
		logger.Error("create transaction database pool", "error", "database configuration is invalid")
		return 2
	}
	defer pool.Close()
	if err := pool.Ping(startup); err != nil {
		logger.Error("connect transaction database", "error", "database is unavailable")
		return 1
	}

	advertisingRuntime, err := advertising.OpenRuntime(startup, poolConfig, "planext4u_commerce_runtime", runtime.advertising, runtime.service.Environment == platformconfig.EnvironmentDevelopment)
	if err != nil {
		logger.Error("configure advertising runtime", "error", "advertising configuration is invalid or unavailable")
		return 2
	}
	defer advertisingRuntime.Close()
	providerSecrets, providers, err := paymentProviders(runtime)
	if err != nil {
		logger.Error("configure payment providers", "error", err)
		return 2
	}
	program, err := loadWalletProgram(runtime.walletProgramFile)
	if err != nil {
		logger.Error("load wallet program", "error", err)
		return 2
	}
	catalogProvider, _ := commerce.NewCatalogSnapshotProvider(pool)
	cartService, err := commerce.NewPostgresService(pool, catalogProvider, time.Now)
	if err != nil {
		logger.Error("configure durable cart service", "error", err)
		return 2
	}
	inventoryService, err := inventory.NewPostgresService(pool, time.Now)
	if err != nil {
		logger.Error("configure durable inventory service", "error", err)
		return 2
	}
	paymentService, err := payment.NewPostgresService(pool, time.Now, providerSecrets, providers)
	if err != nil {
		logger.Error("configure durable payment service", "error", err)
		return 2
	}
	if runtime.paymentRecoveryCursorKeyFile != "" {
		key, readErr := payment.ReadRecoveryCursorKey(runtime.paymentRecoveryCursorKeyFile)
		if readErr != nil || paymentService.SetRecoveryCursorKey(key) != nil {
			logger.Error("configure payment recovery discovery", "error", "protected cursor key unavailable or invalid")
			return 2
		}
	}
	paymentService.EnableCheckoutRecovery()
	if runtime.cashRefundProviderURL != nil {
		token, readErr := readSecret(runtime.cashRefundTokenFile, 4096)
		if readErr != nil {
			logger.Error("load cash refund provider credential", "error", "credential unavailable")
			return 2
		}
		key, readErr := readSecret(runtime.cashRefundWebhookKeyFile, 4096)
		if readErr != nil {
			logger.Error("load cash refund callback credential", "error", "credential unavailable")
			return 2
		}
		provider, providerErr := payment.NewHTTPCashRefundProvider(runtime.cashRefundProviderURL.String(), &http.Client{Timeout: runtime.providerTimeout}, string(token))
		if providerErr != nil {
			logger.Error("configure cash refund provider", "error", "invalid provider settings")
			return 2
		}
		if err := paymentService.SetCashRefundProvider(provider, key); err != nil {
			logger.Error("configure cash refund authority", "error", "invalid provider settings")
			return 2
		}
	}
	walletService, err := wallet.NewPostgresService(pool, time.Now, runtime.rewardPolicy, program)
	if err != nil {
		logger.Error("configure durable wallet service", "error", err)
		return 2
	}
	cashWalletService, err := walletcash.NewService(pool, paymentService, time.Now)
	walletService.SetRegistrationReferralGuard(onboardingreward.ReferralGuard())
	if err != nil {
		logger.Error("configure monetary wallet", "error", err)
		return 2
	}
	if err := paymentService.SetWalletRefundAuthority(walletService); err != nil {
		logger.Error("configure wallet refund authority", "error", "wallet receipt authority unavailable")
		return 2
	}
	bookingOTPKey, err := readSecret(runtime.bookingOTPKeyFile, 4096)
	if err != nil || len(bookingOTPKey) != 32 {
		logger.Error("load booking OTP encryption key", "error", "booking OTP key is unavailable or invalid")
		return 2
	}
	bookingPool, err := pgxpool.NewWithConfig(startup, pool.Config())
	if err != nil {
		logger.Error("configure service booking database", "error", err)
		return 2
	}
	defer bookingPool.Close()
	bookingService, err := booking.NewPostgresService(bookingPool, paymentService, walletService, time.Now, bookingOTPKey)
	if err != nil {
		logger.Error("configure durable booking service", "error", err)
		return 2
	}
	// Balance recovery holds its own transaction while consulting independent
	// payment and wallet authorities. Give it a bounded owner pool so those
	// lookups cannot wait for a slot held by another balance recovery transaction.
	bookingBalancePool, err := pgxpool.NewWithConfig(startup, pool.Config())
	if err != nil {
		logger.Error("configure service booking balance database", "error", err)
		return 2
	}
	defer bookingBalancePool.Close()
	bookingBalanceService, err := bookingbalance.NewService(bookingBalancePool, paymentService, time.Now)
	if err != nil {
		logger.Error("configure service booking final balances", "error", err)
		return 2
	}
	supplyService, err := supply.NewPostgresService(pool, time.Now)
	if err != nil {
		logger.Error("configure durable vendor supply service", "error", err)
		return 2
	}
	foodPool, err := pgxpool.NewWithConfig(startup, pool.Config())
	if err != nil {
		logger.Error("configure food order database", "error", err)
		return 2
	}
	defer foodPool.Close()
	foodService, err := food.NewPostgresService(foodPool, paymentService, walletService, time.Now)
	if err != nil {
		logger.Error("configure durable food service", "error", err)
		return 2
	}
	fulfillmentService, err := fulfillment.NewPostgresService(pool, time.Now)
	if err != nil {
		logger.Error("configure durable fulfillment service", "error", err)
		return 2
	}
	fulfillmentService.SetRequireExactDuty(runtime.exactRiderDutyRequired)
	emergencyDataKey, err := readSecret(runtime.emergencyDataKeyFile, 4096)
	if err != nil || len(emergencyDataKey) != 32 {
		logger.Error("load emergency data encryption key", "error", "emergency data key is unavailable or invalid")
		return 2
	}
	emergencyService, err := emergency.NewPostgresService(pool, time.Now, emergencyDataKey)
	if err != nil {
		logger.Error("configure durable emergency service", "error", err)
		return 2
	}
	localContactKey, err := readSecret(runtime.localContactKeyFile, 4096)
	if err != nil || len(localContactKey) != 32 {
		logger.Error("load local marketplace contact encryption key", "error", "local contact key is unavailable or invalid")
		return 2
	}
	localVerticalService, err := localverticals.NewPostgresService(pool, time.Now, localContactKey)
	if err != nil {
		logger.Error("configure durable homes and classifieds service", "error", err)
		return 2
	}
	localVerticalService.EnableClassifiedGeography()
	localVerticalService.EnableClassifiedVendorDiscovery()
	if err := localVerticalService.EnableHomeOwnerPrivacy(startup); err != nil {
		logger.Error("configure home owner privacy authority", "error", err)
		return 2
	}

	// Social claim leases hold their owner transaction while consulting the
	// independently bounded wallet authority. They must not compete for that slot.
	socialPool, err := pgxpool.NewWithConfig(startup, pool.Config())
	if err != nil {
		logger.Error("configure social database", "error", err)
		return 2
	}
	defer socialPool.Close()
	socialService, err := social.NewPostgresService(socialPool, time.Now, walletService)
	if err != nil {
		logger.Error("configure durable social service", "error", err)
		return 2
	}
	if err := socialService.EnableRecipientDiscovery(startup); err != nil {
		logger.Error("configure recipient discovery authority", "error", err)
		return 2
	}
	if err := configureCreatorRewards(startup, socialService, runtime.creatorRewardKeyringFile); err != nil {
		logger.Error("configure creator reward authority", "error", err)
		return 2
	}

	var notifier order.Notifier
	var customerDeliveryNotifications qcommercedispatch.CustomerOTPSink
	var riderOfferNotifications fulfillment.QCommerceOfferSink
	if runtime.notificationURL != nil {
		key, keyErr := readSecret(runtime.notificationSecretFile, 4096)
		if keyErr != nil {
			logger.Error("load notification authentication key", "error", "notification authentication key is unavailable or invalid")
			return 2
		}
		notifier, err = checkout.NewHTTPOrderNotifier(checkout.HTTPOrderNotifierConfig{BaseURL: runtime.notificationURL, Secret: key, Timeout: runtime.providerTimeout})
		if err != nil {
			logger.Error("configure order notification client", "error", err)
			return 2
		}
		channel, err := qcommercedispatch.NewHTTPNotificationClient(runtime.notificationURL, key, &http.Client{Timeout: runtime.providerTimeout})
		if err != nil {
			logger.Error("configure delivery notifications", "error", err)
			return 2
		}
		customerDeliveryNotifications, riderOfferNotifications = channel, channel
	}
	var mediaValidator media.ReferenceValidator
	if runtime.mediaURL != nil {
		mediaValidator, err = media.NewHTTPReferenceValidator(runtime.mediaURL, &http.Client{Timeout: runtime.providerTimeout})
		if err != nil {
			logger.Error("configure media reference authority", "error", err)
			return 2
		}
	}
	bankRepository, err := bankverification.NewPostgresRepository(pool)
	if err != nil {
		logger.Error("configure bank verification repository", "error", err)
		return 2
	}
	var bankProvider bankverification.Provider
	if runtime.bankProviderURL != nil {
		token, readErr := readSecret(runtime.bankProviderTokenFile, 4096)
		if readErr != nil {
			logger.Error("load bank provider credential", "error", "credential is unavailable")
			return 2
		}
		bankProvider, err = bankverification.NewHTTPProvider(bankverification.HTTPProviderConfig{BaseURL: runtime.bankProviderURL, Token: string(token), ReturnURL: runtime.bankReturnURL, HostedHosts: runtime.bankHostedHosts, Timeout: runtime.providerTimeout, Development: runtime.service.Environment == platformconfig.EnvironmentDevelopment})
		if err != nil {
			logger.Error("configure bank verification provider", "error", "provider settings are invalid")
			return 2
		}
	}
	bankService, err := bankverification.NewServiceWithFranchiseEligibility(bankRepository, bankProvider, bankRepository, time.Now)
	if err != nil {
		logger.Error("configure bank verification", "error", err)
		return 2
	}
	supplyService.SetBankAuthority(bankService)
	fulfillmentService.SetBankAuthority(bankService)
	bankHandler, _ := bankverification.NewHandler(bankService)
	ownerRepository, ownerErr := ownerauthority.NewPostgresRepository(pool)
	if ownerErr != nil {
		logger.Error("configure owner verification repository")
		return 2
	}
	var ownerProvider ownerauthority.Provider
	if runtime.ownerVerification.URL != nil {
		token, readErr := readSecret(runtime.ownerVerification.TokenFile, 4096)
		if readErr != nil {
			logger.Error("load owner verification credential", "error", "credential unavailable")
			return 2
		}
		ownerProvider, ownerErr = ownerauthority.NewHTTPProvider(ownerauthority.HTTPProviderConfig{BaseURL: runtime.ownerVerification.URL, Token: string(token), ReturnURL: runtime.ownerVerification.ReturnURL, HostedHosts: runtime.ownerVerification.Hosts, Timeout: runtime.providerTimeout, Development: runtime.service.Environment == platformconfig.EnvironmentDevelopment})
		if ownerErr != nil {
			logger.Error("configure owner verification provider", "error", "invalid provider settings")
			return 2
		}
	}
	ownerVerification, ownerErr := ownerauthority.NewService(ownerRepository, ownerProvider, time.Now)
	if ownerErr != nil {
		logger.Error("configure owner verification")
		return 2
	}
	ownerHandler, _ := ownerauthority.NewHandler(ownerVerification)
	if runtime.marketplacePlan.URL != nil {
		token, readErr := readSecret(runtime.marketplacePlan.TokenFile, 4096)
		if readErr != nil {
			logger.Error("load marketplace plan credential", "error", "credential unavailable")
			return 2
		}
		provider, providerErr := localverticals.NewHTTPPlanProvider(runtime.marketplacePlan.URL, &http.Client{Timeout: runtime.providerTimeout}, string(token), runtime.marketplacePlan.Hosts)
		if providerErr != nil {
			logger.Error("configure marketplace plan provider", "error", "invalid provider settings")
			return 2
		}
		localVerticalService.SetPlanProvider(provider)
	}
	if runtime.valuationProviderURL != nil {
		token, readErr := readSecret(runtime.valuationProviderTokenFile, 4096)
		if readErr != nil {
			logger.Error("load marketplace valuation credential", "error", "credential unavailable")
			return 2
		}
		provider, providerErr := localverticals.NewHTTPValuationProvider(runtime.valuationProviderURL, &http.Client{Timeout: runtime.providerTimeout}, string(token))
		if providerErr != nil {
			logger.Error("configure marketplace valuation provider", "error", "invalid provider settings")
			return 2
		}
		localVerticalService.SetValuationProvider(provider)
	}

	if runtime.privateReadKeyFile != "" {
		key, readErr := readSecret(runtime.privateReadKeyFile, 4096)
		if readErr != nil {
			logger.Error("load private media read authority", "error", "key is unavailable")
			return 2
		}
		signer, signErr := media.NewPrivateReadSigner(key, time.Now)
		if signErr != nil {
			logger.Error("configure private media read authority", "error", "key is invalid")
			return 2
		}
		resolver, resolveErr := media.NewHTTPPrivateReadResolver(runtime.mediaURL, &http.Client{Timeout: runtime.providerTimeout}, signer)
		if resolveErr != nil {
			logger.Error("configure private media read resolver", "error", "configuration is invalid")
			return 2
		}
		socialService.SetPrivateReadResolver(resolver)
		localVerticalService.SetPrivateReadResolver(resolver)
	}
	if runtime.callRelayKeyFile != "" {
		key, readErr := readSecret(runtime.callRelayKeyFile, 4096)
		if readErr != nil {
			logger.Error("load social call relay key", "error", "key is unavailable")
			return 2
		}
		if err := socialService.SetCallRelayKey(key); err != nil {
			logger.Error("configure social call relay", "error", "key is invalid")
			return 2
		}
	}
	if runtime.socialICEProviderURL != nil {
		token, readErr := readSecret(runtime.socialICEProviderTokenFile, 4096)
		if readErr != nil {
			logger.Error("load social ICE provider credential", "error", "credential is unavailable")
			return 2
		}
		provider, providerErr := social.NewHTTPCallICEProvider(runtime.socialICEProviderURL, string(token), runtime.providerTimeout, runtime.service.Environment == platformconfig.EnvironmentDevelopment)
		if providerErr != nil {
			logger.Error("configure social ICE provider", "error", "configuration is invalid")
			return 2
		}
		socialService.SetCallICEProvider(provider)
	}
	bookingService.SetMediaValidator(mediaValidator)
	supplyService.SetMediaValidator(mediaValidator)
	fulfillmentService.SetMediaValidator(mediaValidator)
	socialService.SetMediaValidator(mediaValidator)
	localVerticalService.SetMediaValidator(mediaValidator)
	orderService, err := order.NewPostgresServiceWithNotifier(pool, time.Now, notifier)
	if err != nil {
		logger.Error("configure durable order service", "error", err)
		return 2
	}
	carrierDelivery, err := openCarrierRuntime(runtime.carrierDelivery, pool, orderService)
	if err != nil {
		logger.Error("configure carrier delivery recovery")
		return 2
	}
	deliveryBridge, err := deliverysync.New(orderService, foodService, func(ctx context.Context, tenant, country, restaurantID string) (string, error) {
		var owner string
		err := pool.QueryRow(ctx, `SELECT owner_identity_id::text FROM food.restaurants WHERE tenant_id=$1 AND country=$2 AND id=$3`, tenant, country, restaurantID).Scan(&owner)
		return owner, err
	})
	if err != nil {
		logger.Error("configure delivery integration", "error", err)
		return 1
	}
	fulfillmentService.SetDispatchAuthority(deliveryBridge)
	deliveryBridge.SetCODAuthority(paymentService)
	checkoutStore, _ := checkout.NewPostgresStore(pool, time.Now)
	configuration, _ := checkout.NewPostgresConfigurationProvider(pool)
	promotionEnabled, err := promotionsEnabled(os.LookupEnv)
	if err != nil {
		logger.Error("configure governed checkout campaigns")
		return 2
	}
	promotionService, err := promotions.NewService(pool, time.Now)
	if err != nil {
		logger.Error("configure checkout promotion reader")
		return 2
	}
	promotionAuthority, err := configurePromotionAuthority(startup, promotionEnabled, promotionService, configuration)
	if err != nil {
		logger.Error("check checkout promotion authority")
		return 1
	}
	commercialTerms, _ := checkout.NewPostgresCommercialTermsResolver(pool)
	payers, _ := checkout.NewPostgresPayerResolver(pool)
	resolvePayer := func(ctx context.Context, scope checkout.Scope) (payment.Payer, error) {
		payer, err := payers.ResolvePayer(ctx, scope)
		if errors.Is(err, checkout.ErrInvalidRequest) || errors.Is(err, checkout.ErrPaymentMethod) {
			return payment.Payer{}, payment.ErrInvalidRequest
		}
		if err != nil {
			return payment.Payer{}, payment.ErrProviderUnavailable
		}
		return payer, nil
	}
	foodService.SetPayerResolver(func(ctx context.Context, actor food.Actor) (payment.Payer, error) {
		return resolvePayer(ctx, checkout.Scope{TenantID: actor.TenantID, Country: actor.Country, CustomerID: actor.Subject})
	})
	bookingService.SetPayerResolver(func(ctx context.Context, scope booking.Scope) (payment.Payer, error) {
		return resolvePayer(ctx, checkout.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID})
	})
	bookingBalanceService.SetPayerResolver(func(ctx context.Context, scope bookingbalance.Scope) (payment.Payer, error) {
		return resolvePayer(ctx, checkout.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID})
	})
	cashWalletService.SetPayerResolver(func(ctx context.Context, scope walletcash.Scope) (payment.Payer, error) {
		return resolvePayer(ctx, checkout.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID})
	})
	commercialGeoService, err := commercialgeo.NewService(pool, time.Now)
	if err != nil {
		logger.Error("configure checkout geographic authority", "error", err)
		return 2
	}
	qcommerceService, err := qcommerce.NewService(pool, time.Now)
	if err != nil {
		logger.Error("configure facility stock authority", "error", err)
		return 2
	}
	dispatchOptions, err := loadQCommerceOTPOptions(os.LookupEnv, customerDeliveryNotifications)
	if err != nil {
		logger.Error("configure encrypted delivery codes", "error", "key configuration is unavailable or invalid")
		return 2
	}
	qdispatchService, err := qcommercedispatch.NewService(pool, time.Now, dispatchOptions)
	if err != nil {
		logger.Error("configure warehouse dispatch", "error", err)
		return 2
	}
	if err := qdispatchService.SetRuntime(fulfillmentService, deliveryBridge); err != nil {
		logger.Error("configure warehouse dispatch sources", "error", err)
		return 2
	}
	settlementRuntime, err := settlementintegration.Configure(fulfillmentService, os.LookupEnv, runtime.service.Environment == platformconfig.EnvironmentDevelopment)
	if err != nil {
		logger.Error("configure verified settlement transfers", "error", "provider configuration is unavailable or invalid")
		return 2
	}
	if err := deliveryBridge.SetQCommerceAuthority(qcommerceService); err != nil {
		logger.Error("configure facility pickup authority", "error", err)
		return 2
	}
	if err := deliveryBridge.SetQCommerceSourceReader(pool); err != nil {
		logger.Error("configure facility delivery sources", "error", err)
		return 2
	}
	bookingService.SetParticipantAuthority(participantguard.Authorize)
	if runtime.verifiedServiceLocation {
		if err = bookingService.EnableVerifiedServiceLocation(startup); err != nil {
			logger.Error("configure verified service locations", "error", "paired geography authority unavailable")
			return 2
		}
	}
	foodService.SetParticipantAuthority(participantguard.Authorize)
	if runtime.newActivity {
		for _, enable := range []func(context.Context) error{commercialGeoService.EnableNewActivity, qcommerceService.EnableNewActivity, checkoutStore.EnableNewActivity, fulfillmentService.EnableNewActivity, foodService.EnableNewActivity, bookingService.EnableNewActivity, supplyService.EnablePromotionNewActivity} {
			if err := enable(startup); err != nil {
				logger.Error("configure prospective participant authority", "error", "paired authority unavailable")
				return 2
			}
		}
	}

	supplierPolicyService, err := supplierterms.NewService(pool, time.Now)
	if err != nil {
		logger.Error("configure original supplier agreements", "error", err)
		return 2
	}
	bookingService.SetSupplierTermsAuthorizer(supplierPolicyService)
	foodService.SetSupplierTermsAuthorizer(supplierPolicyService)
	bookingService.SetMonetaryWallet(cashWalletService)
	foodService.SetMonetaryWallet(cashWalletService)
	bookingBalanceService.SetMonetaryWallet(cashWalletService)
	checkoutService, err := checkout.NewDynamicPersistentService(checkout.Dependencies{
		Promotions: promotionAuthority,
		Cart:       cartService, Inventory: inventoryService, Wallet: walletService, Payment: paymentService,
		RequirePointConsent:   true,
		CashWallet:            cashWalletService,
		QCommerce:             qcommerceService,
		QCommerceAvailability: qdispatchService,
		Orders:                orderService, Payers: payers, CommercialTerms: commercialTerms, Geography: commercialGeoService,
	}, configuration, checkoutStore, time.Now)
	if err != nil {
		logger.Error("configure checkout orchestration", "error", err)
		return 2
	}
	checkoutService.SetProviderOutcomeHook(func(ctx context.Context, value payment.Payment) error {
		if err := cashWalletService.ApplyProviderOutcome(ctx, value); err != nil {
			return err
		}
		if err := foodService.ApplyProviderOutcome(ctx, value); err != nil {
			return err
		}
		if err := bookingService.ApplyProviderOutcome(ctx, value); err != nil {
			return err
		}
		return bookingBalanceService.ApplyProviderOutcome(ctx, value)
	})
	queueRepository, _ := vendorqueue.NewPostgresRepository(pool)
	vendorQueue, err := vendorqueue.New(queueRepository, orderService, foodService, bookingService, func(ctx context.Context, scope order.Scope, key, id string, revision int64, reason string) (order.Order, bool, error) {
		return checkoutService.RejectVendorOrder(ctx, checkout.Scope{TenantID: scope.TenantID, Country: scope.Country, CustomerID: scope.CustomerID}, key, id, revision, reason)
	})
	if err != nil {
		logger.Error("configure authoritative vendor queue", "error", err)
		return 2
	}
	var carrierBinding *vendorqueue.CarrierBindingService
	if carrierDelivery != nil {
		carrierBinding = carrierDelivery.vendor
	}
	queueHandler, _ := vendorqueue.NewHandlerWithCarrier(vendorQueue, carrierBinding)
	supplyService.SetWorkSummary(func(ctx context.Context, actor supply.Actor) (int, supply.Money, error) {
		open, sales, err := queueRepository.Dashboard(ctx, vendorqueue.Scope{TenantID: actor.TenantID, Country: actor.Country, VendorID: actor.Subject})
		return open, supply.Money{AmountMinor: sales.AmountMinor, Currency: sales.Currency}, err
	})
	cartHandler, _ := commerce.NewHandler(cartService)
	checkoutHandler, _ := checkout.NewHandler(checkoutService)
	shipmentHandler, _ := order.NewShipmentHandler(orderService)
	bookingHandler, _ := booking.NewHandler(bookingService)
	bookingBalanceHandler, _ := bookingbalance.NewHandler(bookingBalanceService)
	cashWalletHandler, _ := walletcash.NewHandler(cashWalletService)
	deliveryCodesHandler, _ := qcommercedispatch.NewCustomerHandler(qdispatchService)
	supplyHandler, _ := supply.NewHandler(supplyService)
	foodHandler, _ := food.NewHandler(foodService)
	fulfillmentHandler, _ := fulfillment.NewHandler(fulfillmentService)
	emergencyHandler, _ := emergency.NewHandler(emergencyService)
	riderEmergencyHandler, _ := emergency.NewRiderHandler(emergencyService, emergency.RiderDutyVerifierFunc(func(actor emergency.Actor) (bool, error) {
		duty, dutyErr := fulfillmentService.Duty(fulfillment.Actor{TenantID: actor.TenantID, Country: actor.Country, Subject: actor.Subject, Roles: actor.Roles, MFAVerified: actor.MFAVerified})
		if errors.Is(dutyErr, fulfillment.ErrNotFound) || errors.Is(dutyErr, fulfillment.ErrForbidden) {
			return false, nil
		}
		return dutyErr == nil && duty.Status == "ACTIVE", dutyErr
	}))
	localVerticalHandler, _ := localverticals.NewHandler(localVerticalService)
	socialHandler, _ := social.NewHandler(socialService)
	advertisingHandler, err := advertising.NewHandler(advertisingRuntime.Service, advertising.HandlerOptions{TenantID: runtime.tenantID, Countries: runtime.countries})
	if err != nil {
		logger.Error("configure advertising routes")
		return 2
	}
	application := http.NewServeMux()
	application.Handle("GET /v1/orders/{order_id}/delivery-codes", deliveryCodesHandler)
	application.Handle("POST /v1/orders/{order_id}/delivery-codes/{task_id}/reissue", deliveryCodesHandler)
	application.Handle("/v1/wallet/cash", cashWalletHandler)
	application.Handle("/v1/wallet/cash/", cashWalletHandler)
	application.Handle("/v1/cart", cartHandler)
	application.Handle("/v1/cart/", cartHandler)
	for _, prefix := range []string{"/v1/services", "/v1/services/", "/v1/service-slot-holds", "/v1/service-slot-holds/", "/v1/service-bookings", "/v1/service-bookings/"} {
		application.Handle(prefix, bookingHandler)
	}
	application.Handle("GET /v1/service-bookings/{booking_id}/balance", bookingBalanceHandler)
	application.Handle("POST /v1/service-bookings/{booking_id}/balance", bookingBalanceHandler)
	application.Handle("/v1/vendor/", supplyHandler)
	bankReplacementEnabled, err := supply.VendorBankReplacementEnabled(os.LookupEnv)
	if err != nil || bankReplacementEnabled && bankProvider == nil {
		logger.Error("configure vendor bank replacement", "error", "a valid feature flag and hosted bank provider are required")
		return 2
	}
	var bankReplacement *supply.VendorBankReplacementService
	if bankReplacementEnabled {
		bankReplacement, err = supply.NewVendorBankReplacementService(pool)
		if err != nil || bankReplacement.Ready(startup) != nil {
			logger.Error("configure vendor bank replacement", "error", "owner schema or grants are unavailable")
			return 2
		}
	}
	bankReplacementHandler := supply.NewVendorBankReplacementHandler(bankReplacement)
	application.Handle("/v1/vendor/bank-replacement-requests", bankReplacementHandler)
	application.Handle("/v1/vendor/bank-replacement-requests/", bankReplacementHandler)
	application.Handle("/v1/vendor/queue", queueHandler)
	application.Handle("/v1/vendor/queue/", queueHandler)
	application.HandleFunc("/v1/vendor/work", vendorqueue.LegacyHandler)
	application.HandleFunc("/v1/vendor/work/", vendorqueue.LegacyHandler)
	for _, role := range []string{"vendor", "rider", "franchise"} {
		application.Handle("/v1/"+role+"/bank-verifications", bankHandler)
		application.Handle("/v1/"+role+"/bank-verifications/", bankHandler)
	}
	application.Handle("/v1/franchise/eligibility", bankHandler)
	for _, prefix := range []string{"/v1/restaurants", "/v1/restaurants/", "/v1/food-carts", "/v1/food-orders", "/v1/food-orders/"} {
		application.Handle(prefix, foodHandler)
	}
	for _, prefix := range []string{"/v1/rider/", "/v1/dispatch/", "/v1/order-chats/", "/v1/settlements/", "/v1/payouts", "/v1/payouts/", "/v1/operations/"} {
		application.Handle(prefix, fulfillmentHandler)
	}
	application.Handle("/v1/rider/emergency-incidents", riderEmergencyHandler)
	application.Handle("/v1/rider/emergency-incidents/", riderEmergencyHandler)
	application.Handle("/v1/emergency/", emergencyHandler)
	application.Handle("/v1/homes/owner-verifications", ownerHandler)
	application.Handle("/v1/homes/owner-verifications/", ownerHandler)
	application.Handle("/v1/marketplace/", localVerticalHandler)
	application.Handle("/v1/homes/", localVerticalHandler)
	application.Handle("/v1/classifieds/", localVerticalHandler)
	application.Handle("/v1/social/", socialHandler)
	application.Handle("/v1/advertising/", advertisingHandler)
	application.Handle("/v1/moderation/", socialHandler)
	application.Handle("POST /v1/orders/{order_id}/shipments/{shipment_id}/confirm", shipmentHandler)
	application.Handle("GET /v1/orders/{order_id}/shipments/{shipment_id}/conversation", fulfillmentHandler)
	application.Handle("GET /v1/orders/{order_id}/shipments/{shipment_id}/tracking", fulfillmentHandler)
	application.Handle("/", checkoutHandler)

	exportSources, err := configureAccountExportSources(pool, os.LookupEnv, localVerticalService, emergencyService)
	if err != nil {
		logger.Error("configure account export sources", "error", "source authentication or configuration unavailable")
		return 2
	}

	checks := []readiness.Check{{Name: "database", Run: pool.Ping}}
	for _, check := range exportSources.ReadinessChecks() {
		checks = append(checks, readiness.Check{Name: "account export", Run: check})
	}
	checks = append(checks, []readiness.Check{
		{Name: "advertising", Run: advertisingRuntime.Ready},
		{Name: "bank verification", Run: bankService.Ready},
		{Name: "catalog snapshots", Run: catalogProvider.Ready},
		{Name: "cart", Run: cartService.Ready},
		{Name: "inventory", Run: inventoryService.Ready},
		{Name: "payment", Run: paymentService.Ready},
		{Name: "points wallet", Run: walletService.Ready},
		{Name: "cash wallet", Run: cashWalletService.Ready},
		{Name: "booking", Run: bookingService.Ready},
		{Name: "booking balance", Run: bookingBalanceService.Ready},
		{Name: "supply", Run: supplyService.Ready},
		{Name: "food", Run: foodService.Ready},
		{Name: "fulfillment", Run: fulfillmentService.Ready},
		{Name: "emergency", Run: emergencyService.Ready},
		{Name: "local verticals", Run: localVerticalService.Ready},
		{Name: "social", Run: socialService.Ready},
		{Name: "orders", Run: orderService.Ready},
		{Name: "checkout storage", Run: checkoutStore.Ready},
		{Name: "promotion review", Run: supplyService.PromotionReviewReady},
		{Name: "commercial terms", Run: commercialTerms.Ready},
		{Name: "payers", Run: payers.Ready},
		{Name: "owner verification", Run: ownerVerification.Ready},
		{Name: "commercial geography", Run: commercialGeoService.Ready},
		{Name: "quick commerce", Run: qcommerceService.Ready},
		{Name: "fulfillment payouts", Run: fulfillmentService.PayoutReady},
		{Name: "participant authority", Run: func(ctx context.Context) error { return participantguard.Ready(ctx, pool) }},
		{Name: "supplier policy", Run: supplierPolicyService.Ready},
		{Name: "quick commerce dispatch", Run: qdispatchService.Ready},
		{Name: "published checkout configuration", Run: func(ctx context.Context) error {
			if err := configuration.Ready(ctx); err != nil {
				return err
			}
			for _, country := range runtime.countries {
				scope := checkout.Scope{TenantID: runtime.tenantID, Country: country, CustomerID: "00000000-0000-0000-0000-000000000000"}
				if _, err := configuration.Configuration(ctx, scope); err != nil {
					return fmt.Errorf("%s: %w", country, err)
				}
			}
			return nil
		}},
	}...)
	if bankReplacement != nil {
		checks = append(checks, readiness.Check{Name: "bank replacement", Run: bankReplacement.Ready})
	}
	if carrierDelivery != nil {
		checks = append(checks, readiness.Check{Name: "carrier delivery", Run: carrierDelivery.Ready})
	}
	dependenciesReady := readiness.New(poolConfig.MaxConns, checks)
	if err := dependenciesReady(startup); err != nil {
		logger.Error("check transaction dependencies", "error", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go settlementintegration.RunAccrual(ctx, logger, fulfillmentService, settlementRuntime.Interval)
	go qcommerceDispatchLoop(ctx, logger, qdispatchService, fulfillmentService, riderOfferNotifications, runtime.workerInterval)
	if fulfillmentService.PayoutProviderConfigured() {
		go settlementintegration.Run(ctx, logger, fulfillmentService, settlementRuntime.Interval)
	}
	go deliverySyncLoop(ctx, logger, fulfillmentService, deliveryBridge, runtime.workerInterval)
	if carrierDelivery != nil {
		go carrierDelivery.Run(ctx, logger, runtime.workerInterval)
	}
	go recoveryLoop(ctx, logger, inventoryService, paymentService, orderService, bookingService, bookingBalanceService, cashWalletService, foodService, emergencyService, localVerticalService, socialService, ownerVerification, checkoutService, notifier != nil, runtime)
	traceRatio := 1.0
	if runtime.service.Environment == platformconfig.EnvironmentProduction {
		traceRatio = 0.10
	}
	observability, err := telemetry.Setup(ctx, telemetry.Config{ServiceName: runtime.service.ServiceName, ServiceVersion: version, Environment: string(runtime.service.Environment), TraceRatio: traceRatio})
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
	httpServer := server.New(runtime.service, logger, version, server.WithTelemetry(observability), server.WithApplication(exportSources.Wrap(application), exportSources.Route(transactionRoute)), server.WithReadiness(dependenciesReady))
	logger.Info("transaction service starting", "environment", runtime.service.Environment, "address", runtime.service.HTTPAddress)
	if err := httpServer.Serve(ctx); err != nil {
		logger.Error("transaction service stopped unexpectedly", "error", err)
		return 1
	}
	logger.Info("transaction service stopped")
	return 0
}

func deliverySyncLoop(ctx context.Context, logger *slog.Logger, tasks *fulfillment.PostgresService, sink fulfillment.DeliveryEventSink, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		batchCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		count, err := tasks.ProcessDeliveryEvents(batchCtx, sink, 20)
		cancel()
		if err != nil && ctx.Err() == nil {
			logger.Warn("delivery lifecycle synchronization pending", "processed", count)
		} else if count > 0 {
			logger.Info("synchronized delivery lifecycles", "count", count)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func recoveryLoop(ctx context.Context, logger *slog.Logger, stock *inventory.PostgresService, payments *payment.PostgresService, orders *order.PostgresService, bookings *booking.PostgresService, bookingBalances *bookingbalance.Service, cashWallet *walletcash.Service, foodOrders *food.PostgresService, emergencies *emergency.PostgresService, localMarkets *localverticals.PostgresService, socialNetwork *social.PostgresService, ownerVerification *ownerauthority.Service, checkoutService *checkout.Service, notifications bool, runtime runtimeConfig) {
	ticker := time.NewTicker(runtime.workerInterval)
	defer ticker.Stop()
	for {
		if _, err := cashWallet.Recover(ctx, 100); err != nil && ctx.Err() == nil {
			logger.Warn("monetary wallet reconciliation pending")
		}
		if _, err := bookingBalances.Recover(ctx, 100); err != nil && ctx.Err() == nil {
			logger.Warn("booking final balance reconciliation pending")
		}
		if _, err := ownerVerification.Expire(ctx, 100); err != nil && ctx.Err() == nil {
			logger.Warn("owner verification expiry pending")
		}
		if _, err := localMarkets.RefreshPlanSessions(ctx, 100); err != nil && ctx.Err() == nil {
			logger.Warn("marketplace entitlement refresh pending")
		}
		if _, err := ownerVerification.Reconcile(ctx, 100); err != nil && ctx.Err() == nil {
			logger.Warn("owner verification reconciliation pending")
		}
		if released := stock.Expire(); released > 0 {
			logger.Info("released expired inventory reservations", "count", released)
		}
		if recovered, err := bookings.RecoverCreateIntents(ctx, 100); err != nil && ctx.Err() == nil {
			logger.Warn("booking creation recovery pending", "completed", recovered)
		}
		if expired, err := bookings.Expire(ctx, 100); err != nil && ctx.Err() == nil {
			logger.Warn("expire booking holds and payments", "error", err)
		} else if expired > 0 {
			logger.Info("expired booking payment windows", "count", expired)
		}
		if recovered, err := bookings.RecoverCancellations(ctx, 100); err != nil && ctx.Err() == nil {
			logger.Warn("booking cancellation recovery pending", "completed", recovered)
		}
		if completed, err := bookings.RecoverProviderDeclines(ctx, 100); err != nil && ctx.Err() == nil {
			logger.Warn("service decline compensation pending", "completed", completed)
		} else if completed > 0 {
			logger.Info("completed service decline compensation", "count", completed)
		}
		if reconciled, err := foodOrders.ReconcilePayments(ctx, 100); err != nil && ctx.Err() == nil {
			logger.Warn("food payment reconciliation pending", "completed", reconciled)
		} else if reconciled > 0 {
			logger.Info("reconciled food payment states", "count", reconciled)
		}
		if expired, err := foodOrders.Expire(ctx, 100); err != nil && ctx.Err() == nil {
			logger.Warn("expire restaurant acceptance windows", "error", err)
		} else if expired > 0 {
			logger.Info("expired restaurant acceptance windows", "count", expired)
		}
		if recovered, err := foodOrders.RecoverCompensations(ctx, 100); err != nil && ctx.Err() == nil {
			logger.Warn("food compensation pending", "completed", recovered)
		} else if recovered > 0 {
			logger.Info("recovered food compensation", "count", recovered)
		}
		for _, country := range runtime.countries {
			systemActor := emergency.Actor{TenantID: runtime.tenantID, Country: country, Subject: "00000000-0000-4000-8000-000000000001", Roles: []string{"EMERGENCY_ADMIN"}, MFAVerified: true}
			if escalated, err := emergencies.RunEscalations(systemActor); err != nil && ctx.Err() == nil {
				logger.Warn("run emergency escalations", "country", country, "error", err)
			} else if escalated > 0 {
				logger.Warn("escalated emergency requests", "country", country, "count", escalated)
			}
			retentionActor := localverticals.Actor{TenantID: runtime.tenantID, Country: country, Subject: "00000000-0000-4000-8000-000000000002", Roles: []string{"CONTENT_ADMIN"}, MFAVerified: true}
			if expired, err := localMarkets.ExpireClassifieds(retentionActor); err != nil && ctx.Err() == nil {
				logger.Warn("expire classified listings", "country", country, "error", err)
			} else if expired > 0 {
				logger.Info("expired classified listings", "country", country, "count", expired)
			}
			socialActor := social.Actor{TenantID: runtime.tenantID, Country: country, Subject: "00000000-0000-4000-8000-000000000003", Roles: []string{"CONTENT_ADMIN"}, MFAVerified: true}
			if purged, err := socialNetwork.PurgeExpired(socialActor); err != nil && ctx.Err() == nil {
				logger.Warn("purge expired social content", "country", country, "error", err)
			} else if purged > 0 {
				logger.Info("purged expired social content", "country", country, "count", purged)
			}
		}
		if purged, err := socialNetwork.PurgeCallRelay(ctx, 100); err != nil && ctx.Err() == nil {
			logger.Warn("purge expired call relay payloads", "error", "relay retention pending")
		} else if purged > 0 {
			logger.Info("purged expired call relay payloads", "count", purged)
		}
		if rewarded, err := socialNetwork.ProcessRewards(ctx, 100); err != nil && ctx.Err() == nil {
			logger.Warn("deliver social engagement rewards", "error", err)
		} else if rewarded > 0 {
			logger.Info("delivered social engagement rewards", "count", rewarded)
		}
		if runtime.creatorRewardKeyringFile != "" {
			if _, err := socialNetwork.ProcessCreatorRewards(ctx, 100); err != nil && ctx.Err() == nil {
				logger.Warn("process creator reward claims", "error", err)
			}
		}
		// Cleanup remains active when reward collection is disabled or its
		// cryptographic enrollment keys are intentionally not configured.
		if _, err := socialNetwork.PurgeCreatorTelemetry(ctx, 1000); err != nil && ctx.Err() == nil {
			logger.Warn("purge creator telemetry", "error", err)
		}
		if recovered, err := checkoutService.RecoverPlaceIntents(ctx, 100); err != nil && ctx.Err() == nil {
			logger.Warn("checkout placement recovery pending", "completed", recovered)
		}
		if recovered, err := checkoutService.RecoverRefillIntents(ctx, 100); err != nil && ctx.Err() == nil {
			logger.Warn("wallet refill recovery pending", "completed", recovered)
		}
		if recovered, err := foodOrders.RecoverPlaceIntents(ctx, 100); err != nil && ctx.Err() == nil {
			logger.Warn("food placement recovery pending", "completed", recovered)
		}
		if recovered, err := checkoutService.RecoverPayments(ctx, 100); err != nil && ctx.Err() == nil {
			logger.Warn("checkout payment recovery pending", "completed", recovered)
		}
		if recovered, err := checkoutService.RecoverReturns(ctx, 100); err != nil && ctx.Err() == nil {
			logger.Warn("return recovery pending", "completed", recovered)
		}
		if recovered, err := checkoutService.RecoverCancellations(ctx, 100); err != nil && ctx.Err() == nil {
			logger.Warn("customer cancellation recovery pending", "completed", recovered)
		}
		if recovered, err := payments.ProcessOutcomes(ctx, 100, checkoutService.ApplyProviderOutcome); err != nil && ctx.Err() == nil {
			logger.Warn("verified payment outcome recovery pending", "completed", recovered)
		}
		if completed, err := checkoutService.ProcessShipmentRejections(ctx, 100); err != nil && ctx.Err() == nil {
			logger.Warn("shipment compensation pending", "completed", completed)
		} else if completed > 0 {
			logger.Info("completed shipment compensation", "count", completed)
		}
		if completed, err := checkoutService.ProcessVendorRejections(ctx, 100); err != nil && ctx.Err() == nil {
			logger.Warn("vendor rejection compensation pending", "completed", completed)
		} else if completed > 0 {
			logger.Info("completed vendor rejection compensation", "count", completed)
		}
		if notifications {
			if _, err := orders.ProcessNotifications(ctx, 100); err != nil && ctx.Err() == nil {
				logger.Warn("process order notifications", "error", err)
			}
		}
		candidates, err := payments.ReconciliationCandidates(ctx, runtime.reconciliationAge, 100)
		if err != nil && ctx.Err() == nil {
			logger.Warn("list payment reconciliation candidates", "error", err)
		}
		for _, candidate := range candidates {
			value, reconcileErr := payments.ReconcileWithProvider(ctx, candidate.Scope, candidate.PaymentID)
			if reconcileErr != nil {
				if !errors.Is(reconcileErr, payment.ErrProviderUnavailable) && !errors.Is(reconcileErr, payment.ErrReconciliation) && ctx.Err() == nil {
					logger.Warn("reconcile payment", "payment_id", candidate.PaymentID, "error", reconcileErr)
				}
				continue
			}
			if finalizeErr := checkoutService.ApplyProviderOutcome(ctx, "reconcile-"+value.ID, value); finalizeErr != nil && ctx.Err() == nil {
				logger.Warn("finalize reconciled payment", "payment_id", value.ID, "error", finalizeErr)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func paymentProviders(runtime runtimeConfig) (map[payment.Method][]byte, map[payment.Method]payment.ProviderInitializer, error) {
	secrets := map[payment.Method][]byte{}
	providers := map[payment.Method]payment.ProviderInitializer{}
	for method, value := range map[payment.Method]providerRuntime{payment.MethodRazorpay: runtime.razorpay, payment.MethodPaystack: runtime.paystack} {
		if value.publicKey == "" {
			continue
		}
		apiSecret, err := readSecret(value.apiSecretFile, 4096)
		if err != nil {
			return nil, nil, fmt.Errorf("%s API secret is unavailable or invalid", method)
		}
		webhookSecret, err := readSecret(value.webhookFile, 4096)
		if err != nil || len(webhookSecret) < 32 {
			return nil, nil, fmt.Errorf("%s webhook secret is unavailable or invalid", method)
		}
		config := payment.HTTPProviderConfig{BaseURL: value.baseURL, PublicKey: value.publicKey, Secret: apiSecret, Timeout: runtime.providerTimeout}
		var provider payment.ProviderInitializer
		if method == payment.MethodRazorpay {
			provider, err = payment.NewRazorpayProvider(config)
		} else {
			provider, err = payment.NewPaystackProvider(config)
		}
		if err != nil {
			return nil, nil, fmt.Errorf("configure %s provider: %w", method, err)
		}
		secrets[method], providers[method] = webhookSecret, provider
	}
	return secrets, providers, nil
}

func loadWalletProgram(path string) (wallet.Program, error) {
	if path == "" {
		return wallet.Program{}, nil
	}
	contents, err := readRegularFile(path, 256*1024)
	if err != nil {
		return wallet.Program{}, err
	}
	decoder := json.NewDecoder(strings.NewReader(string(contents)))
	decoder.DisallowUnknownFields()
	var input walletProgramFile
	if decoder.Decode(&input) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return wallet.Program{}, errors.New("wallet program is invalid")
	}
	result := wallet.Program{ReferralBaseURL: input.ReferralBaseURL, Campaigns: input.Campaigns}
	for _, value := range input.RefillOffers {
		duration, err := time.ParseDuration(value.ExpiresAfter)
		if err != nil {
			return wallet.Program{}, errors.New("wallet refill expiry is invalid")
		}
		result.RefillOffers = append(result.RefillOffers, wallet.RefillOffer{ID: value.ID, Country: value.Country, Points: value.Points, BonusPoints: value.BonusPoints, Price: value.Price, PaymentMethods: value.PaymentMethods, ExpiresAfter: duration})
	}
	return result, nil
}

func loadRuntimeConfig(lookup func(string) (string, bool)) (runtimeConfig, error) {
	wrapped := func(key string) (string, bool) {
		switch key {
		case "SERVICE_NAME":
			return valueOrDefault(lookup, key, "planext4u-transaction"), true
		case "HTTP_ADDRESS":
			return valueOrDefault(lookup, key, ":8086"), true
		default:
			return lookup(key)
		}
	}
	base, err := platformconfig.LoadFrom(wrapped)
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
		databaseMaxConns: 100, databaseMinConns: 10, databaseMaxLifetime: 30 * time.Minute,
		tenantID: requiredValue(lookup, "TENANT_ID"), countries: splitValues(valueOrDefault(lookup, "SUPPORTED_COUNTRIES", "IN")),
		walletProgramFile: requiredValue(lookup, "WALLET_PROGRAM_FILE"), bookingOTPKeyFile: requiredValue(lookup, "BOOKING_OTP_KEY_FILE"), emergencyDataKeyFile: requiredValue(lookup, "EMERGENCY_DATA_KEY_FILE"), localContactKeyFile: requiredValue(lookup, "LOCAL_VERTICALS_CONTACT_KEY_FILE"), providerTimeout: 15 * time.Second,
		workerInterval: 5 * time.Second, reconciliationAge: 2 * time.Minute,
		rewardPolicy:                 wallet.RewardPolicy{DailyDeviceCap: 100, Cooldown: time.Minute, ReferralSenderPoints: 100, ReferralRecipientPoints: 50, ReferralExpiry: 365 * 24 * time.Hour},
		notificationSecretFile:       requiredValue(lookup, "ORDER_NOTIFICATION_HMAC_KEY_FILE"),
		privateReadKeyFile:           requiredValue(lookup, "MEDIA_PRIVATE_READ_KEY_FILE"),
		paymentRecoveryCursorKeyFile: requiredValue(lookup, "PAYMENT_RECOVERY_CURSOR_KEY_FILE"),
		callRelayKeyFile:             requiredValue(lookup, "SOCIAL_CALL_RELAY_KEY_FILE"),
		creatorRewardKeyringFile:     requiredValue(lookup, "SOCIAL_CREATOR_KEYRING_FILE"),
		exactRiderDutyRequired:       base.Environment == platformconfig.EnvironmentProduction,
	}
	result.carrierDelivery, err = loadCarrierRuntimeConfig(lookup, result.tenantID, result.countries)
	if err != nil {
		return runtimeConfig{}, err
	}
	if raw := requiredValue(lookup, "FULFILLMENT_EXACT_DUTY_REQUIRED"); raw != "" {
		if raw != "true" && raw != "false" {
			return runtimeConfig{}, errors.New("FULFILLMENT_EXACT_DUTY_REQUIRED must be true or false")
		}
		result.exactRiderDutyRequired = raw == "true"
	}
	if raw := requiredValue(lookup, "PARTICIPANT_NEW_ACTIVITY_ENABLED"); raw != "" {
		if raw != "true" && raw != "false" {
			return runtimeConfig{}, errors.New("PARTICIPANT_NEW_ACTIVITY_ENABLED must be true or false")
		}
		result.newActivity = raw == "true"
	}
	if raw := requiredValue(lookup, "BOOKING_VERIFIED_SERVICE_LOCATION_ENABLED"); raw != "" {
		if raw != "true" && raw != "false" {
			return runtimeConfig{}, errors.New("BOOKING_VERIFIED_SERVICE_LOCATION_ENABLED must be true or false")
		}
		result.verifiedServiceLocation = raw == "true"
	}
	result.socialICEProviderTokenFile = requiredValue(lookup, "SOCIAL_ICE_PROVIDER_TOKEN_FILE")
	if raw := requiredValue(lookup, "SOCIAL_ICE_PROVIDER_URL"); raw != "" {
		result.socialICEProviderURL, err = parseServiceURL(raw, base.Environment)
		if err != nil || (base.Environment != platformconfig.EnvironmentDevelopment && result.socialICEProviderURL.Scheme != "https") {
			return runtimeConfig{}, errors.New("SOCIAL_ICE_PROVIDER_URL requires a valid HTTPS provider endpoint")
		}
	}
	if result.callRelayKeyFile != "" || result.socialICEProviderURL != nil || result.socialICEProviderTokenFile != "" {
		if result.callRelayKeyFile == "" || result.socialICEProviderURL == nil || result.socialICEProviderTokenFile == "" {
			return runtimeConfig{}, errors.New("social relay key, ICE provider URL and credential file must be supplied together")
		}
	}
	result.razorpay, err = loadProviderRuntime(lookup, "RAZORPAY", "RAZORPAY_KEY_ID")
	if err != nil {
		return runtimeConfig{}, err
	}
	if base.Environment == platformconfig.EnvironmentStaging && result.razorpay.publicKey != "" {
		// Live staging is an explicit operator decision. Never silently treat a
		// live merchant key as a test key, or allow an alternate API origin.
		live := requiredValue(lookup, "RAZORPAY_ALLOW_LIVE_STAGING")
		if live != "" && live != "true" && live != "false" {
			return runtimeConfig{}, errors.New("RAZORPAY_ALLOW_LIVE_STAGING must be true or false")
		}
		if !(strings.HasPrefix(result.razorpay.publicKey, "rzp_test_") || live == "true" && strings.HasPrefix(result.razorpay.publicKey, "rzp_live_")) ||
			(result.razorpay.baseURL != nil && result.razorpay.baseURL.String() != "https://api.razorpay.com") {
			return runtimeConfig{}, errors.New("staging Razorpay requires test keys or explicit live-mode authorization, and the official API origin")
		}
	}
	result.paystack, err = loadProviderRuntime(lookup, "PAYSTACK", "PAYSTACK_PUBLIC_KEY")
	if err != nil {
		return runtimeConfig{}, err
	}
	result.bankProviderTokenFile = requiredValue(lookup, "BANK_VERIFICATION_PROVIDER_TOKEN_FILE")
	result.bankReturnURL = requiredValue(lookup, "BANK_VERIFICATION_RETURN_URL")
	hosts := requiredValue(lookup, "BANK_VERIFICATION_HOSTED_HOSTS")
	if hosts != "" {
		result.bankHostedHosts = strings.Split(hosts, ",")
	}
	if raw := requiredValue(lookup, "BANK_VERIFICATION_PROVIDER_URL"); raw != "" {
		result.bankProviderURL, err = parseServiceURL(raw, base.Environment)
		if err != nil {
			return runtimeConfig{}, errors.New("BANK_VERIFICATION_PROVIDER_URL is invalid")
		}
	}
	if result.bankProviderURL != nil || result.bankProviderTokenFile != "" || result.bankReturnURL != "" || len(result.bankHostedHosts) > 0 {
		if result.bankProviderURL == nil || result.bankProviderTokenFile == "" || result.bankReturnURL == "" || len(result.bankHostedHosts) == 0 {
			return runtimeConfig{}, errors.New("bank provider URL, token file, return URL and hosted hosts must be supplied together")
		}
	}

	result.cashRefundTokenFile = requiredValue(lookup, "CASH_REFUND_PROVIDER_TOKEN_FILE")
	result.cashRefundWebhookKeyFile = requiredValue(lookup, "CASH_REFUND_WEBHOOK_KEY_FILE")
	if raw := requiredValue(lookup, "CASH_REFUND_PROVIDER_URL"); raw != "" {
		result.cashRefundProviderURL, err = parseServiceURL(raw, base.Environment)
		if err != nil || result.cashRefundProviderURL.Scheme != "https" {
			return runtimeConfig{}, errors.New("cash refund provider URL must use HTTPS")
		}
	}
	if result.cashRefundProviderURL != nil || result.cashRefundTokenFile != "" || result.cashRefundWebhookKeyFile != "" {
		if result.cashRefundProviderURL == nil || result.cashRefundTokenFile == "" || result.cashRefundWebhookKeyFile == "" {
			return runtimeConfig{}, errors.New("cash refund provider URL, token file and callback key must be supplied together")
		}
	}
	result.ownerVerification, err = loadHostedBridge(lookup, "OWNER_VERIFICATION", true, base.Environment)
	if err != nil {
		return runtimeConfig{}, err
	}
	result.marketplacePlan, err = loadHostedBridge(lookup, "MARKETPLACE_PLAN", false, base.Environment)
	if err != nil {
		return runtimeConfig{}, err
	}
	result.valuationProviderTokenFile = requiredValue(lookup, "MARKETPLACE_VALUATION_PROVIDER_TOKEN_FILE")
	if raw := requiredValue(lookup, "MARKETPLACE_VALUATION_PROVIDER_URL"); raw != "" {
		result.valuationProviderURL, err = parseServiceURL(raw, base.Environment)
		if err != nil || result.valuationProviderURL.Scheme != "https" {
			return runtimeConfig{}, errors.New("marketplace valuation provider URL must use HTTPS")
		}
	}
	if (result.valuationProviderURL == nil) != (result.valuationProviderTokenFile == "") {
		return runtimeConfig{}, errors.New("marketplace valuation provider URL and token file must be supplied together")
	}
	if raw := requiredValue(lookup, "MEDIA_BASE_URL"); raw != "" {
		result.mediaURL, err = parseServiceURL(raw, base.Environment)
		if err != nil {
			return runtimeConfig{}, errors.New("MEDIA_BASE_URL is invalid")
		}
	}

	if raw := requiredValue(lookup, "NOTIFICATION_BASE_URL"); raw != "" {
		result.notificationURL, err = parseServiceURL(raw, base.Environment)
		if err != nil {
			return runtimeConfig{}, fmt.Errorf("NOTIFICATION_BASE_URL is invalid")
		}
	}
	for key, destination := range map[string]*time.Duration{"PROVIDER_TIMEOUT": &result.providerTimeout, "DATABASE_MAX_LIFETIME": &result.databaseMaxLifetime, "WORKER_INTERVAL": &result.workerInterval, "RECONCILIATION_AGE": &result.reconciliationAge, "REWARD_COOLDOWN": &result.rewardPolicy.Cooldown, "REFERRAL_EXPIRY": &result.rewardPolicy.ReferralExpiry} {
		if raw := requiredValue(lookup, key); raw != "" {
			*destination, err = time.ParseDuration(raw)
			if err != nil {
				return runtimeConfig{}, fmt.Errorf("%s must be a duration", key)
			}
		}
	}
	for key, destination := range map[string]*int64{"REWARD_DAILY_DEVICE_CAP": &result.rewardPolicy.DailyDeviceCap, "REFERRAL_SENDER_POINTS": &result.rewardPolicy.ReferralSenderPoints, "REFERRAL_RECIPIENT_POINTS": &result.rewardPolicy.ReferralRecipientPoints} {
		if raw := requiredValue(lookup, key); raw != "" {
			*destination, err = strconv.ParseInt(raw, 10, 64)
			if err != nil {
				return runtimeConfig{}, fmt.Errorf("%s must be an integer", key)
			}
		}
	}
	for key, destination := range map[string]*int32{"DATABASE_MAX_CONNS": &result.databaseMaxConns, "DATABASE_MIN_CONNS": &result.databaseMinConns} {
		if raw := requiredValue(lookup, key); raw != "" {
			parsed, parseErr := strconv.ParseInt(raw, 10, 32)
			if parseErr != nil {
				return runtimeConfig{}, fmt.Errorf("%s must be an integer", key)
			}
			*destination = int32(parsed)
		}
	}
	if (result.databaseURLFile == "") == (result.databaseURL == "") || uuid.Validate(result.tenantID) != nil || len(result.countries) == 0 || result.bookingOTPKeyFile == "" || result.emergencyDataKeyFile == "" || result.localContactKeyFile == "" ||
		result.databaseMaxConns < 1 || result.databaseMaxConns > 500 || result.databaseMinConns < 0 || result.databaseMinConns > result.databaseMaxConns ||
		result.databaseMaxLifetime < time.Minute || result.databaseMaxLifetime > 24*time.Hour || result.providerTimeout < time.Second || result.providerTimeout > 30*time.Second ||
		result.workerInterval < time.Second || result.workerInterval > time.Minute || result.reconciliationAge < time.Minute || result.reconciliationAge > 24*time.Hour ||
		result.rewardPolicy.DailyDeviceCap < 0 || result.rewardPolicy.Cooldown < 0 || result.rewardPolicy.ReferralSenderPoints < 0 || result.rewardPolicy.ReferralRecipientPoints < 0 || result.rewardPolicy.ReferralExpiry < 0 {
		return runtimeConfig{}, errors.New("required transaction settings are missing or outside their safe range")
	}
	for _, country := range result.countries {
		if len(country) != 2 || country != strings.ToUpper(country) {
			return runtimeConfig{}, errors.New("SUPPORTED_COUNTRIES must contain uppercase ISO alpha-2 codes")
		}
		if base.Environment != platformconfig.EnvironmentDevelopment && (country == "IN" && result.razorpay.publicKey == "" || country == "NG" && result.paystack.publicKey == "") {
			return runtimeConfig{}, fmt.Errorf("the payment provider for %s is required", country)
		}
	}
	if base.Environment != platformconfig.EnvironmentDevelopment && (result.walletProgramFile == "" || result.notificationURL == nil || result.notificationSecretFile == "") {
		return runtimeConfig{}, errors.New("wallet program and notification authentication are required outside development")
	}
	if base.Environment != platformconfig.EnvironmentDevelopment && result.mediaURL == nil {
		return runtimeConfig{}, errors.New("MEDIA_BASE_URL is required outside development")
	}
	return result, nil
}

func loadProviderRuntime(lookup func(string) (string, bool), prefix, publicKeyName string) (providerRuntime, error) {
	result := providerRuntime{publicKey: requiredValue(lookup, publicKeyName), apiSecretFile: requiredValue(lookup, prefix+"_API_SECRET_FILE"), webhookFile: requiredValue(lookup, prefix+"_WEBHOOK_SECRET_FILE")}
	if result.publicKey == "" && result.apiSecretFile == "" && result.webhookFile == "" {
		return result, nil
	}
	if result.publicKey == "" || result.apiSecretFile == "" || result.webhookFile == "" {
		return providerRuntime{}, fmt.Errorf("%s provider settings must be supplied together", prefix)
	}
	if raw := requiredValue(lookup, prefix+"_BASE_URL"); raw != "" {
		parsed, err := url.Parse(raw)
		if err != nil {
			return providerRuntime{}, fmt.Errorf("%s_BASE_URL is invalid", prefix)
		}
		result.baseURL = parsed
	}
	return result, nil
}

func databaseConfig(value string, runtime runtimeConfig) (*pgxpool.Config, error) {
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") || parsed.Host == "" {
		return nil, errors.New("database URL is invalid")
	}
	if runtime.service.Environment != platformconfig.EnvironmentDevelopment && parsed.Query().Get("sslmode") != "verify-full" {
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

func loadDatabaseURL(runtime runtimeConfig) (string, error) {
	if runtime.databaseURL != "" {
		return runtime.databaseURL, nil
	}
	contents, err := readRegularFile(runtime.databaseURLFile, 4096)
	return strings.TrimSpace(string(contents)), err
}

func readSecret(path string, limit int64) ([]byte, error) {
	contents, err := readRegularFile(path, limit)
	if err != nil {
		return nil, err
	}
	contents = []byte(strings.TrimSpace(string(contents)))
	if len(contents) < 16 {
		return nil, errors.New("secret is too short")
	}
	return contents, nil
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

func parseServiceURL(raw string, environment platformconfig.Environment) (*url.URL, error) {
	value, err := url.Parse(raw)
	privateHTTP := value != nil && value.Scheme == "http" &&
		(!strings.Contains(value.Hostname(), ".") || strings.HasSuffix(strings.ToLower(value.Hostname()), ".internal"))
	if err != nil || !value.IsAbs() || value.Host == "" || value.User != nil || value.RawQuery != "" || value.Fragment != "" ||
		(value.Scheme != "https" && !(environment == platformconfig.EnvironmentDevelopment && value.Scheme == "http") && !privateHTTP) {
		return nil, errors.New("service URL is invalid")
	}
	return value, nil
}

func transactionRoute(request *http.Request) string {
	path := request.URL.Path
	switch {
	case path == "/v1/vendor/bank-replacement-requests", path == "/v1/vendor/bank-replacement-requests/current":
		return path
	case strings.HasPrefix(path, "/v1/vendor/bank-replacement-requests/"):
		return "/v1/vendor/bank-replacement-requests/{request_id}/cancel"
	case strings.Contains(path, "/bank-verifications"):
		return "/v1/{role}/bank-verifications/{action}"
	case path == "/v1/cart":
		return "/v1/cart"
	case strings.HasPrefix(path, "/v1/cart/items/"):
		return "/v1/cart/items/{variant_id}"
	case path == "/v1/addresses", path == "/v1/delivery-slots", path == "/v1/checkout/quotes", path == "/v1/checkout/orders", path == "/v1/orders", path == "/v1/wallet", path == "/v1/wallet/experience", path == "/v1/wallet/referrals", path == "/v1/wallet/refills":
		return path
	case strings.HasPrefix(path, "/v1/addresses/"):
		return "/v1/addresses/{address_id}"
	case path == "/v1/payments/recovery":
		return "/v1/payments/recovery"
	case strings.HasPrefix(path, "/v1/payments/webhooks/"):
		return "/v1/payments/webhooks/{provider}"
	case strings.HasPrefix(path, "/v1/payments/"):
		return "/v1/payments/{payment_id}"
	case strings.HasPrefix(path, "/v1/orders/"):
		return "/v1/orders/{order_id}"
	case path == "/v1/services", path == "/v1/services/locations":
		return path
	case strings.HasPrefix(path, "/v1/services/") && strings.HasSuffix(path, "/slots"):
		return "/v1/services/{service_id}/slots"
	case strings.HasPrefix(path, "/v1/services/"):
		return "/v1/services/{service_id}"
	case path == "/v1/service-slot-holds":
		return path
	case strings.HasPrefix(path, "/v1/service-slot-holds/"):
		return "/v1/service-slot-holds/{hold_id}"
	case path == "/v1/service-bookings":
		return path
	case strings.HasPrefix(path, "/v1/service-bookings/"):
		return "/v1/service-bookings/{booking_id}/action"
	case strings.HasPrefix(path, "/v1/vendor/"):
		return "/v1/vendor/{resource}"
	case path == "/v1/restaurants", path == "/v1/food-carts", path == "/v1/food-orders":
		return path
	case strings.HasPrefix(path, "/v1/restaurants/"):
		return "/v1/restaurants/{restaurant_id}/menu"
	case strings.HasPrefix(path, "/v1/food-orders/"):
		return "/v1/food-orders/{order_id}/action"
	case strings.HasPrefix(path, "/v1/rider/applications/"):
		return "/v1/rider/applications/{rider_id}/review"
	case path == "/v1/rider/applications", path == "/v1/rider/profile", path == "/v1/rider/duty", path == "/v1/rider/duty/start", path == "/v1/rider/duty/end", path == "/v1/rider/offers", path == "/v1/rider/tasks", path == "/v1/rider/location", path == "/v1/rider/offline-recovery", path == "/v1/rider/emergency-incidents":
		return path
	case strings.HasPrefix(path, "/v1/rider/duties/") && strings.HasSuffix(path, "/end"):
		return "/v1/rider/duties/{duty_id}/end"
	case strings.HasPrefix(path, "/v1/rider/duties/") && strings.HasSuffix(path, "/location"):
		return "/v1/rider/duties/{duty_id}/location"
	case strings.HasPrefix(path, "/v1/rider/emergency-incidents/") && strings.HasSuffix(path, "/location"):
		return "/v1/rider/emergency-incidents/{incident_id}/location"
	case strings.HasPrefix(path, "/v1/rider/emergency-incidents/"):
		return "/v1/rider/emergency-incidents/{incident_id}"
	case strings.HasPrefix(path, "/v1/rider/tasks/"):
		return "/v1/rider/tasks/{task_id}/action"
	case strings.HasPrefix(path, "/v1/rider/offers/") && strings.HasSuffix(path, "/decline"):
		return "/v1/rider/offers/{offer_id}/decline"
	case strings.HasPrefix(path, "/v1/rider/locations/"):
		return "/v1/rider/locations/{rider_id}"
	case path == "/v1/dispatch/tasks", path == "/v1/dispatch/stale-assignment-sweep":
		return path
	case strings.HasPrefix(path, "/v1/dispatch/tasks/"):
		return "/v1/dispatch/tasks/{task_id}/action"
	case strings.HasPrefix(path, "/v1/order-chats/"):
		return "/v1/order-chats/{resource}"
	case path == "/v1/settlements/ledger", path == "/v1/settlements/seed", path == "/v1/settlements/reconciliation", path == "/v1/payouts":
		return path
	case strings.HasPrefix(path, "/v1/payouts/"):
		return "/v1/payouts/{payout_id}/action"
	case strings.HasPrefix(path, "/v1/operations/"):
		return "/v1/operations/{resource}"
	case strings.HasPrefix(path, "/v1/emergency/"):
		return "/v1/emergency/{resource}"
	case strings.HasPrefix(path, "/v1/homes/"):
		return "/v1/homes/{resource}"
	case strings.HasPrefix(path, "/v1/classifieds/"):
		return "/v1/classifieds/{resource}"
	case strings.HasPrefix(path, "/v1/advertising/"):
		return "/v1/advertising/{resource}"
	case strings.HasPrefix(path, "/v1/social/"):
		return "/v1/social/{resource}"
	case strings.HasPrefix(path, "/v1/moderation/"):
		return "/v1/moderation/{resource}"
	default:
		return "unmatched"
	}
}

func requiredValue(lookup func(string) (string, bool), key string) string {
	value, _ := lookup(key)
	return strings.TrimSpace(value)
}

func valueOrDefault(lookup func(string) (string, bool), key, fallback string) string {
	if value := requiredValue(lookup, key); value != "" {
		return value
	}
	return fallback
}

func splitValues(value string) []string {
	result := []string{}
	seen := map[string]bool{}
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		if item != "" && !seen[item] {
			seen[item] = true
			result = append(result, item)
		}
	}
	return result
}

func loadHostedBridge(lookup func(string) (string, bool), prefix string, requiresReturn bool, environment platformconfig.Environment) (hostedBridgeRuntime, error) {
	var result hostedBridgeRuntime
	var err error
	raw := requiredValue(lookup, prefix+"_PROVIDER_URL")
	result.TokenFile = requiredValue(lookup, prefix+"_PROVIDER_TOKEN_FILE")
	result.ReturnURL = requiredValue(lookup, prefix+"_RETURN_URL")
	for _, host := range strings.Split(requiredValue(lookup, prefix+"_HOSTED_HOSTS"), ",") {
		host = strings.ToLower(strings.TrimSpace(host))
		if host != "" {
			if strings.ContainsAny(host, "/:@?# \r\n\t") {
				return result, fmt.Errorf("%s hosted host is invalid", prefix)
			}
			result.Hosts = append(result.Hosts, host)
		}
	}
	if raw == "" && result.TokenFile == "" && result.ReturnURL == "" && len(result.Hosts) == 0 {
		return result, nil
	}
	if raw == "" || result.TokenFile == "" || len(result.Hosts) == 0 || requiresReturn && result.ReturnURL == "" {
		return result, fmt.Errorf("%s provider URL, token file, hosted hosts and required return URL must be supplied together", prefix)
	}
	result.URL, err = parseServiceURL(raw, environment)
	if err != nil || environment != platformconfig.EnvironmentDevelopment && result.URL.Scheme != "https" {
		return result, fmt.Errorf("%s provider URL is invalid", prefix)
	}
	if result.ReturnURL != "" {
		parsed, parseErr := url.Parse(result.ReturnURL)
		if parseErr != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
			return result, fmt.Errorf("%s return URL is invalid", prefix)
		}
	}
	return result, nil
}
