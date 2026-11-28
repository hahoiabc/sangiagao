package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/gin-contrib/gzip"
	"github.com/gin-gonic/gin"
	"github.com/sangiagao/rice-marketplace/internal/apple"
	"github.com/sangiagao/rice-marketplace/internal/config"
	"github.com/sangiagao/rice-marketplace/internal/database"
	googleiap "github.com/sangiagao/rice-marketplace/internal/google"
	"github.com/sangiagao/rice-marketplace/internal/handler"
	"github.com/sangiagao/rice-marketplace/internal/middleware"
	"github.com/sangiagao/rice-marketplace/internal/repository"
	"github.com/sangiagao/rice-marketplace/internal/service"
	"github.com/sangiagao/rice-marketplace/internal/ws"
	"github.com/sangiagao/rice-marketplace/pkg/cache"
	phonecrypto "github.com/sangiagao/rice-marketplace/pkg/crypto"
	"github.com/sangiagao/rice-marketplace/pkg/firebase"
	jwtpkg "github.com/sangiagao/rice-marketplace/pkg/jwt"
	"github.com/sangiagao/rice-marketplace/pkg/sms"
	"github.com/sangiagao/rice-marketplace/pkg/storage"
	"github.com/sangiagao/rice-marketplace/pkg/workerpool"
)

