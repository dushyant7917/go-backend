package main

import (
	"fmt"
	"log"
	"os"
	"time"

	commonResponse "go-backend/internal/common/response"

	"github.com/getsentry/sentry-go"
	sentrygin "github.com/getsentry/sentry-go/gin"

	autopayBootstrap "go-backend/internal/apps/autopay/bootstrap"
	autopayHandler "go-backend/internal/apps/autopay/handler"
	autopayRepository "go-backend/internal/apps/autopay/repository"
	dailystoryHandler "go-backend/internal/apps/dailystory/handler"
	dailystoryInngest "go-backend/internal/apps/dailystory/inngest"
	dailystoryRepository "go-backend/internal/apps/dailystory/repository"
	dailystoryService "go-backend/internal/apps/dailystory/service"
	inngestConfigHandler "go-backend/internal/apps/inngest/config/handler"
	inngestConfigRepository "go-backend/internal/apps/inngest/config/repository"
	inngestConfigService "go-backend/internal/apps/inngest/config/service"
	metaEventHandler "go-backend/internal/apps/meta_event/handler"
	metaEventRepository "go-backend/internal/apps/meta_event/repository"
	metaEventService "go-backend/internal/apps/meta_event/service"
	metaDatasetRepository "go-backend/internal/apps/metadataset/config/repository"
	otpHandler "go-backend/internal/apps/otp/handler"
	otpRepository "go-backend/internal/apps/otp/repository"
	otpService "go-backend/internal/apps/otp/service"
	posthogConfigHandler "go-backend/internal/apps/posthog/config/handler"
	posthogConfigRepository "go-backend/internal/apps/posthog/config/repository"
	posthogConfigService "go-backend/internal/apps/posthog/config/service"
	r2ConfigHandler "go-backend/internal/apps/r2/config/handler"
	r2ConfigRepository "go-backend/internal/apps/r2/config/repository"
	r2ConfigService "go-backend/internal/apps/r2/config/service"
	configHandler "go-backend/internal/apps/razorpay/config/handler"
	configRepository "go-backend/internal/apps/razorpay/config/repository"
	configService "go-backend/internal/apps/razorpay/config/service"
	recurringPaymentHandler "go-backend/internal/apps/razorpay/recurring_payment/handler"
	recurringPaymentRepository "go-backend/internal/apps/razorpay/recurring_payment/repository"
	recurringPaymentService "go-backend/internal/apps/razorpay/recurring_payment/service"
	razorpayHandler "go-backend/internal/apps/razorpay/subscription/handler"
	razorpayRepository "go-backend/internal/apps/razorpay/subscription/repository"
	razorpayService "go-backend/internal/apps/razorpay/subscription/service"
	referralHandler "go-backend/internal/apps/referral/handler"
	referralRepository "go-backend/internal/apps/referral/repository"
	referralService "go-backend/internal/apps/referral/service"
	sanskaarHandler "go-backend/internal/apps/sanskaar/handler"
	"go-backend/internal/apps/sanskaar/hinducalendar"
	sanskaarInngest "go-backend/internal/apps/sanskaar/inngest"
	sanskaarRepository "go-backend/internal/apps/sanskaar/repository"
	sanskaarService "go-backend/internal/apps/sanskaar/service"
	truecallerHandler "go-backend/internal/apps/truecaller/handler"
	truecallerRepository "go-backend/internal/apps/truecaller/repository"
	truecallerService "go-backend/internal/apps/truecaller/service"
	userHandler "go-backend/internal/apps/user/handler"
	userRepository "go-backend/internal/apps/user/repository"
	userService "go-backend/internal/apps/user/service"
	"go-backend/internal/common/constants"
	"go-backend/internal/common/database"
	"go-backend/internal/common/middleware"
	"go-backend/internal/common/subscriptionstatus"
	"go-backend/pkg/notification"
	"go-backend/pkg/truecaller"

	"github.com/gin-gonic/gin"
	"github.com/inngest/inngestgo"
	"github.com/joho/godotenv"
)

