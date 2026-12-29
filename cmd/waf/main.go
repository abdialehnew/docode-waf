package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/aleh/docode-waf/internal/api"
	"github.com/aleh/docode-waf/internal/config"
	"github.com/aleh/docode-waf/internal/constants"
	"github.com/aleh/docode-waf/internal/middleware"
	"github.com/aleh/docode-waf/internal/proxy"
	"github.com/aleh/docode-waf/internal/services"
	"github.com/gin-gonic/gin"
	"github.com/jmoiron/sqlx"
	"github.com/joho/godotenv"
	_ "github.com/lib/pq"
	"github.com/redis/go-redis/v9"
)

func loadEnvironment() {
	if err := godotenv.Load(); err != nil {
		log.Println("No .env file found, using environment variables or config.yaml")
	}
}

func initRedis(cfg *config.Config) *redis.Client {
	redisClient := redis.NewClient(&redis.Options{
		Addr:     cfg.GetRedisAddr(),
		Password: cfg.Redis.Password,
		DB:       cfg.Redis.DB,
	})

	ctx := context.Background()
	if err := redisClient.Ping(ctx).Err(); err != nil {
		log.Fatalf("Failed to connect to Redis: %v", err)
	}

	return redisClient
}

func initDatabase(cfg *config.Config) *sqlx.DB {
	db, err := sqlx.Connect(cfg.Database.Driver, cfg.GetDSN())
	if err != nil {
		log.Fatalf("Failed to connect to database: %v", err)
	}
	return db
}

func initServices(db *sqlx.DB) (*services.VHostService, *services.CertificateService, *services.NginxConfigService, *services.AuthService) {
	vhostService := services.NewVHostService(db)
	certService := services.NewCertificateService(db)
	nginxConfigService := services.NewNginxConfigServiceWithDB(db)

	jwtSecret := os.Getenv("JWT_SECRET")
	if jwtSecret == "" {
		jwtSecret = "change-this-secret-in-production"
		log.Println("Warning: Using default JWT secret. Set JWT_SECRET environment variable in production!")
	}
	authService := services.NewAuthService(db, jwtSecret)

	return vhostService, certService, nginxConfigService, authService
}

func setupVHostsAndCerts(vhostService *services.VHostService, certService *services.CertificateService, nginxConfigService *services.NginxConfigService) {
	log.Println("Loading virtual hosts from database...")
	vhosts, err := vhostService.ListVHosts()
	if err != nil {
		log.Printf("Warning: Failed to load virtual hosts: %v", err)
		return
	}

	log.Printf("Loaded %d enabled virtual hosts", len(vhosts))

	// Export SSL certificates for vhosts
	log.Println("Exporting SSL certificates...")
	for _, vhost := range vhosts {
		if vhost.SSLEnabled && vhost.SSLCertificateID != "" {
			cert, err := certService.GetCertificate(vhost.SSLCertificateID)
			if err == nil {
				if err := certService.SaveCertificateFiles(vhost.SSLCertificateID, []byte(cert.CertContent), []byte(cert.KeyContent)); err != nil {
					log.Printf("Warning: Failed to export certificate %s: %v", vhost.SSLCertificateID, err)
				} else {
					log.Printf("Exported certificate for domain: %s", vhost.Domain)
				}
			}
		}
	}

	// Generate nginx configs for all vhosts
	log.Println("Generating nginx configurations...")
	if err := nginxConfigService.RegenerateAllVHostConfigs(vhosts); err != nil {
		log.Printf("Warning: Failed to generate nginx configs: %v", err)
	} else {
		log.Printf("Generated nginx configurations for %d vhosts", len(vhosts))
		// Conf ditulis ulang di disk; nginx-proxy harus diberi tahu agar memuatnya.
		// Tanpa ini, perubahan hanya terlihat di file tapi tidak aktif sampai
		// container nginx-proxy di-restart manual.
		if err := os.WriteFile("/data/nginx/.reload", []byte(time.Now().Format(time.RFC3339)), 0644); err != nil {
			log.Printf("Warning: Failed to signal nginx reload: %v", err)
		} else {
			log.Println("Signalled nginx-proxy to reload its configuration")
		}
	}
}

