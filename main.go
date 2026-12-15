package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"pr-review-server/auth"
	"pr-review-server/config"
	"pr-review-server/db"
	"pr-review-server/gcs"
	"pr-review-server/github"
	"pr-review-server/pkg/alerts"
	"pr-review-server/pkg/depwatch"
	"pr-review-server/pkg/openrouterpin"
	"pr-review-server/pkg/reviewer/llm"
	"pr-review-server/pkg/reviewer/service"
	"pr-review-server/poller"
	"pr-review-server/server"
)

func main() {
	// Load configuration
	if os.Getenv(github.ReadOnlyEnv) == "true" {
		github.EnableReadOnly()
	}
	cfg := config.Load()

	// Unified startup - always use the same architecture
	if cfg.IsDevMode() {
		log.Println("=== Starting PR Review Server (Dev Mode) ===")
	} else {
		log.Println("=== Starting PR Review Server (Production Mode) ===")
	}
	start(cfg)
}

// start runs the server with unified architecture.
// In dev mode, users are auto-logged-in based on GITHUB_USERNAME.
// In prod mode, users authenticate via OAuth.
func start(cfg *config.Config) {
	startOpenRouterPin(cfg)
	// Validate required config
	if refuseImplicitDevMode(os.Getenv("K_SERVICE"), os.Getenv("DEV_MODE"), cfg.IsDevMode()) {
		log.Fatal("Refusing to start: GITHUB_APP_CLIENT_ID is missing on Cloud Run, which would run production in dev mode with every request as the admin dev user. Set GITHUB_APP_CLIENT_ID, or DEV_MODE=true if this instance is meant to run in dev mode.")
	}
	if cfg.IsDevMode() {
		// Dev mode requires GitHub token and username
		if cfg.GitHubToken == "" {
			log.Fatal("GITHUB_TOKEN environment variable is required")
		}
		if cfg.GitHubUsername == "" {
			log.Fatal("GITHUB_USERNAME environment variable is required")
		}
		log.Printf("GitHub Username: %s", cfg.GitHubUsername)
	} else {
		// Prod mode requires GitHub App and OAuth config
		if cfg.GitHubAppID == "" {
			log.Fatal("GITHUB_APP_ID environment variable is required for production mode")
		}
		if cfg.GitHubAppPrivateKeyPath == "" {
			log.Fatal("GITHUB_APP_PRIVATE_KEY_PATH environment variable is required for production mode")
		}
		if cfg.GitHubAppClientID == "" {
			log.Fatal("GITHUB_APP_CLIENT_ID environment variable is required for production mode")
		}
		if cfg.GitHubAppClientSecret == "" {
			log.Fatal("GITHUB_APP_CLIENT_SECRET environment variable is required for production mode")
		}
		if cfg.GitHubAppInstallationID == "" {
			log.Fatal("GITHUB_APP_INSTALLATION_ID environment variable is required for production mode")
		}
		if cfg.OAuthCallbackURL == "" {
			log.Fatal("OAUTH_CALLBACK_URL environment variable is required for production mode")
		}
		if cfg.SessionSecret == "" {
			log.Fatal("SESSION_SECRET environment variable is required for production mode")
		}
		log.Printf("GitHub App ID: %s", cfg.GitHubAppID)
		if cfg.GitHubOrgName != "" {
			log.Printf("GitHub Org: %s", cfg.GitHubOrgName)
		}
		if len(cfg.AdminLogins) == 0 {
			log.Println("WARNING: ADMIN_LOGINS is not set; settings writes are refused unless an admin was already granted in the admin_logins setting")
		}
	}
	if len(cfg.AdminLogins) > 0 {
		log.Printf("Bootstrap admins: %s", strings.Join(cfg.AdminLogins, ", "))
	}

	log.Printf("Polling Interval: %s", cfg.PollingInterval)
	log.Printf("Server Port: %s", cfg.ServerPort)

	// Check if AI review is configured
	if cfg.GeminiAPIKey == "" {
		log.Println("ⓘ  INFO: GEMINI_API_KEY is not set. AI review generation is disabled.")
	} else {
		log.Println("✅ GEMINI_API_KEY found. AI review generation is enabled.")
		cfg.ReviewerEnabled = true
	}

	switch cfg.FirstPassProvider {
	case "", "gemini":
	case "claude":
		if cfg.AnthropicAPIKey == "" {
			log.Fatal("FIRST_PASS_PROVIDER=claude requires ANTHROPIC_API_KEY to be set")
		}
	case "claude-code":
		command := llm.ClaudeCodeCommand()
		if _, err := exec.LookPath(command); err != nil {
			log.Fatalf("FIRST_PASS_PROVIDER=claude-code requires Claude Code command %q on PATH: %v", command, err)
		}
		if os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") == "" {
			log.Println("WARNING: CLAUDE_CODE_OAUTH_TOKEN is empty; Claude Code must have its own authenticated OAuth session")
		}
	case "openrouter":
		if cfg.OpenRouterAPIKey == "" {
			log.Fatal("FIRST_PASS_PROVIDER=openrouter requires OPENROUTER_API_KEY to be set")
		}
	default:
		log.Fatalf("Invalid FIRST_PASS_PROVIDER %q (expected gemini, claude, claude-code, or openrouter)", cfg.FirstPassProvider)
	}
	if _, err := llm.ParseThinkingLevel(cfg.FirstPassThinking); err != nil {
		log.Fatalf("Invalid FIRST_PASS_THINKING %q (expected low, medium, or high)", cfg.FirstPassThinking)
	}
	if cfg.FirstPassProvider != "" && cfg.FirstPassProvider != "gemini" {
		log.Printf("First-pass provider: %s (model: %s)", cfg.FirstPassProvider, llm.FirstPassModelName(llm.LLMProvider(cfg.FirstPassProvider), cfg.FirstPassModel))
	}

	// Create reviews directory if using local storage
	if cfg.GCSBucket == "" {
		if err := os.MkdirAll(cfg.ReviewsDir, 0755); err != nil {
			log.Fatalf("Failed to create reviews directory: %v", err)
		}
	}

	// Initialize database
	var database db.Database
	var err error

	if cfg.UsePostgreSQL() {
		database, err = db.NewGormPostgres(cfg.DatabaseURL)
		if err != nil {
			log.Fatalf("Failed to initialize PostgreSQL database: %v", err)
		}
		log.Println("PostgreSQL database initialized")
	} else {
		// Create data directory for SQLite
		dbDir := filepath.Dir(cfg.DBPath)
		if err := os.MkdirAll(dbDir, 0755); err != nil {
			log.Fatalf("Failed to create data directory: %v", err)
		}
		database, err = db.NewGormSQLite(cfg.DBPath)
		if err != nil {
			log.Fatalf("Failed to initialize SQLite database: %v", err)
		}
		log.Printf("SQLite database initialized at %s", cfg.DBPath)
	}
	defer database.Close()

	watcher := newDepwatch(cfg, database)
	depwatch.SetDefault(watcher)

	// Initialize GitHub client
	var ghClient *github.Client

	if cfg.IsDevMode() {
		// Dev mode: Use personal access token
		ghClient = github.NewClient(cfg.GitHubToken, cfg.GitHubUsername)
		log.Println("GitHub client initialized with personal access token")
	} else {
		// Prod mode: Use GitHub App installation token
		appClient, err := github.NewAppClient(cfg.GitHubAppID, cfg.GitHubAppPrivateKeyPath, cfg.GitHubAppInstallationID)
		if err != nil {
			log.Fatalf("Failed to initialize GitHub App client: %v", err)
		}
		log.Println("GitHub App client initialized")

		ctx := context.Background()
		token, err := appClient.GetToken(ctx)
		if err != nil {
			log.Fatalf("Failed to get GitHub App installation token: %v", err)
		}
		ghClient = github.NewClient(token, "")
		ghClient.SetAppClient(appClient)
		if logins := os.Getenv(seedUsersEnv); logins != "" {
			lookup := func(ctx context.Context, login string) (int64, error) { return ghClient.UserID(ctx, login) }
			if err := seedUsers(ctx, database, logins, lookup); err != nil {
				log.Printf("[SEED] %v", err)
			}
		}
		log.Println("GitHub client initialized with installation token (multi-user mode)")
		if cfg.GitHubOrgName != "" {
			log.Printf("Polling all open PRs for org: %s", cfg.GitHubOrgName)
		} else {
			log.Println("WARNING: GITHUB_ORG_NAME not set, poller will not find PRs in multi-user mode")
		}
	}

	// Initialize GCS client (optional in dev mode)
	var gcsClient *gcs.Client
	if cfg.GCSBucket != "" {
		gcsClient, err = gcs.NewClient(context.Background(), cfg.GCSBucket)
		if err != nil {
			log.Fatalf("Failed to initialize GCS client: %v", err)
		}
		log.Printf("GCS client initialized for bucket: %s", cfg.GCSBucket)
	} else {
		log.Println("No GCS bucket configured, using local storage for reviews")
	}

	// Initialize auth handler (used for both dev and prod modes)
	authHandler := auth.NewAuth(cfg, database)
	log.Println("Auth handler initialized")

	// Initialize server
	srv := server.New(cfg, database, ghClient, gcsClient)
	srv.SetAuth(authHandler)
	srv.SetAlerts(alerts.NewSlack(os.Getenv(alerts.WebhookEnv)))

	// Initialize poller
	service.SetCloneCacheMaxBytes(int64(cfg.AgentCloneCacheMaxGB) << 30)
	p := poller.New(cfg, database, ghClient, gcsClient)

	// Wire components together
	p.SetCacheUpdateFunc(srv.UpdatePRCache)
	srv.SetPollTrigger(p.Trigger)
	srv.SetPoller(p)
	srv.SetTeamResolver(p.TeamResolver())
	srv.SetWebhookDeliveryHandler(p.HandleWebhookDelivery)
	p.EventFunc = srv.BroadcastEvent
	p.UserEventFunc = srv.BroadcastEventToUser
	p.StatusEventFunc = func() {
		srv.BroadcastStatusSnapshot(context.Background())
	}

	// In dev mode, set up the dev user for the poller to use
	if cfg.IsDevMode() {
		devUser, err := authHandler.GetDevUser()
		if err != nil {
			log.Fatalf("Failed to get dev user: %v", err)
		}
		p.SetDevUser(devUser)
		log.Printf("Dev user configured for poller: %s (ID: %d)", devUser.GitHubUsername, devUser.ID)
	}

	// Start poller in background
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go p.Start(ctx)
	go watcher.Run(ctx)

	// Handle graceful shutdown
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	go func() {
		<-sigChan
		log.Println("Shutting down...")
		if err := watcher.Flush(); err != nil {
			log.Printf("[DEPWATCH] final rollup flush failed: %v", err)
		}
		cancel()
		os.Exit(0)
	}()

	// Start server (blocking)
	if err := srv.Start(); err != nil {
		log.Fatalf("Server failed: %v", err)
	}
}