func main() {
	// Load environment variables from appropriate file
	env := getEnv("GO_ENV", "local")
	envFile := ".env." + env
	if err := godotenv.Load(envFile); err != nil {
		// Fallback to .env if environment-specific file not found
		if err := godotenv.Load(); err != nil {
			log.Printf("No %s or .env file found, using environment variables", envFile)
		}
	}

	// Initialize Sentry
	sentryDsn := getEnv("SENTRY_DSN", "")
	if sentryDsn != "" {
		err := sentry.Init(sentry.ClientOptions{
			Dsn:              sentryDsn,
			Environment:      env,
			TracesSampleRate: 1.0,
		})
		if err != nil {
			log.Printf("Sentry initialization failed: %v", err)
		} else {
			log.Println("Sentry initialized successfully")
		}
		defer sentry.Flush(2 * time.Second)
	} else {
		log.Println("SENTRY_DSN not set, skipping Sentry initialization")
	}

	// Database configuration
	dbConfig := database.ConfigFromEnv()

	// Connect to database
	db, err := database.NewConnection(dbConfig)
	if err != nil {
		log.Fatalf("Failed to connect to database: %v", err)
	}

	// Initialize Razorpay dependencies
	// Note: With multi-client support, Razorpay credentials are now stored per config in the database
	// The old environment variables are no longer used for subscription operations
	configRepo := configRepository.NewRazorpayConfigRepository(db)
	configSvc := configService.NewRazorpayConfigService(configRepo)
	configH := configHandler.NewRazorpayConfigHandler(configSvc)

	// Initialize Meta dataset dependencies
	metaDatasetRepo := metaDatasetRepository.NewMetaDatasetConfigRepository(db)

	// Initialize R2 Config dependencies
	r2ConfigRepo := r2ConfigRepository.NewR2ConfigRepository(db)
	r2ConfigSvc := r2ConfigService.NewR2ConfigService(r2ConfigRepo)
	r2ConfigH := r2ConfigHandler.NewR2ConfigHandler(r2ConfigSvc)

	// Initialize R2 Client Factory for dynamic per-app R2 clients
	r2ClientFactory := r2ConfigService.NewR2ClientFactory(r2ConfigRepo)

	subscriptionRepo := razorpayRepository.NewSubscriptionRepository(db)
	subscriptionService := razorpayService.NewSubscriptionService(
		subscriptionRepo,
		configRepo,
		metaDatasetRepo,
	)
	subscriptionHandler := razorpayHandler.NewSubscriptionHandler(subscriptionService)

	// Initialize repositories
	userRepo := userRepository.NewUserRepository(db)

	// Initialize Recurring Payment dependencies
	recurringPaymentRepo := recurringPaymentRepository.NewRecurringPaymentRepository(db)
	posthogConfigRepo := posthogConfigRepository.NewPostHogConfigRepository(db)
	// Initialize Meta Event dependencies
	metaEventRepo := metaEventRepository.NewMetaEventRepository(db)
	metaEventSvc := metaEventService.NewMetaEventService(metaEventRepo)
	metaEventH := metaEventHandler.NewMetaEventHandler(metaEventSvc)

	recurringPaymentSvc := recurringPaymentService.NewRecurringPaymentService(recurringPaymentRepo, configRepo, userRepo, metaDatasetRepo, posthogConfigRepo, metaEventSvc)
	recurringPaymentH := recurringPaymentHandler.NewRecurringPaymentHandler(recurringPaymentSvc)

	// Initialize Referral dependencies
	referralRepo := referralRepository.NewReferralRepository(db)
	referralSvc := referralService.NewReferralService(referralRepo)
	referralH := referralHandler.NewReferralHandler(referralSvc)

	// Initialize PostHog Config dependencies
	posthogConfigSvc := posthogConfigService.NewPostHogConfigService(posthogConfigRepo)
	posthogConfigH := posthogConfigHandler.NewPostHogConfigHandler(posthogConfigSvc)

	// Initialize services
	userSvc := userService.NewUserService(userRepo, r2ClientFactory)

	// Initialize handlers
	userH := userHandler.NewUserHandler(userSvc)

	// Initialize OTP dependencies.
	// In production, pick the provider based on which env vars are set:
	//   TWO_FACTOR_API_KEY + TWO_FACTOR_TEMPLATE_NAME → 2factor.in
	//   AUTHKEY_API_KEY   + AUTHKEY_TEMPLATE_ID        → AuthKey.io
	// Non-prod falls back to a no-op provider that only logs the OTP.
	var otpProvider otpService.OTPProvider
	if env == "prod" {
		twoFactorAPIKey := getEnv("TWO_FACTOR_API_KEY", "")
		twoFactorTemplate := getEnv("TWO_FACTOR_TEMPLATE_NAME", "")
		authKey := getEnv("AUTHKEY_API_KEY", "")
		authKeyTemplateID := getEnv("AUTHKEY_TEMPLATE_ID", "")

		switch {
		case twoFactorAPIKey != "" && twoFactorTemplate != "":
			otpProvider = otpService.NewTwoFactorProvider(twoFactorAPIKey, twoFactorTemplate)
			log.Println("Using 2Factor SMS provider (production mode)")
		case authKey != "" && authKeyTemplateID != "":
			otpProvider = otpService.NewAuthKeyProvider(authKey, authKeyTemplateID)
			log.Println("Using AuthKey SMS provider (production mode)")
		default:
			log.Fatal("production requires either TWO_FACTOR_API_KEY+TWO_FACTOR_TEMPLATE_NAME or AUTHKEY_API_KEY+AUTHKEY_TEMPLATE_ID")
		}
	} else {
		otpProvider = otpService.NewNoOpProvider()
		log.Println("Using No-Op provider - OTP will be logged only (local/dev mode)")
	}

	phoneOTPRepo := otpRepository.NewPhoneOTPRepository(db)
	emailOTPRepo := otpRepository.NewEmailOTPRepository(db)
	phoneOTPSvc := otpService.NewPhoneOTPService(phoneOTPRepo, otpProvider)
	emailOTPSvc := otpService.NewEmailOTPService(emailOTPRepo)
	phoneOTPH := otpHandler.NewPhoneOTPHandler(phoneOTPSvc)
	emailOTPH := otpHandler.NewEmailOTPHandler(emailOTPSvc)

	// Inngest credentials per app (a separate Inngest account for each app), stored encrypted in the DB.
	inngestConfigSvc := inngestConfigService.New(inngestConfigRepository.NewConfigRepository(db))
	inngestConfigH := inngestConfigHandler.New(inngestConfigSvc)

	// Truecaller login: a second way to verify a phone number, beside OTP. Client ids are per app, stored in the DB.
	truecallerH := truecallerHandler.New(truecallerService.New(
		truecallerRepository.NewConfigRepository(db), truecaller.New(), env,
	))

	// Initialize DailyStory dependencies
	imageTemplateRepo := dailystoryRepository.NewImageTemplateRepository(db)
	imageTemplateSvc := dailystoryService.NewImageTemplateService(imageTemplateRepo)
	imageTemplateH := dailystoryHandler.NewImageTemplateHandler(imageTemplateSvc, r2ClientFactory)

	// Initialize DailyStory Profile Picture handler
	profilePictureH := dailystoryHandler.NewProfilePictureHandler(r2ClientFactory)

	// Initialize DailyStory Image Poster dependencies
	imagePosterRepo := dailystoryRepository.NewImagePosterRepository(db)
	imagePosterSvc := dailystoryService.NewImagePosterService(imagePosterRepo, imageTemplateRepo, userRepo)
	imagePosterH := dailystoryHandler.NewImagePosterHandler(imagePosterSvc, r2ClientFactory)

	// Initialize News dependencies (within DailyStory)
	newsRepo := dailystoryRepository.NewNewsRepository(db)
	newsSvc := dailystoryService.NewNewsService(newsRepo)
	newsH := dailystoryHandler.NewNewsHandler(newsSvc)

	// Initialize News Poster dependencies (within DailyStory)
	newsPosterRepo := dailystoryRepository.NewNewsPosterRepository(db)
	newsPosterSvc := dailystoryService.NewNewsPosterService(newsPosterRepo)

	// Used by the DailyStory status endpoints (old apps still on the old Razorpay stack); add new recurring payment gateways here.
	autopayRepo := autopayRepository.New(db)
	subscriptionStatusChecker := subscriptionstatus.NewChecker(
		subscriptionstatus.Gateway{Name: "razorpay", Repo: recurringPaymentRepo},
		subscriptionstatus.Gateway{Name: "autopay", Repo: autopayRepo}, // the unified system (all gateways)
	)

	// Unified autopay system (N gateways behind one API). A user may hold several mandates; creating another is not blocked.
	autopay := autopayBootstrap.NewWithRepo(db, autopayRepo, getEnv("GO_ENV", "local"))
	autopayH := autopayHandler.New(autopay.Service)
	autopayConfigH := autopayHandler.NewConfigHandler(autopay.Configs)

	newsPosterH := dailystoryHandler.NewNewsPosterHandler(newsPosterSvc, subscriptionStatusChecker, r2ClientFactory)

	// Initialize Combined Subscription Status handler (dailystory)
	dailystoryH := dailystoryHandler.NewDailystoryHandler(subscriptionRepo, subscriptionStatusChecker, metaEventSvc)

	// Initialize Sanskaar dependencies
	// All Sanskaar resources share a single public R2 bucket (separated by key prefix, not by
	// bucket — see internal/apps/sanskaar/handler/upload_url.go), so they share one public URL
	// base and bucket name; services also use the bucket + r2ClientFactory to delete old
	// audio/thumbnail/media files from R2 when an update replaces them.
	sanskaarPublicURLBase := getEnv("R2_SANSKAAR_PUBLIC_URL", "")
	sanskaarBucketName := getEnv("R2_SANSKAAR_BUCKET_NAME", "")

	devotionalMusicRepo := sanskaarRepository.NewDevotionalMusicRepository(db)
	devotionalMusicSvc := sanskaarService.NewDevotionalMusicService(devotionalMusicRepo, sanskaarPublicURLBase, sanskaarBucketName, r2ClientFactory)
	devotionalMusicH := sanskaarHandler.NewDevotionalMusicHandler(devotionalMusicSvc, r2ClientFactory)

	toneRepo := sanskaarRepository.NewToneRepository(db)
	toneSvc := sanskaarService.NewToneService(toneRepo, sanskaarPublicURLBase, sanskaarBucketName, r2ClientFactory)
	toneH := sanskaarHandler.NewToneHandler(toneSvc, r2ClientFactory)

	wallpaperRepo := sanskaarRepository.NewWallpaperRepository(db)
	wallpaperSvc := sanskaarService.NewWallpaperService(wallpaperRepo, sanskaarPublicURLBase, sanskaarBucketName, r2ClientFactory)
	wallpaperH := sanskaarHandler.NewWallpaperHandler(wallpaperSvc, r2ClientFactory)

	statusRepo := sanskaarRepository.NewStatusRepository(db)
	statusSvc := sanskaarService.NewStatusService(statusRepo, sanskaarPublicURLBase, sanskaarBucketName, r2ClientFactory)
	statusH := sanskaarHandler.NewStatusHandler(statusSvc, r2ClientFactory)

	statusPictureH := sanskaarHandler.NewStatusPictureHandler(r2ClientFactory, sanskaarPublicURLBase)

	// Hindu calendar events: static data embedded in the binary (no DB), validated at startup.
	hinduEventSvc := sanskaarService.NewHinduEventService(hinducalendar.MustLoad(), sanskaarPublicURLBase, time.Now)
	hinduEventH := sanskaarHandler.NewHinduEventHandler(hinduEventSvc)

	// Sanskaar is new, so its status considers only the unified autopay system, never the old Razorpay tables.
	sanskaarStatusChecker := subscriptionstatus.NewChecker(
		subscriptionstatus.Gateway{Name: "autopay", Repo: autopayRepo},
	)
	sanskaarUserStatusH := sanskaarHandler.NewUserStatusHandler(sanskaarStatusChecker, metaEventSvc)

	// Setup Gin router
	ginMode := getEnv("GIN_MODE", "release")
	gin.SetMode(ginMode)

	router := gin.Default()

	// Add Sentry middleware
	if sentryDsn != "" {
		router.Use(sentrygin.New(sentrygin.Options{
			Repanic: true,
		}))
	}

	// Health check endpoint (before CORS middleware to allow access from any client)
	router.GET("/health", func(c *gin.Context) {
		c.JSON(200, gin.H{
			"status":  "ok",
			"message": "Server is running",
		})
	})

	// Sentry test endpoint - triggers a 500 error to verify Sentry capture
	router.GET("/test-sentry", func(c *gin.Context) {
		commonResponse.Error(c, 500, fmt.Errorf("test sentry error: %s", c.Query("message")), "intentional test error for sentry")
	})

	// Razorpay config creation endpoint (before CORS middleware for admin access)
	router.POST("/api/v1/razorpay-configs", configH.CreateRazorpayConfig)

	// Payment gateway config creation endpoint for the unified autopay system (before CORS middleware for admin access)
	router.POST("/api/v1/payment-gateway-configs", autopayConfigH.Create)

	// PostHog config creation endpoint (before CORS middleware for admin access)
	router.POST("/api/v1/posthog-configs", posthogConfigH.CreatePostHogConfig)

	// Truecaller config creation endpoint (before CORS middleware for admin access)
	router.POST("/api/v1/truecaller-configs", truecallerH.CreateConfig)

	// Inngest config creation endpoint (before CORS middleware for admin access)
	router.POST("/api/v1/inngest-configs", inngestConfigH.CreateConfig)

	// Inngest function handlers — server-to-server, no CORS needed. One route per app, /api/inngest/<app>, each with its
	// own Inngest account: the credentials are the app's row in inngest_configs, read on the first request (503 until the
	// row exists), so there is no INNGEST_* env var.
	pushClient := notification.NewExpoPushClient()
	waClient := notification.NewWhatsAppClient(
		getEnv("WHATSAPP_ACCESS_TOKEN", ""),
		getEnv("WHATSAPP_PHONE_NUMBER_ID", ""),
	)
	inngestServer := inngestConfigHandler.NewServer(inngestConfigSvc, env)
	router.Any("/api/inngest/dailystory", inngestServer.Handler(inngestConfigHandler.App{
		Name: constants.AppNameDailyStory,
		Register: func(client inngestgo.Client) error {
			return dailystoryInngest.RegisterFunctions(client, pushClient, waClient)
		},
	}))
	router.Any("/api/inngest/sanskaar", inngestServer.Handler(inngestConfigHandler.App{
		Name: constants.AppNameSanskaar,
		Register: func(client inngestgo.Client) error {
			return sanskaarInngest.RegisterFunctions(client, pushClient)
		},
	}))

	// Setup CORS middleware
	router.Use(middleware.SetupCORS(env))

	// API v1 routes
	v1 := router.Group("/api/v1")
	{
		// Register Razorpay Config management routes
		configHandler.RegisterRazorpayConfigRoutes(v1, configH)

		// Register R2 Config management routes
		r2ConfigHandler.RegisterR2ConfigRoutes(v1, r2ConfigH)

		// Register PostHog Config management routes
		posthogConfigHandler.RegisterPostHogConfigRoutes(v1, posthogConfigH)

		// Register Razorpay subscription routes
		razorpayHandler.RegisterSubscriptionRoutes(v1, subscriptionHandler)

		// Register Recurring Payment routes
		recurringPaymentHandler.RegisterRecurringPaymentRoutes(v1, recurringPaymentH)

		// Register unified Autopay routes (incl. /autopay/webhooks/:config_id) and config management
		autopayHandler.RegisterRoutes(v1, autopayH)
		autopayHandler.RegisterConfigRoutes(v1, autopayConfigH)

		// Register Referral routes
		referralHandler.RegisterReferralRoutes(v1, referralH)

		// Register User management routes
		userHandler.RegisterUserRoutes(v1, userH)

		// Register OTP routes
		otpHandler.RegisterOTPRoutes(v1, phoneOTPH, emailOTPH)

		// Register Truecaller verification routes
		truecallerHandler.RegisterRoutes(v1, truecallerH)

		// Register DailyStory routes
		dailystoryHandler.RegisterImageTemplateRoutes(v1, imageTemplateH)
		dailystoryHandler.RegisterProfilePictureRoutes(v1, profilePictureH)
		dailystoryHandler.RegisterImagePosterRoutes(v1, imagePosterH)

		// Register News routes (within DailyStory)
		dailystoryHandler.RegisterNewsRoutes(v1, newsH, newsPosterH)

		// Register Combined Subscription Status routes (dailystory)
		dailystoryHandler.SetupDailystoryRouter(v1, dailystoryH)

		// Register Meta Event routes
		metaEventHandler.RegisterMetaEventRoutes(v1, metaEventH)

		// Register Sanskaar routes
		sanskaarHandler.RegisterSanskaarRoutes(v1, devotionalMusicH, toneH, wallpaperH, statusH, statusPictureH, sanskaarUserStatusH, hinduEventH)

		// Future apps can register their routes here
		// Example: handler.RegisterUserRoutes(v1, userHandler)
	}

	// Start server
	port := getEnv("PORT", "8082")
	log.Printf("Server starting on port %s", port)
	if err := router.Run(":" + port); err != nil {
		log.Fatalf("Failed to start server: %v", err)
	}
}

// getEnv retrieves environment variable or returns default value
func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}