func setupWAFServer(cfg *config.Config, redisClient *redis.Client, db *sqlx.DB, reverseProxyHandler http.Handler, dynamicBanService *services.DynamicBanService, notificationService *services.NotificationService, ruleService *services.RuleService) *http.Server {
	gin.SetMode(gin.ReleaseMode)
	wafRouter := gin.New()
	wafRouter.Use(gin.Recovery())

	// Initialize GeoIP service
	geoIPService := services.NewGeoIPService()

	// Initialize Rule Executor
	ruleExecutor := middleware.NewRuleExecutor(ruleService)

	// Apply WAF middleware
	wafRouter.Use(middleware.DefenseModeMiddleware(db))                                     // Evaluate Defense/Audited/Offline mode
	wafRouter.Use(ruleExecutor.Execute())                                                   // Custom visual rules first
	wafRouter.Use(middleware.DynamicBanMiddleware(dynamicBanService))                       // Check for dynamic bans first
	wafRouter.Use(middleware.LoggingMiddleware(db, dynamicBanService, notificationService)) // Log traffic and count violations (must be before blocking middleware)
	wafRouter.Use(middleware.SecurityHeadersMiddleware(db))                                 // Security headers
	wafRouter.Use(middleware.RateLimiterMiddleware(redisClient, db))
	wafRouter.Use(middleware.HTTPFloodProtectionMiddleware(redisClient, cfg.WAF.HTTPFlood.MaxRequestsPerMinute, time.Minute))
	wafRouter.Use(middleware.IPBlockerMiddleware(db))
	wafRouter.Use(middleware.RegionFilter(db, geoIPService))
	wafRouter.Use(middleware.OWASPProtectionMiddleware(db))         // OWASP Top 10 protection
	wafRouter.Use(middleware.BruteForceMiddleware(redisClient, db)) // Brute force protection
	wafRouter.Use(middleware.BotDetectorMiddleware(db))

	// Proxy all requests to the reverse proxy

	wafRouter.NoRoute(gin.WrapH(reverseProxyHandler))

	// Create server
	wafServer := &http.Server{
		Addr:         cfg.GetServerAddr(),
		Handler:      wafRouter,
		ReadTimeout:  cfg.Server.ReadTimeout,
		WriteTimeout: cfg.Server.WriteTimeout,
	}

	go func() {
		log.Printf("Starting WAF server on %s", wafServer.Addr)
		if err := wafServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("WAF server error: %v", err)
		}
	}()

	return wafServer
}