// startOpenRouterPin routes OpenRouter calls through the provider-preference
// proxy when preferences are configured; a proxy that cannot start is fatal so
// a deployment never runs believing it is pinned when it is not.
func startOpenRouterPin(cfg *config.Config) {
	prefs := openrouterpin.Prefs{Match: cfg.OpenRouterProviderMatch, Order: cfg.OpenRouterProviderOrder, Ignore: cfg.OpenRouterProviderIgnore, Only: cfg.OpenRouterProviderOnly}
	if !prefs.Enabled() {
		return
	}
	upstream := cfg.OpenRouterBaseURL
	if upstream == "" {
		upstream = llm.DefaultOpenRouterBaseURL
	}
	local, _, err := openrouterpin.Start(upstream, prefs)
	if err != nil {
		log.Fatalf("OpenRouter provider preferences: %v", err)
	}
	cfg.OpenRouterBaseURL = local
	log.Printf("[CONFIG] OpenRouter provider preferences for %s*: only=%v order=%v ignore=%v (via %s)", prefs.Match, prefs.Only, prefs.Order, prefs.Ignore, local)
	if len(prefs.Only) == 1 {
		log.Printf("[CONFIG] WARNING: OPENROUTER_PROVIDER_ONLY pins a single provider (%s) with no fallback: rate limits or outages on that provider will fail matching requests", prefs.Only[0])
	}
}

// newDepwatch builds the outbound call watcher, or nil when it is disabled.
// Alerts go to the Slack webhook when one is configured and to the log
// otherwise.
func newDepwatch(cfg *config.Config, database db.Database) *depwatch.Watcher {
	if !cfg.DepwatchEnabled {
		return nil
	}
	rules, err := depwatch.ParseRules(cfg.DepwatchRules)
	if err != nil {
		log.Printf("[DEPWATCH] DEPWATCH_RULES: %v", err)
	}
	store, _ := database.(depwatch.Store)
	var send depwatch.Sender
	if slack := alerts.NewSlack(os.Getenv(alerts.WebhookEnv)); slack != nil {
		send = func(text string) {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				if _, err := slack.Post(ctx, fmt.Sprintf("depwatch:%d", time.Now().UnixNano()), text); err != nil {
					log.Printf("[DEPWATCH] alert not delivered: %v: %s", err, text)
				}
			}()
		}
	}
	return depwatch.New(send, store, rules)
}
