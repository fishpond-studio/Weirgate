package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
	// Embed the IANA timezone database so time_window rules work on hosts
	// without system zoneinfo (e.g. Windows).
	_ "time/tzdata"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/config"
	"github.com/fishpond-studio/Weirgate/internal/cryptox"
	"github.com/fishpond-studio/Weirgate/internal/httpapi"
	"github.com/fishpond-studio/Weirgate/internal/metrics"
	"github.com/fishpond-studio/Weirgate/internal/relay"
	"github.com/fishpond-studio/Weirgate/internal/rules"
	"github.com/fishpond-studio/Weirgate/internal/store/postgres"
	"github.com/fishpond-studio/Weirgate/internal/store/redisstore"
	"github.com/fishpond-studio/Weirgate/internal/usage"
	"github.com/fishpond-studio/Weirgate/internal/webdist"
	"github.com/fishpond-studio/Weirgate/migrations"
)

var version = "dev"

func main() {
	healthCheck := flag.Bool("health-check", false, "probe /health and exit")
	flag.Parse()

	if *healthCheck {
		os.Exit(runHealthCheck())
	}

	if err := run(); err != nil {
		slog.Error("startup failed", "err", err)
		os.Exit(1)
	}
}

func run() error {
	env, err := config.LoadEnv()
	if err != nil {
		return err
	}

	logger := newLogger(env)
	slog.SetDefault(logger)
	startedAt := time.Now()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	db, err := postgres.Open(ctx, env.DBDSN)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	if err := postgres.Migrate(ctx, db, migrations.FS()); err != nil {
		return err
	}

	rdb, err := redisstore.Open(ctx, env.RedisAddr, env.RedisPass, env.RedisDB)
	if err != nil {
		return err
	}
	defer func() { _ = rdb.Close() }()

	store := postgres.NewStore(db)
	sessions := auth.NewSessionManager(redisstore.NewSessionStore(rdb), env.SessionSecret, env.SessionTTL())
	authenticator := auth.NewAuthenticator(store)

	settings := config.NewManager(store)
	if err := settings.Reload(ctx); err != nil {
		// Missing or invalid rows are not fatal: defaults keep the gateway up.
		logger.Warn("settings load failed, using defaults", "err", err)
	}
	go settings.Run(ctx, 30*time.Second)

	// Redis backs the limiter; the local limiter is used when Redis fails.
	limiter := httpapi.NewFallbackLimiter(redisstore.NewSessionStore(rdb), httpapi.NewLocalLimiter())
	reg := metrics.New()

	rateCfg := httpapi.RateLimitConfig{
		Settings: settings.Get,
		Now:      time.Now,
		OnReject: func(scope string) { reg.RateLimited.WithLabelValues(scope).Inc() },
	}

	oidcClient := &httpapi.OIDCClient{
		Issuer:        env.OIDCIssuerURL,
		ClientID:      env.OIDCClientID,
		ClientSecret:  env.OIDCClientSecret,
		RedirectURL:   env.OIDCRedirectURL,
		Scopes:        env.OIDCScopes,
		SecureCookies: strings.HasPrefix(env.PublicBaseURL, "https://"),
		States:        redisstore.NewLoginStateStore(rdb),
	}

	authHandler := &httpapi.AuthHandler{
		Users:          store,
		OIDC:           oidcClient,
		Session:        sessions,
		BootstrapEmail: env.BootstrapAdminEmail,
	}

	cipher, err := cryptox.NewCipher(env.EncryptionKey)
	if err != nil {
		return err
	}

	channelCache := channel.NewManager(store, cipher, logger)
	_ = channelCache.Rebuild(ctx)
	cacheCtx, cancelCache := context.WithCancel(ctx)
	defer cancelCache()
	go channelCache.Run(cacheCtx, 30*time.Second)

	ruleEngine := rules.NewEngine(rules.Config{
		Redis:      rdb.Client,
		Metrics:    reg,
		Logger:     logger,
		StaleAfter: settings.Get().Rules.UsageSnapshotStaleAfter.Std(),
	})

	dataDir := resolveDataDir(env.DataDir, logger)
	// Expose the probe result so monitoring can alert on a lost fallback
	// (§6.2): the error log alone is invisible without log infrastructure.
	reg.SetDataDirWritable(dataDir != "")

	aggregator := usage.NewAggregator(store, logger, reg, nil)
	recorder := usage.NewRecorder(store, usage.RecorderOptions{
		BatchSize:     func() int { return settings.Get().Usage.BatchSize },
		FlushInterval: func() time.Duration { return settings.Get().Usage.FlushInterval.Std() },
		FallbackDir:   dataDir,
		OnRecovered:   aggregator.AggregateRange,
		Logger:        logger,
		Metrics:       reg,
	})
	recorder.RecoverFallback(ctx)

	usageProvider := usage.NewProvider(store, channelCache.Get, logger, reg, nil)
	ruleEngine.SetUsageProvider(usageProvider)

	partitions := usage.NewPartitionManager(store, func() int { return settings.Get().Usage.RetainDays }, logger, nil)
	partitions.Ensure(ctx)
	health := usage.NewHealthSnapshot(store, ruleEngine, func() time.Duration { return settings.Get().Channel.HealthWindow.Std() }, logger, nil)

	usageCtx, cancelUsage := context.WithCancel(context.Background())
	defer cancelUsage()
	var usageJobs sync.WaitGroup
	usageJobs.Add(4)
	go func() {
		defer usageJobs.Done()
		usageProvider.Run(usageCtx, func() time.Duration { return settings.Get().Rules.UsageSnapshotInterval.Std() })
	}()
	go func() { defer usageJobs.Done(); aggregator.Run(usageCtx) }()
	go func() { defer usageJobs.Done(); partitions.Run(usageCtx) }()
	go func() { defer usageJobs.Done(); health.Run(usageCtx) }()

	// The recorder shuts down separately so completed requests can still
	// enqueue during the HTTP drain; it is flushed after srv.Shutdown.
	recorderCtx, cancelRecorder := context.WithCancel(context.Background())
	defer cancelRecorder()
	recorderDone := make(chan struct{})
	go func() { defer close(recorderDone); recorder.Run(recorderCtx) }()

	rly := relay.New(relay.Config{
		Cache:       channelCache.Get,
		Settings:    settings.Get,
		Rules:       relay.NewRuleEngineAdapter(ruleEngine),
		Recorder:    usage.RelayRecorder{Recorder: recorder},
		Logger:      logger,
		Disabler:    store,
		NotifyCache: channelCache.NotifyChange,
	})

	handler := httpapi.NewRouter(httpapi.RouterConfig{
		Health: &httpapi.HealthHandler{
			DB:        store,
			Redis:     rdb,
			CacheAge:  channelCache.Age,
			Version:   version,
			StartedAt: startedAt,
		},
		Auth: authHandler,
		AI: &httpapi.AIHandler{
			Models:       store,
			Relay:        rly,
			TrustedProxy: env.TrustProxy,
		},
		Channel: &httpapi.ChannelHandler{
			Channels:  store,
			Cipher:    cipher,
			Decrypter: cipher,
			Tester:    rly,
			Cache:     channelCache,
			Models:    store,
			Health:    health,
		},
		Rule: &httpapi.RuleHandler{
			Rules:    store,
			Channels: store,
			Cache:    channelCache,
		},
		Usage:             &httpapi.UsageHandler{Usage: store, Models: store, Settings: settings.Get},
		Token:             &httpapi.TokenHandler{Tokens: store},
		User:              &httpapi.UserHandler{Users: store},
		Setting:           &httpapi.SettingsHandler{Settings: store, Config: settings},
		Audit:             &httpapi.AuditHandler{Audit: store},
		SessionMiddleware: httpapi.SessionMiddleware(sessions, store),
		TokenMiddleware:   httpapi.AuthMiddleware(authenticator),
		TokenRateLimit:    httpapi.RateLimitByToken(limiter, rateCfg),
		SessionRateLimit:  httpapi.RateLimitBySession(limiter, rateCfg),
		LoginRateLimit:    httpapi.RateLimitLogin(limiter, rateCfg, env.TrustProxy),
		PublicOrigin:      env.PublicBaseURL,
		Static:            staticHandler(),
		Metrics:           reg.Handler(),
	})

	handler = httpapi.Chain(handler,
		httpapi.Recovery(logger),
		httpapi.RequestID,
		httpapi.Metrics(reg),
		httpapi.AccessLog(logger),
	)
	var activeRequests activeTracker
	handler = trackActive(&activeRequests, handler)

	srv := &http.Server{
		Addr:              env.HTTPAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("gateway listening", "addr", env.HTTPAddr, "version", version)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	select {
	case err := <-errCh:
		return err
	case <-sigCh:
		logger.Info("shutting down")
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("http shutdown", "err", err)
	}

	// Shutdown's deadline does not terminate active handlers; wait for their
	// final Enqueue before stopping the recorder so no completed request is
	// lost, then flush the queue. On grace expiry srv.Close cancels the
	// remaining handlers' contexts, followed by a second bounded drain.
	stopRecorderAfterHandlers(&activeRequests, 5*time.Second, func() { _ = srv.Close() }, cancelRecorder, logger)
	<-recorderDone
	cancelUsage()
	usageJobs.Wait()

	cancel()
	logger.Info("shutdown complete")
	return nil
}

// resolveDataDir prefers the configured directory; when it cannot be created
// or written to (e.g. non-root local runs, or a bind mount owned by another
// user) it falls back to ./data so usage fallback still works instead of
// silently losing batches. MkdirAll reports success for an existing directory
// regardless of permissions, so writability is probed explicitly: a mis-owned
// mount must surface at startup, not at the first fallback write.
func resolveDataDir(dir string, logger *slog.Logger) string {
	if err := os.MkdirAll(dir, 0o755); err == nil && dirWritable(dir) {
		return dir
	}
	fallback := "data"
	if err := os.MkdirAll(fallback, 0o755); err != nil {
		logger.Error("no usable data dir, usage fallback disabled", "configured", dir, "err", err)
		return ""
	}
	if !dirWritable(fallback) {
		logger.Error("no usable data dir, usage fallback disabled", "configured", dir, "fallback", fallback)
		return ""
	}
	logger.Warn("data dir not writable, using ./data", "configured", dir)
	return fallback
}

// dirWritable reports whether the current user can create files in dir,
// catching ownership problems MkdirAll ignores on existing directories.
func dirWritable(dir string) bool {
	f, err := os.CreateTemp(dir, ".weirgate-writable-*")
	if err != nil {
		return false
	}
	_ = f.Close()
	_ = os.Remove(f.Name())
	return true
}

// staticHandler serves the embedded frontend build when present.
func staticHandler() http.Handler {
	dist := webdist.FS()
	if _, err := fs.Stat(dist, "index.html"); err != nil {
		// No frontend built yet; keep API-only mode.
		return nil
	}
	return httpapi.StaticHandler(dist)
}

func newLogger(env *config.Env) *slog.Logger {
	level := slog.LevelInfo
	switch env.LogLevel {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}

	opts := &slog.HandlerOptions{Level: level}
	var h slog.Handler
	if env.LogFormat == "text" {
		h = slog.NewTextHandler(os.Stdout, opts)
	} else {
		h = slog.NewJSONHandler(os.Stdout, opts)
	}
	return slog.New(h)
}

func runHealthCheck() int {
	addr := os.Getenv("WEIRGATE_HTTP_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + addr + "/health")
	if err != nil {
		fmt.Fprintf(os.Stderr, "health check failed: %v\n", err)
		return 1
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "health check status %d\n", resp.StatusCode)
		return 1
	}
	return 0
}