func setupAPIRoutes(apiV1 *gin.RouterGroup, authService *services.AuthService, authHandler *api.AuthHandler,
	dashboardHandler *api.DashboardHandler, vhostHandler *api.VHostHandler,
	ipGroupHandler *api.IPGroupHandler, certHandler *api.CertificateHandler, settingsHandler *api.SettingsHandler,
	blockingHandler *api.BlockingRuleHandler, rateLimitHandler *api.RateLimitHandler, logsHandler *api.LogsHandler,
	trafficFiltersHandler *api.TrafficFiltersHandler, bansHandler *api.BansHandler, notificationsHandler *api.NotificationsHandler, rulesHandler *api.RulesHandler, reportsHandler *api.ReportsHandler, cfg *config.Config) {

	// Public Auth routes (no authentication required)
	auth := apiV1.Group("/auth")
	{
		auth.POST("/register", authHandler.Register)
		auth.POST("/login", authHandler.Login)
		auth.POST("/request-reset", authHandler.RequestPasswordReset)
		auth.POST("/reset-password", authHandler.ResetPassword)
	}

	// Public Settings route (accessible without authentication)
	apiV1.GET("/settings/app", settingsHandler.GetAppSettings)

	// Public Turnstile site key (checks database settings)
	apiV1.GET("/turnstile/sitekey", func(c *gin.Context) {
		settingsHandler.GetTurnstileConfig(c, cfg.Turnstile.SiteKey)
	})

	// Protected routes (require authentication)
	protected := apiV1.Group("")
	protected.Use(middleware.AuthMiddleware(authService))
	{
		// Auth profile
		protected.GET("/auth/profile", authHandler.GetProfile)
		protected.POST("/auth/change-password", authHandler.ChangePassword)

		// Dashboard
		protected.GET("/dashboard/stats", dashboardHandler.GetStats)
		protected.GET("/dashboard/traffic", dashboardHandler.GetTrafficLogs)
		protected.GET("/dashboard/attacks", dashboardHandler.GetAttackLogs)
		protected.GET("/dashboard/attack-stats", dashboardHandler.GetAttackStats)
		protected.GET("/dashboard/recent-attacks", dashboardHandler.GetRecentAttacks)
		protected.GET("/dashboard/attacks-by-country", dashboardHandler.GetAttacksByCountry)

		// Traffic Filters
		protected.GET("/traffic/countries", trafficFiltersHandler.GetUniqueCountries)
		protected.GET("/traffic/ips", trafficFiltersHandler.GetUniqueIPs)

		// Virtual Hosts
		protected.GET("/vhosts", vhostHandler.ListVHosts)
		protected.GET(constants.RouteVHostID, vhostHandler.GetVHost)
		protected.POST("/vhosts", vhostHandler.CreateVHost)
		protected.POST("/vhosts/preview", vhostHandler.PreviewVHostConfig)
		protected.PUT(constants.RouteVHostID, vhostHandler.UpdateVHost)
		protected.DELETE(constants.RouteVHostID, vhostHandler.DeleteVHost)

		// VHost Config Editor
		protected.GET("/vhost-config/:domain", vhostHandler.GetVHostConfig)
		protected.PUT("/vhost-config/:domain", vhostHandler.UpdateVHostConfig)
		protected.POST("/vhosts/regenerate-configs", vhostHandler.RegenerateAllConfigs)

		// IP Groups
		protected.GET("/ip-groups", ipGroupHandler.ListIPGroups)
		protected.GET(RouteIPGroupsID, ipGroupHandler.GetIPGroup)
		protected.POST("/ip-groups", ipGroupHandler.CreateIPGroup)
		protected.PUT(RouteIPGroupsID, ipGroupHandler.UpdateIPGroup)
		protected.DELETE(RouteIPGroupsID, ipGroupHandler.DeleteIPGroup)
		protected.GET(RouteIPGroupAddress, ipGroupHandler.GetIPAddresses)
		protected.POST(RouteIPGroupAddress, ipGroupHandler.AddIPAddress)
		protected.PUT("/ip-groups/:id/addresses/:addressId", ipGroupHandler.UpdateIPAddress)
		protected.DELETE("/ip-groups/:id/addresses/:addressId", ipGroupHandler.DeleteIPAddress)

		// SSL Certificates
		protected.GET("/certificates", certHandler.GetCertificates)
		protected.GET(constants.RouteCertificateID, certHandler.GetCertificate)
		protected.POST("/certificates", certHandler.CreateCertificate)
		protected.POST("/certificates/generate", certHandler.GenerateCertificate)
		protected.POST("/certificates/upload", certHandler.UploadCertificate)
		protected.PUT(constants.RouteCertificateID, certHandler.UpdateCertificate)
		protected.DELETE(constants.RouteCertificateID, certHandler.DeleteCertificate)
		protected.POST("/certificates/update-statuses", certHandler.UpdateCertificateStatuses)

		// Blocking Rules
		protected.GET("/blocking-rules", blockingHandler.ListBlockingRules)
		protected.GET(constants.RouteBlockingRuleID, blockingHandler.GetBlockingRule)
		protected.POST("/blocking-rules", blockingHandler.CreateBlockingRule)
		protected.PUT(constants.RouteBlockingRuleID, blockingHandler.UpdateBlockingRule)
		protected.DELETE(constants.RouteBlockingRuleID, blockingHandler.DeleteBlockingRule)
		protected.PATCH(constants.RouteBlockingRuleID+"/toggle", blockingHandler.ToggleBlockingRule)

		// Rate Limit Rules
		protected.GET("/rate-limit-rules", rateLimitHandler.ListRateLimitRules)
		protected.GET(constants.RouteRateLimitRuleID, rateLimitHandler.GetRateLimitRule)
		protected.POST("/rate-limit-rules", rateLimitHandler.CreateRateLimitRule)
		protected.PUT(constants.RouteRateLimitRuleID, rateLimitHandler.UpdateRateLimitRule)
		protected.DELETE(constants.RouteRateLimitRuleID, rateLimitHandler.DeleteRateLimitRule)
		protected.PATCH(constants.RouteRateLimitRuleID+"/toggle", rateLimitHandler.ToggleRateLimitRule)

		// Logs & Monitoring
		protected.GET("/logs/vhosts", logsHandler.GetVHostsForLogs)
		protected.GET("/logs/nginx/access", logsHandler.GetNginxAccessLogs)
		protected.GET("/logs/nginx/error", logsHandler.GetNginxErrorLogs)
		protected.GET("/logs/nginx/stream", logsHandler.StreamNginxLogs)
		protected.GET("/logs/waf", logsHandler.GetWAFLogs)

		// Dynamic Bans
		protected.GET("/bans", bansHandler.ListBans)
		protected.DELETE("/bans/:id", bansHandler.UnbanIP)

		// Notifications
		protected.GET("/notifications/channels", notificationsHandler.ListChannels)
		protected.POST("/notifications/channels", notificationsHandler.CreateChannel)
		protected.GET("/notifications/channels/:id", notificationsHandler.GetChannel)
		protected.PUT("/notifications/channels/:id", notificationsHandler.UpdateChannel)
		protected.DELETE("/notifications/channels/:id", notificationsHandler.DeleteChannel)
		protected.POST("/notifications/test", notificationsHandler.TestNotification)

		// Rules Engine
		protected.GET("/rules", rulesHandler.GetRules)
		protected.POST("/rules", rulesHandler.CreateRule)
		protected.PUT("/rules/:id", rulesHandler.UpdateRule)
		protected.DELETE("/rules/:id", rulesHandler.DeleteRule)
		protected.POST("/rules/reorder", rulesHandler.ReorderRules)

		// Settings (POST only, GET is public)
		protected.POST("/settings/app", settingsHandler.SaveAppSettings)

		// Reports
		protected.GET("/reports", reportsHandler.GenerateReport)
	}
}