func main() {
	// Setup structured logging
	logHandler := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	})
	slog.SetDefault(slog.New(logHandler))

	cfg := config.Load()
	if err := cfg.Validate(); err != nil {
		slog.Error("Config validation failed", "error", err)
		os.Exit(1)
	}

	// --- Database connections ---
	pgPool, err := database.NewPostgresPool(cfg.DBDSN())
	if err != nil {
		slog.Error("PostgreSQL connection failed", "error", err)
		os.Exit(1)
	}
	defer pgPool.Close()
	slog.Info("PostgreSQL connected")

	// Run pending database migrations
	if err := database.RunMigrations(pgPool, database.MigrationFS, database.MigrationDir); err != nil {
		slog.Error("Database migration failed", "error", err)
		os.Exit(1)
	}

	// Redis — used for caching + token blacklist/revocation.
	// BUG #14: ở production Redis là BẮT BUỘC (logout/blacklist phụ thuộc Redis;
	// thiếu Redis = logout giả). Dev vẫn cho phép thiếu Redis (non-fatal).
	redisClient, err := database.NewRedisClient(cfg.RedisURL)
	if err != nil {
		if cfg.AppEnv == "production" {
			slog.Error("Redis connection failed (REQUIRED in production for token revocation)", "error", err)
			os.Exit(1)
		}
		slog.Warn("Redis connection failed (non-fatal in dev)", "error", err)
	} else {
		slog.Info("Redis connected")
	}

	// --- MinIO Storage ---
	var storageClient storage.Client
	minioCfg := storage.MinIOConfig{
		Endpoint:   cfg.MinIOEndpoint,
		AccessKey:  cfg.MinIOAccessKey,
		SecretKey:  cfg.MinIOSecretKey,
		BucketName: cfg.MinIOBucket,
		UseSSL:     cfg.MinIOUseSSL,
		PublicURL:  cfg.MinIOPublicURL,
	}
	minioClient, minioErr := storage.NewMinIOClient(minioCfg)
	if minioErr != nil {
		slog.Warn("MinIO connection failed (non-fatal)", "error", minioErr)
	} else {
		if err := minioClient.EnsureBucket(context.Background()); err != nil {
			slog.Warn("MinIO bucket creation failed", "error", err)
		} else {
			slog.Info("MinIO connected, bucket ready")
		}
		storageClient = minioClient
	}

	// Lệnh bảo trì 1 lần: nắn lại hướng (EXIF) cho ảnh cũ đã lưu. Chạy:
	//   ./api reorient
	if len(os.Args) > 1 && os.Args[1] == "reorient" {
		if storageClient == nil {
			slog.Error("reorient: storage chưa sẵn sàng")
			os.Exit(1)
		}
		runReorient(context.Background(), pgPool, storageClient, cfg.MinIOPublicURL)
		return
	}

	// --- Cache layer ---
	var appCache cache.Cache
	if redisClient != nil {
		appCache = cache.NewRedisCache(redisClient)
		slog.Info("Cache layer enabled (Redis)")
	}

	// --- Packages ---
	jwtManager := jwtpkg.NewManager(cfg.JWTSecret, cfg.JWTExpiry, cfg.RefreshTokenExpiry)

	phoneCrypto, err := phonecrypto.New(cfg.PhoneEncryptKey)
	if err != nil {
		slog.Error("Phone encryption key invalid", "error", err)
		os.Exit(1)
	}
	slog.Info("Phone encryption initialized")

	var smsSender sms.Sender
	var zaloSenderRef *sms.ZaloZNSSender // for admin ZNS management
	switch cfg.SMSProvider {
	case "zalo":
		zaloSenderRef = sms.NewZaloZNSSender(cfg.ZaloAppID, cfg.ZaloAppSecret, cfg.ZaloZNSTemplateID, cfg.ZaloRefreshToken)
		if appCache != nil {
			zaloSenderRef.SetCache(appCache)
		}
		smsSender = zaloSenderRef
		slog.Info("SMS provider: Zalo ZNS")
	case "zalo+mock":
		zaloSenderRef = sms.NewZaloZNSSender(cfg.ZaloAppID, cfg.ZaloAppSecret, cfg.ZaloZNSTemplateID, cfg.ZaloRefreshToken)
		if appCache != nil {
			zaloSenderRef.SetCache(appCache)
		}
		smsSender = sms.NewFallbackSender(zaloSenderRef, sms.NewMockSender())
		slog.Info("SMS provider: Zalo ZNS + Mock fallback")
	default:
		smsSender = sms.NewMockSender()
		slog.Info("SMS provider: Mock")
	}

	// --- Worker Pool (bounded async tasks: push notifications, etc.) ---
	pushPool := workerpool.New(50, 10000)
	defer pushPool.Stop()

	// --- Repositories ---
	userRepo := repository.NewUserRepo(pgPool, phoneCrypto)
	otpRepo := repository.NewOTPRepo(pgPool, phoneCrypto)
	subRepo := repository.NewSubscriptionRepo(pgPool)
	listingRepo := repository.NewListingRepo(pgPool)
	ratingRepo := repository.NewRatingRepo(pgPool)
	reportRepo := repository.NewReportRepo(pgPool)
	notifRepo := repository.NewNotificationRepo(pgPool)
	convRepo := repository.NewConversationRepo(pgPool)
	sponsorRepo := repository.NewSponsorRepo(pgPool)
	feedbackRepo := repository.NewFeedbackRepo(pgPool)
	inboxRepo := repository.NewInboxRepo(pgPool)
	catalogRepo := repository.NewCatalogRepo(pgPool)
	planRepo := repository.NewPlanRepo(pgPool)
	permissionRepo := repository.NewPermissionRepo(pgPool)
	auditRepo := repository.NewAuditRepo(pgPool)
	spamRepo := repository.NewSpamRepo(pgPool)
	siteSettingsRepo := repository.NewSiteSettingsRepo(pgPool)
	paymentRepo := repository.NewPaymentRepo(pgPool)

	// --- Services ---
	spamService := service.NewSpamService(spamRepo)
	authService := service.NewAuthService(userRepo, otpRepo, subRepo, jwtManager, smsSender)
	authService.SetPool(pushPool)
	userService := service.NewUserService(userRepo, subRepo)
	userService.SetMediaBaseURL(cfg.MinIOPublicURL) // BUG #20: validate avatar URL
	listingService := service.NewListingService(listingRepo, sponsorRepo, userRepo, catalogRepo)
	listingService.SetMediaBaseURL(cfg.MinIOPublicURL) // BUG #20: validate listing image URL
	if appCache != nil {
		listingService.SetCache(appCache)
	}
	subService := service.NewSubscriptionService(subRepo, planRepo)
	subService.SetCache(appCache) // invalidate sub-expiry middleware cache on activate/extend
	paymentService := service.NewPaymentService(paymentRepo, subService)

	// Affiliate / commission engine (referral system)
	affiliateRepo := repository.NewAffiliateRepo(pgPool)
	commissionEngine := service.NewCommissionEngine(pgPool, affiliateRepo)
	referralService := service.NewReferralService(pgPool, affiliateRepo)
	paymentService.AttachCommissionEngine(commissionEngine)
	referralHandler := handler.NewReferralHandler(referralService)
	adminReferralHandler := handler.NewAdminReferralHandler(affiliateRepo)
	adminReferralHandler.SetReferralService(referralService)
	// Permission service wired after construction (declared later in init flow);
	// the setter accepts a small interface to avoid an import cycle.
	ratingService := service.NewRatingService(ratingRepo)
	reportService := service.NewReportService(reportRepo)
	pushSender := firebase.NewFCMSender(cfg.FirebaseCredPath)
	// Auto-delete expired FCM tokens (404 response) from DB
	if fcmSender, ok := pushSender.(*firebase.FCMSender); ok {
		fcmSender.OnInvalidToken = func(deviceToken string) {
			if err := notifRepo.DeleteToken(context.Background(), deviceToken); err != nil {
				slog.Warn("Failed to delete invalid FCM token", "error", err)
			}
		}
	}
	notifService := service.NewNotificationService(notifRepo, pushSender)
	notifService.SetPool(pushPool)
	subService.SetNotifier(notifService)
	subService.SetOnExpiry(func(ctx context.Context) {
		listingService.InvalidateMarketplaceCache(ctx)
	})
	adminService := service.NewAdminService(userRepo, listingRepo, subRepo)
	chatService := service.NewChatService(convRepo, userRepo)
	if appCache != nil {
		chatService.SetCache(appCache)
	}
	sponsorService := service.NewSponsorService(sponsorRepo)
	feedbackService := service.NewFeedbackService(feedbackRepo)
	inboxService := service.NewInboxService(inboxRepo, notifService)
	inboxService.SetPool(pushPool)
	catalogService := service.NewCatalogService(catalogRepo)
	permissionService := service.NewPermissionService(permissionRepo, appCache)
	adminReferralHandler.SetPermissionChecker(permissionService)
	siteSettingsService := service.NewSiteSettingsService(siteSettingsRepo)
	if appCache != nil {
		siteSettingsService.SetCache(appCache)
	}
	// Tiêm "số ngày hiển thị tin": repo dùng để LỌC, service dùng để GẮN vào khóa
	// cache (đổi số ngày trong admin ăn ngay, khỏi chờ TTL 5 phút).
	listingRepo.SetDisplayDaysFn(siteSettingsService.GetListingDisplayDays)
	listingService.SetDisplayDaysFn(siteSettingsService.GetListingDisplayDays)

	var uploadService *service.UploadService
	if storageClient != nil {
		uploadService = service.NewUploadService(storageClient)
	}

	// --- WebSocket Hub ---
	wsHub := ws.NewHub()

	// --- Handlers ---
	authHandler := handler.NewAuthHandler(authService, spamService, cfg.CookieDomain, cfg.CookieSecure)
	if appCache != nil {
		authHandler.SetCache(appCache)
	}
	authHandler.SetReferralService(referralService)
	userHandler := handler.NewUserHandler(userService, authService)
	if appCache != nil {
		userHandler.SetCache(appCache) // BUG #12: thu hồi token khi đổi mật khẩu
	}
	listingHandler := handler.NewListingHandler(listingService)
	catalogHandler := handler.NewCatalogHandler(catalogService)
	marketplaceHandler := handler.NewMarketplaceHandler(listingService, catalogService)
	subHandler := handler.NewSubscriptionHandler(subService, adminService)

	// User Block (Apple Guideline 1.2 UGC)
	userBlockService := service.NewUserBlockService(pgPool)
	userBlockHandler := handler.NewUserBlockHandler(userBlockService)

	// Apple In-App Purchase (optional — only wire if env vars set)
	var appleIAPHandler *handler.AppleIAPHandler
	if appleCfg, err := apple.LoadConfig(); err != nil {
		slog.Info("apple_iap disabled", "reason", err.Error())
	} else {
		appleClient := apple.NewClient(appleCfg)
		appleIAPService := service.NewAppleIAPService(pgPool, appleClient, appleCfg.BundleID)
		appleIAPService.AttachCommissionEngine(commissionEngine)
		appleIAPHandler = handler.NewAppleIAPHandler(appleIAPService)
		slog.Info("apple_iap enabled", "bundle", appleCfg.BundleID, "env", appleCfg.Env)
	}

	// Google Play In-App Billing (optional — only wire if env vars set)
	var googleIAPHandler *handler.GoogleIAPHandler
	if googleCfg, err := googleiap.LoadConfig(); err != nil {
		slog.Info("google_iap disabled", "reason", err.Error())
	} else {
		googleClient, gerr := googleiap.NewClient(googleCfg)
		if gerr != nil {
			slog.Warn("google_iap init failed", "err", gerr)
		} else {
			googleIAPService := service.NewGoogleIAPService(pgPool, googleClient, googleCfg.PackageName)
			googleIAPService.AttachCommissionEngine(commissionEngine)
			googleIAPHandler = handler.NewGoogleIAPHandler(googleIAPService)
			slog.Info("google_iap enabled", "package", googleCfg.PackageName)
		}
	}
	ratingHandler := handler.NewRatingHandler(ratingService)
	reportHandler := handler.NewReportHandler(reportService, notifService, listingService, adminService)
	notifHandler := handler.NewNotificationHandler(notifService)
	adminHandler := handler.NewAdminHandler(adminService, auditRepo)
	adminHandler.SetReferralService(referralService)
	if appCache != nil {
		adminHandler.SetCache(appCache) // BUG #13: thu hồi token khi khóa tài khoản
	}
	convHandler := handler.NewConversationHandler(chatService, notifService)
	convHandler.SetPool(pushPool)
	sponsorHandler := handler.NewSponsorHandler(sponsorService)
	permissionHandler := handler.NewPermissionHandler(permissionService)
	feedbackHandler := handler.NewFeedbackHandler(feedbackService, notifService)
	inboxHandler := handler.NewInboxHandler(inboxService)
	systemHandler := handler.NewSystemHandler(appCache)
	znsHandler := handler.NewZNSHandler(zaloSenderRef)
	siteSettingsHandler := handler.NewSiteSettingsHandler(siteSettingsService)
	wsHandler := handler.NewWSHandler(wsHub, jwtManager, chatService, cfg.CORSOrigins)
	var uploadHandler *handler.UploadHandler
	if uploadService != nil {
		uploadHandler = handler.NewUploadHandler(uploadService)
		uploadHandler.SetPool(pushPool)
	}
	paymentHandler := handler.NewPaymentHandler(paymentService, subService, cfg.SepayAPIKey)

	// --- Subscription expiry cron (every hour) ---
	go func() {
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		// Run once on startup
		subService.RunExpiryCron(context.Background())
		paymentService.ExpireOverdueOrders(context.Background())
		for range ticker.C {
			subService.RunExpiryCron(context.Background())
			paymentService.ExpireOverdueOrders(context.Background())
		}
	}()

	// --- Commission payable promotion cron (every hour) ---
	// Moves pending → payable when payable_after has passed (T+45 days default).
	go func() {
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		// Run once on startup so a fresh deploy catches up immediately
		if n, err := affiliateRepo.PromotePayableRecords(context.Background()); err != nil {
			slog.Warn("commission: promote payable failed", "err", err)
		} else if n > 0 {
			slog.Info("commission: promoted records to payable", "count", n)
		}
		for range ticker.C {
			if n, err := affiliateRepo.PromotePayableRecords(context.Background()); err != nil {
				slog.Warn("commission: promote payable failed", "err", err)
			} else if n > 0 {
				slog.Info("commission: promoted records to payable", "count", n)
			}
		}
	}()

	// --- Spam protection cleanup cron (daily, remove records > 30 days) ---
	go func() {
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			cutoff := time.Now().AddDate(0, 0, -30)
			if n, err := spamRepo.Cleanup(context.Background(), cutoff); err == nil && n > 0 {
				slog.Info("Cleaned up old auth_attempts", "deleted", n)
			}
		}
	}()

	// --- Inbox cleanup cron (daily, remove messages > 90 days) ---
	go func() {
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			cutoff := time.Now().AddDate(0, 0, -90)
			if n, err := inboxRepo.CleanupOld(context.Background(), cutoff); err == nil && n > 0 {
				slog.Info("Cleaned up old inbox messages", "deleted", n)
			}
		}
	}()

	// --- Rate Limiter ---
	globalLimiter := middleware.NewRateLimiterStore(cfg.RateLimitRPS, cfg.RateLimitBurst)
	authLimiter := middleware.NewRateLimiterStore(3, 5) // Stricter for auth

	// --- Router ---
	if cfg.AppEnv == "production" {
		gin.SetMode(gin.ReleaseMode)
	}

	r := gin.Default()
	r.Use(middleware.RequestID())
	r.Use(gzip.Gzip(gzip.DefaultCompression))
	r.Use(middleware.SecurityHeaders())
	r.Use(middleware.CORS(cfg.CORSOrigins))
	r.Use(middleware.RateLimit(globalLimiter))
	r.Use(middleware.Timeout(cfg.RequestTimeout))

	r.GET("/health", func(c *gin.Context) {
		status := "ok"
		httpStatus := http.StatusOK
		checks := gin.H{}

		// DB ping
		if err := pgPool.Ping(c.Request.Context()); err != nil {
			status = "degraded"
			httpStatus = http.StatusServiceUnavailable
			checks["postgres"] = "down"
		} else {
			checks["postgres"] = "up"
		}

		// Redis ping
		if redisClient != nil {
			if err := redisClient.Ping(c.Request.Context()).Err(); err != nil {
				checks["redis"] = "down"
				if status == "ok" {
					status = "degraded"
				}
			} else {
				checks["redis"] = "up"
			}
		}

		c.JSON(httpStatus, gin.H{
			"status":  status,
			"service": "rice-marketplace-api",
			"checks":  checks,
		})
	})

	v1 := r.Group("/api/v1")
	{
		// Auth (public — stricter rate limit)
		auth := v1.Group("/auth")
		auth.Use(middleware.RateLimit(authLimiter))
		{
			auth.POST("/send-otp", authHandler.SendOTP)
			auth.POST("/verify-otp", authHandler.VerifyOTP)
			auth.POST("/refresh", authHandler.Refresh)
			auth.POST("/register", authHandler.Register)
			auth.POST("/complete-register", authHandler.CompleteRegister)
			auth.POST("/login", authHandler.LoginPassword)
			auth.POST("/reset-password", authHandler.ResetPassword)
			auth.POST("/logout", authHandler.Logout)
		}

		// Guest permissions (public)
		v1.GET("/permissions/guest", permissionHandler.GetGuestPermissions)

		// Site settings (public)
		v1.GET("/site-settings/slogan", siteSettingsHandler.GetSlogan)
		v1.GET("/site-settings/slogan-color", siteSettingsHandler.GetSloganColor)
		v1.GET("/site-settings/guide-video", siteSettingsHandler.GetGuideVideo)
		v1.GET("/site-settings/about-page", siteSettingsHandler.GetAboutPage)
		v1.GET("/site-settings/listing-display-days", siteSettingsHandler.GetListingDisplayDays)

		// SEO landing pages data (public, cached) — powers static blog
		// pages at sangiagao.vn/bang-gia-gao/...
		seoHandler := handler.NewSEOHandler(pgPool, listingRepo)
		v1.GET("/seo/price-board", seoHandler.GetPriceBoard)
		v1.GET("/seo/listings", seoHandler.GetListingsByProvinceAndRiceType)

		// Affiliate referral — public resolve, protected stats
		v1.GET("/referral/resolve/:code", referralHandler.Resolve)

		// SePay webhook (public — verified by API key in handler)
		v1.POST("/webhooks/sepay", paymentHandler.SepayWebhook)

		// Apple App Store Server Notifications V2 (public — JWS verified in handler)
		if appleIAPHandler != nil {
			v1.POST("/webhooks/apple/notifications", appleIAPHandler.Webhook)
		}
		if googleIAPHandler != nil {
			// Google Pub/Sub HTTP push endpoint. Public — Google authenticates
			// via OIDC token; we accept all POSTs and trust Pub/Sub.
			v1.POST("/webhooks/google/notifications", googleIAPHandler.Webhook)
		}

		// User (public — permission-controlled)
		v1.GET("/users/:id/profile", middleware.OptionalJWTAuth(jwtManager), middleware.RequirePermission(permissionService, "marketplace.seller_profile"), userHandler.GetProfile)
		v1.GET("/users/:id/ratings", middleware.OptionalJWTAuth(jwtManager), middleware.RequirePermission(permissionService, "marketplace.seller_profile"), ratingHandler.ListBySeller)
		v1.GET("/users/:id/rating-summary", middleware.OptionalJWTAuth(jwtManager), middleware.RequirePermission(permissionService, "marketplace.seller_profile"), ratingHandler.GetSummary)

		// Protected routes
		protected := v1.Group("")
		protected.Use(middleware.JWTAuth(jwtManager, appCache))
		protected.Use(middleware.CSRFProtection())
		protected.Use(middleware.TrackOnline(appCache))
		{
			// Upload (MinIO) — 50 uploads/hour/user
			if uploadHandler != nil {
				uploadLimit := middleware.UserRateLimit(appCache, "ratelimit:upload", 50, 1*time.Hour)
				protected.POST("/upload/image", uploadLimit, uploadHandler.UploadImage)
				protected.POST("/upload/audio", uploadLimit, uploadHandler.UploadAudio)
				protected.GET("/upload/presign", uploadLimit, uploadHandler.GetPresignedPutURL)
				protected.POST("/upload/confirm", uploadLimit, uploadHandler.ConfirmPresignedUpload) // BUG #6: rate-limit
			}

			// Payments
			protected.POST("/payments/create", paymentHandler.CreateOrder)
			protected.GET("/payments/:id/status", paymentHandler.GetStatus)

			// User
			protected.GET("/users/me", userHandler.GetMe)
			protected.PUT("/users/me", userHandler.UpdateMe)
			protected.POST("/users/me/avatar", userHandler.UploadAvatar)
			protected.POST("/users/me/password", userHandler.ChangePassword)
			protected.POST("/users/me/phone", userHandler.ChangePhone)
			protected.DELETE("/users/me", userHandler.DeleteAccount)

			// Permissions (for current user)
			protected.GET("/permissions/me", permissionHandler.GetMyPermissions)

			// Listing routes
			// requireSub — gate user-action routes (tạo/sửa/bump/upload ảnh tin)
			// theo subscription active. Read-only routes (GET /my, GET /:id)
			// KHÔNG bị gate để user hết hạn vẫn xem được tin của mình.
			// Cache trong Redis 5 phút để giảm DB load (đặc biệt cho chat —
			// gửi tin nhắn nhiều).
			requireSub := middleware.RequireActiveSubscription(userRepo, appCache)

			listings := protected.Group("/listings")
			{
				listings.POST("", requireSub, middleware.RequirePermission(permissionService, "listings.create"), listingHandler.Create)
				listings.POST("/batch", requireSub, middleware.RequirePermission(permissionService, "listings.create"), listingHandler.BatchCreate)
				listings.GET("/my", listingHandler.ListMy)
				listings.GET("/:id", listingHandler.Get)
				listings.PUT("/:id", requireSub, middleware.RequirePermission(permissionService, "listings.edit_own"), listingHandler.Update)
				listings.DELETE("/:id", listingHandler.Delete)
				listings.POST("/batch-delete", listingHandler.BatchDeleteOwn)
				// "Làm mới tin đăng" — cooldown 5h54m, lifetime cap 240 lần/tin.
				listings.POST("/:id/bump", requireSub, middleware.RequirePermission(permissionService, "listings.edit_own"), listingHandler.Bump)
				listings.POST("/:id/images", requireSub, middleware.RequirePermission(permissionService, "listings.edit_own"), listingHandler.AddImage)
				listings.DELETE("/:id/images", middleware.RequirePermission(permissionService, "listings.edit_own"), listingHandler.RemoveImage)
			}

			// Conversations
			conversations := protected.Group("/conversations")
			conversations.Use(middleware.RequirePermission(permissionService, "chat.send"))
			{
				conversations.GET("", convHandler.List)
				conversations.GET("/unread-total", convHandler.UnreadTotal)
				conversations.GET("/search-user", convHandler.SearchByPhone)
				conversations.POST("", requireSub, middleware.UserRateLimit(appCache, "ratelimit:conv", 20, 24*time.Hour), convHandler.Create)
				conversations.DELETE("/:id", convHandler.DeleteConversation)
				conversations.PUT("/:id/read", convHandler.MarkRead)
				conversations.GET("/:id/messages", convHandler.GetMessages)
				conversations.POST("/:id/messages", requireSub, middleware.UserRateLimit(appCache, "ratelimit:msg", 30, 1*time.Minute), convHandler.SendMessage)
				conversations.DELETE("/:id/messages/:msgId", convHandler.DeleteMessage)
				conversations.PUT("/:id/messages/:msgId/recall", convHandler.RecallMessage)
				conversations.POST("/:id/messages/batch-delete", convHandler.BatchDeleteMessages)
				conversations.POST("/:id/messages/batch-recall", convHandler.BatchRecallMessages)
				conversations.PUT("/:id/messages/:msgId/reaction", convHandler.ToggleReaction)

			}

			// Subscription
			protected.GET("/subscription/status", subHandler.GetStatus)
			protected.GET("/subscription/plans", subHandler.GetPlans)
			protected.GET("/subscription/history", subHandler.GetMyHistory)
			if appleIAPHandler != nil {
				protected.POST("/subscription/iap/verify", appleIAPHandler.Verify)
			}
			if googleIAPHandler != nil {
				protected.POST("/subscription/iap/google/verify", googleIAPHandler.Verify)
			}

			// User block (Apple Guideline 1.2 UGC)
			protected.POST("/me/blocks", userBlockHandler.Block)
			protected.DELETE("/me/blocks/:blocked_id", userBlockHandler.Unblock)
			protected.GET("/me/blocks", userBlockHandler.List)

			// Affiliate referral
			protected.GET("/me/referral", referralHandler.GetMyReferral)
			protected.GET("/me/referral/history", referralHandler.GetMyHistory)
			protected.GET("/me/referees", referralHandler.GetMyReferees)
			protected.GET("/me/payouts", referralHandler.GetMyPayouts)
			protected.POST("/me/become-affiliate", referralHandler.BecomeAffiliate)
			protected.GET("/me/bank-info", referralHandler.GetBankInfo)
			protected.PUT("/me/bank-info", referralHandler.UpsertBankInfo)
			protected.GET("/me/aff-terms", referralHandler.GetTerms)
			protected.POST("/me/aff-terms/accept", referralHandler.AcceptTerms)

			// Notifications
			notifications := protected.Group("/notifications")
			{
				notifications.POST("/register-device", notifHandler.RegisterDevice)
				notifications.GET("", notifHandler.List)
				notifications.PUT("/:id/read", notifHandler.MarkRead)
			}

			// System Inbox
			inboxGroup := protected.Group("/inbox")
			{
				inboxGroup.GET("", inboxHandler.List)
				inboxGroup.GET("/unread-count", inboxHandler.UnreadCount)
				inboxGroup.GET("/:id", inboxHandler.GetByID)
				inboxGroup.PUT("/:id/read", inboxHandler.MarkRead)
			}

			// Rating
			protected.POST("/ratings", middleware.RequirePermission(permissionService, "ratings.create"), middleware.UserRateLimit(appCache, "ratelimit:rating", 20, 24*time.Hour), ratingHandler.Create) // BUG #18

			// Report
			protected.POST("/reports", middleware.RequirePermission(permissionService, "reports.create"), middleware.UserRateLimit(appCache, "ratelimit:report", 10, 24*time.Hour), reportHandler.Create) // BUG #18

			// Feedback
			protected.POST("/feedbacks", middleware.RequirePermission(permissionService, "feedback.create"), feedbackHandler.Create)
			protected.GET("/feedbacks/my", feedbackHandler.ListMy)

			// Admin (admin + editor can access)
			admin := protected.Group("/admin")
			admin.Use(middleware.RequireRole("owner", "admin", "editor"))
			{
				// Dashboard — admin + editor
				admin.GET("/dashboard/stats", middleware.RequirePermission(permissionService, "dashboard.view"), adminHandler.GetDashboardStats)
				admin.GET("/dashboard/charts", middleware.RequirePermission(permissionService, "dashboard.charts"), adminHandler.GetDashboardCharts)

				// Payments — admin + editor
				admin.GET("/payments", middleware.RequirePermission(permissionService, "payments.view"), paymentHandler.AdminListOrders) // BUG #5

				// Listings — admin + editor
				admin.DELETE("/listings/:id", middleware.RequirePermission(permissionService, "listings.delete_any"), adminHandler.DeleteListing)
				admin.POST("/listings/batch-delete", middleware.RequirePermission(permissionService, "listings.batch_delete"), adminHandler.BatchDeleteListings)

				// Subscriptions — admin + editor
				admin.POST("/subscriptions/:user_id/activate", middleware.RequirePermission(permissionService, "sub.activate"), subHandler.AdminActivate)
				admin.GET("/subscriptions/stats", middleware.RequirePermission(permissionService, "sub.revenue"), subHandler.GetRevenueStats)
				admin.GET("/subscriptions/daily-revenue", middleware.RequirePermission(permissionService, "sub.revenue"), subHandler.GetDailyRevenue)

				// Reports — admin + editor
				admin.GET("/reports", middleware.RequirePermission(permissionService, "reports.manage"), reportHandler.ListPending)
				admin.PUT("/reports/:id", middleware.RequirePermission(permissionService, "reports.manage"), reportHandler.Resolve)

				// Sponsors — admin + editor
				admin.GET("/sponsors", middleware.RequirePermission(permissionService, "sponsors.manage"), sponsorHandler.List)
				admin.POST("/sponsors", middleware.RequirePermission(permissionService, "sponsors.manage"), sponsorHandler.Create)
				admin.PUT("/sponsors/:id", middleware.RequirePermission(permissionService, "sponsors.manage"), sponsorHandler.Update)
				admin.DELETE("/sponsors/:id", middleware.RequirePermission(permissionService, "sponsors.manage"), sponsorHandler.Delete)

				// Catalog management — admin + editor
				admin.GET("/catalog/categories", middleware.RequirePermission(permissionService, "catalog.manage"), catalogHandler.ListCategories)
				admin.POST("/catalog/categories", middleware.RequirePermission(permissionService, "catalog.manage"), catalogHandler.CreateCategory)
				admin.PUT("/catalog/categories/:id", middleware.RequirePermission(permissionService, "catalog.manage"), catalogHandler.UpdateCategory)
				admin.DELETE("/catalog/categories/:id", middleware.RequirePermission(permissionService, "catalog.manage"), catalogHandler.DeleteCategory)
				admin.GET("/catalog/products", middleware.RequirePermission(permissionService, "catalog.manage"), catalogHandler.ListProducts)
				admin.POST("/catalog/products", middleware.RequirePermission(permissionService, "catalog.manage"), catalogHandler.CreateProduct)
				admin.PUT("/catalog/products/:id", middleware.RequirePermission(permissionService, "catalog.manage"), catalogHandler.UpdateProduct)
				admin.DELETE("/catalog/products/:id", middleware.RequirePermission(permissionService, "catalog.manage"), catalogHandler.DeleteProduct)

				// Feedbacks — admin + editor
				admin.GET("/feedbacks", middleware.RequirePermission(permissionService, "feedback.reply"), feedbackHandler.List)
				admin.GET("/feedbacks/unreplied-count", middleware.RequirePermission(permissionService, "feedback.reply"), feedbackHandler.CountUnreplied)
				admin.PUT("/feedbacks/:id/reply", middleware.RequirePermission(permissionService, "feedback.reply"), feedbackHandler.Reply)

				// System monitoring — admin + editor
				admin.GET("/system/stats", middleware.RequirePermission(permissionService, "system.monitor"), systemHandler.GetStats)

				// Notifications — admin + editor
				admin.POST("/notifications/broadcast", middleware.RequirePermission(permissionService, "notifications.broadcast"), middleware.UserRateLimit(appCache, "ratelimit:broadcast", 20, 1*time.Hour), notifHandler.Broadcast)     // BUG #21
				admin.POST("/notifications/send", middleware.RequirePermission(permissionService, "notifications.send_individual"), middleware.UserRateLimit(appCache, "ratelimit:notif_send", 100, 1*time.Hour), notifHandler.SendToUser) // BUG #21

				// Zalo ZNS — status viewable by admin+owner, modify owner only
				admin.GET("/zalo-zns/status", middleware.RequirePermission(permissionService, "zns.view"), znsHandler.GetStatus) // BUG #5
				znsOnly := admin.Group("")
				znsOnly.Use(middleware.RequireRole("owner"))
				{
					znsOnly.PUT("/zalo-zns/refresh-token", znsHandler.UpdateRefreshToken)
					znsOnly.POST("/zalo-zns/test", znsHandler.TestSend)
				}

				// Site settings management
				ss := middleware.RequirePermission(permissionService, "site_settings.manage") // BUG #5
				admin.PUT("/site-settings/slogan", ss, siteSettingsHandler.UpdateSlogan)
				admin.PUT("/site-settings/listing-display-days", ss, siteSettingsHandler.UpdateListingDisplayDays)
				admin.PUT("/site-settings/slogan-color", ss, siteSettingsHandler.UpdateSloganColor)
				admin.PUT("/site-settings/guide-video", ss, siteSettingsHandler.UpdateGuideVideo)
				admin.PUT("/site-settings/about-page", ss, siteSettingsHandler.UpdateAboutPage)

				// System Inbox management
				ibx := middleware.RequirePermission(permissionService, "inbox.manage") // BUG #5
				admin.GET("/inbox", ibx, inboxHandler.AdminList)
				admin.POST("/inbox", ibx, inboxHandler.AdminCreate)
				admin.PUT("/inbox/:id", ibx, inboxHandler.AdminUpdate)
				admin.DELETE("/inbox/:id", ibx, inboxHandler.AdminDelete)

				// Permissions management — owner + admin only
				// BUG #5: chỉ owner/admin được xem/ghi đè ma trận quyền (editor KHÔNG).
				pm := middleware.RequirePermission(permissionService, "permissions.manage")
				admin.GET("/permissions", pm, permissionHandler.GetPermissions)
				admin.PUT("/permissions", pm, permissionHandler.SavePermissions)

				// User management — admin only
				adminOnly := admin.Group("")
				adminOnly.Use(middleware.RequireRole("owner", "admin"))
				{
					adminOnly.GET("/users", middleware.RequirePermission(permissionService, "users.list"), adminHandler.ListUsers)
					adminOnly.POST("/users", middleware.RequirePermission(permissionService, "users.create"), adminHandler.CreateUser) // tạo tài khoản thủ công
					adminOnly.GET("/users/trial", middleware.RequirePermission(permissionService, "users.list"), adminHandler.ListTrialUsers)
					adminOnly.GET("/users/:id", middleware.RequirePermission(permissionService, "users.detail"), adminHandler.GetUser)
					adminOnly.GET("/users/:id/listings", middleware.RequirePermission(permissionService, "users.detail"), adminHandler.ListUserListings)
					adminOnly.GET("/users/:id/subscriptions", middleware.RequirePermission(permissionService, "users.detail"), adminHandler.ListUserSubscriptions)
					adminOnly.PUT("/users/:id/block", middleware.RequirePermission(permissionService, "users.block"), adminHandler.BlockUser)
					adminOnly.PUT("/users/:id/unblock", middleware.RequirePermission(permissionService, "users.block"), adminHandler.UnblockUser)
					adminOnly.PUT("/users/:id/role", middleware.RequirePermission(permissionService, "users.role"), adminHandler.ChangeUserRole)
					adminOnly.POST("/users/:id/reset-password", middleware.RequirePermission(permissionService, "users.reset_password"), adminHandler.ResetUserPassword)
					adminOnly.POST("/users/batch-block", middleware.RequirePermission(permissionService, "users.batch_block"), adminHandler.BatchBlockUsers)
					adminOnly.DELETE("/users/:id", middleware.RequirePermission(permissionService, "users.block"), adminHandler.DeleteUser)
				}

				// Plan management — owner only
				ownerOnly := admin.Group("")
				ownerOnly.Use(middleware.RequireRole("owner"))
				{
					ownerOnly.GET("/plans", middleware.RequirePermission(permissionService, "sub.plans"), subHandler.ListAllPlans)
					ownerOnly.POST("/plans", middleware.RequirePermission(permissionService, "sub.plans"), subHandler.CreatePlan)
					ownerOnly.PUT("/plans/:id", middleware.RequirePermission(permissionService, "sub.plans"), subHandler.UpdatePlan)
					ownerOnly.DELETE("/plans/:id", middleware.RequirePermission(permissionService, "sub.plans"), subHandler.DeletePlan)
					ownerOnly.POST("/subscriptions/:user_id/reward", subHandler.AdminReward)
				}
			}

			// Affiliate referral admin endpoints — owner/admin (full) + aff (read-only).
			// Wide role list, row-level filtering handled inside each handler.
			refAdmin := protected.Group("/admin/referrals")
			refAdmin.Use(middleware.RequireRole("owner", "admin", "aff"))
			{
				refAdmin.GET("/rules", adminReferralHandler.ListRules)
				refAdmin.GET("/referees/:referrer_id", adminReferralHandler.ListReferees)
				refAdmin.GET("/all-referees", adminReferralHandler.ListAllReferees)
				refAdmin.POST("/rules", adminReferralHandler.UpsertRule)           // admin-only check inside
				refAdmin.DELETE("/rules/:codeId", adminReferralHandler.DeleteRule) // revert override đối tác về mặc định
				refAdmin.GET("/leaderboard", adminReferralHandler.Leaderboard)
				refAdmin.GET("/payable", adminReferralHandler.ListPayablePerReferrer)
				refAdmin.GET("/payouts", adminReferralHandler.ListPayouts)
				refAdmin.POST("/payouts", adminReferralHandler.CreatePayout)
				refAdmin.PUT("/payouts/:id/sent", adminReferralHandler.MarkPayoutSent)
			}
		}
	}

	// WebSocket (auth via query param)
	v1.GET("/ws", wsHandler.Connect)

	// Marketplace (public — permission-controlled)
	marketplace := v1.Group("/marketplace")
	marketplace.Use(middleware.OptionalJWTAuth(jwtManager))
	{
		marketplace.GET("", middleware.RequirePermission(permissionService, "marketplace.browse"), marketplaceHandler.Browse)
		marketplace.GET("/price-board", middleware.RequirePermission(permissionService, "marketplace.priceboard"), marketplaceHandler.GetPriceBoard)
		marketplace.GET("/product-catalog", middleware.RequirePermission(permissionService, "marketplace.browse"), marketplaceHandler.GetProductCatalog)
		marketplace.GET("/search", middleware.RequirePermission(permissionService, "marketplace.search"), marketplaceHandler.Search)
		marketplace.GET("/:id", middleware.RequirePermission(permissionService, "marketplace.detail"), marketplaceHandler.GetDetail)
	}

	// --- Graceful Shutdown ---
	srv := &http.Server{
		Addr:    ":" + cfg.Port,
		Handler: r,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		slog.Info("Rice Marketplace API starting", "port", cfg.Port, "env", cfg.AppEnv)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("Server error", "error", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	slog.Info("Shutting down gracefully...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("Server shutdown error", "error", err)
	}

	if redisClient != nil {
		_ = redisClient.Close()
	}

	globalLimiter.Stop()
	authLimiter.Stop()

	slog.Info("Server stopped")
}

// runReorient là lệnh bảo trì 1 lần: quét mọi URL ảnh trong DB (tin đăng +
// avatar), nắn lại hướng theo EXIF và ghi đè (kèm tạo lại thumbnail). An toàn
// chạy lại nhiều lần: ảnh đã đúng chiều sẽ bị bỏ qua (không ghi lại).
func runReorient(ctx context.Context, pool *pgxpool.Pool, storageClient storage.Client, publicURL string) {
	uploadSvc := service.NewUploadService(storageClient)
	prefix := strings.TrimSuffix(publicURL, "/") + "/"

	// Gom tập key duy nhất từ DB.
	keys := map[string]struct{}{}
	addURL := func(u string) {
		u = strings.TrimSpace(u)
		if u == "" || !strings.HasPrefix(u, prefix) {
			return
		}
		key := strings.TrimPrefix(u, prefix)
		// Bỏ query string nếu có.
		if i := strings.IndexByte(key, '?'); i >= 0 {
			key = key[:i]
		}
		if key != "" {
			keys[key] = struct{}{}
		}
	}

	// Tin đăng: images là jsonb mảng chuỗi URL.
	rows, err := pool.Query(ctx, `SELECT images FROM listings WHERE jsonb_typeof(images) = 'array'`)
	if err != nil {
		slog.Error("reorient: query listings", "error", err)
		os.Exit(1)
	}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			continue
		}
		var urls []string
		if err := json.Unmarshal(raw, &urls); err != nil {
			continue
		}
		for _, u := range urls {
			addURL(u)
		}
	}
	rows.Close()

	// Avatar người dùng.
	arows, err := pool.Query(ctx, `SELECT avatar_url FROM users WHERE avatar_url IS NOT NULL AND avatar_url <> ''`)
	if err == nil {
		for arows.Next() {
			var u string
			if err := arows.Scan(&u); err == nil {
				addURL(u)
			}
		}
		arows.Close()
	}

	slog.Info("reorient: bắt đầu", "tong_so_anh", len(keys))
	var changed, skipped, failed int
	for key := range keys {
		ok, err := uploadSvc.ReorientStoredImage(ctx, key)
		switch {
		case err != nil:
			failed++
			slog.Warn("reorient: lỗi", "key", key, "error", err)
		case ok:
			changed++
			slog.Info("reorient: đã nắn", "key", key)
		default:
			skipped++
		}
	}
	slog.Info("reorient: xong", "da_nan", changed, "bo_qua", skipped, "loi", failed)
}