// ServerServices bundles services for the server
type ServerServices struct {
	Config              *config.Config
	DB                  *sqlx.DB
	NginxConfigService  *services.NginxConfigService
	VHostService        *services.VHostService
	CertService         *services.CertificateService
	AuthService         *services.AuthService
	DynamicBanService   *services.DynamicBanService
	ReverseProxyHandler *proxy.ReverseProxy
	EmailService        *services.EmailService
	NotificationService *services.NotificationService
	RuleService         *services.RuleService
	ReportingService    *services.ReportingService
}

const (
	RouteIPGroupsID     = "/ip-groups/:id"
	RouteIPGroupAddress = "/ip-groups/:id/addresses"
)

func setupAdminServer(s *ServerServices) *http.Server {

	// Initialize services
	acmeService := services.NewACMEService()

	// Use shared email service
	emailService := s.EmailService

	// Initialize API handlers
	vhostHandler := api.NewVHostHandler(s.DB, s.NginxConfigService, s.VHostService, s.CertService, s.ReverseProxyHandler)
	ipGroupHandler := api.NewIPGroupHandler(s.DB, s.NginxConfigService, s.VHostService)
	dashboardHandler := api.NewDashboardHandler(s.DB)
	authHandler := api.NewAuthHandler(s.AuthService, emailService, s.Config, s.DB)
	certHandler := api.NewCertificateHandler(s.CertService, acmeService)
	settingsHandler := api.NewSettingsHandler(s.DB)
	blockingHandler := api.NewBlockingRuleHandler(s.DB)
	rateLimitHandler := api.NewRateLimitHandler(s.DB)
	logsHandler := api.NewLogsHandler(s.DB)
	trafficFiltersHandler := api.NewTrafficFiltersHandler(s.DB)
	bansHandler := api.NewBansHandler(s.DB, s.DynamicBanService)
	notificationsHandler := api.NewNotificationsHandler(s.DB, s.NotificationService)
	rulesHandler := api.NewRulesHandler(s.RuleService)
	reportsHandler := api.NewReportsHandler(s.ReportingService)

	// Setup ACME HTTP-01 Handler
	// All WAF instances should share the ability to solve challenges if they are behind a load balancer,
	// but here we assume a single instance handling the challenge or sticky sessions.
	// For distributed setups, a shared storage (Redis) for the provider would be needed.
	adminRouter := gin.Default()

	// Handle ACME Challenge
	adminRouter.GET("/.well-known/acme-challenge/:token", func(c *gin.Context) {
		token := c.Param("token")
		if keyAuth, ok := acmeService.GetHTTPProvider().GetKeyAuth(token); ok {
			c.String(http.StatusOK, keyAuth)
		} else {
			c.String(http.StatusNotFound, "Challenge not found")
		}
	})

	// Get allowed origins from config
	allowedOrigins := s.Config.GetCORSAllowedOrigins()

	// CORS middleware
	adminRouter.Use(func(c *gin.Context) {
		origin := c.Request.Header.Get("Origin")

		// Check if origin is allowed
		allowOrigin := "*"
		if len(allowedOrigins) == 1 && allowedOrigins[0] == "*" {
			// Allow all origins
			allowOrigin = origin
			if allowOrigin == "" {
				allowOrigin = "*"
			}
		} else {
			// Check if origin is in allowed list
			for _, allowed := range allowedOrigins {
				if allowed == origin || allowed == "*" {
					allowOrigin = origin
					break
				}
			}
		}

		c.Writer.Header().Set("Access-Control-Allow-Origin", allowOrigin)
		c.Writer.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		c.Writer.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, Accept")
		c.Writer.Header().Set("Access-Control-Allow-Credentials", "true")
		c.Writer.Header().Set("Access-Control-Max-Age", "86400")

		if c.Request.Method == "OPTIONS" {
			c.AbortWithStatus(204)
			return
		}

		c.Next()
	})

	// API routes
	apiV1 := adminRouter.Group("/api/v1")
	setupAPIRoutes(apiV1, s.AuthService, authHandler, dashboardHandler, vhostHandler, ipGroupHandler, certHandler, settingsHandler, blockingHandler, rateLimitHandler, logsHandler, trafficFiltersHandler, bansHandler, notificationsHandler, rulesHandler, reportsHandler, s.Config)

	// Health check
	adminRouter.GET("/health", func(c *gin.Context) {
		c.JSON(200, gin.H{"status": "ok"})
	})

	// Create server
	adminServer := &http.Server{
		Addr:         s.Config.GetAdminAddr(),
		Handler:      adminRouter,
		ReadTimeout:  s.Config.Server.ReadTimeout,
		WriteTimeout: s.Config.Server.WriteTimeout,
	}

	go func() {
		log.Printf("Starting Admin API server on %s", adminServer.Addr)
		if err := adminServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Admin API server error: %v", err)
		}
	}()

	return adminServer
}

func gracefulShutdown(wafServer, adminServer *http.Server) {
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Println("Shutting down servers...")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := wafServer.Shutdown(ctx); err != nil {
		log.Printf("WAF server forced to shutdown: %v", err)
	}

	if err := adminServer.Shutdown(ctx); err != nil {
		log.Printf("Admin API server forced to shutdown: %v", err)
	}

	log.Println("Servers exited")
}

func main() {
	// Load environment
	loadEnvironment()

	// Load configuration
	cfg, err := config.LoadConfig("config.yaml")
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

	// Initialize dependencies
	redisClient := initRedis(cfg)
	db := initDatabase(cfg)
	defer db.Close()

	// Initialize services
	vhostService, certService, nginxConfigService, authService := initServices(db)

	// Initialize Notification Dependencies
	emailService := services.NewEmailService(db)
	notificationService := services.NewNotificationService(db, emailService)

	// Pass NotificationService to DynamicBanService
	dynamicBanService := services.NewDynamicBanService(db, redisClient, notificationService)

	// Initialize Rule Service
	ruleService := services.NewRuleService(db.DB)

	// Initialize Reporting Service
	reportingService := services.NewReportingService(db)

	// Initialize reverse proxy
	reverseProxyHandler := proxy.NewReverseProxy(cfg, vhostService)

	// Load virtual hosts and setup certificates
	vhosts, err := vhostService.ListVHosts()
	if err == nil {
		reverseProxyHandler.LoadVHosts(vhosts)
		setupVHostsAndCerts(vhostService, certService, nginxConfigService)
	} else {
		log.Printf("ERROR: Failed to load virtual hosts from database: %v", err)
	}

	// Start servers
	wafServer := setupWAFServer(cfg, redisClient, db, reverseProxyHandler, dynamicBanService, notificationService, ruleService)

	serverServices := &ServerServices{
		Config:              cfg,
		DB:                  db,
		NginxConfigService:  nginxConfigService,
		VHostService:        vhostService,
		CertService:         certService,
		AuthService:         authService,
		DynamicBanService:   dynamicBanService,
		ReverseProxyHandler: reverseProxyHandler,
		EmailService:        emailService,
		NotificationService: notificationService,
		RuleService:         ruleService,
		ReportingService:    reportingService,
	}
	adminServer := setupAdminServer(serverServices)

	// Wait for shutdown signal
	gracefulShutdown(wafServer, adminServer)
}
