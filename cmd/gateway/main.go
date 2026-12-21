package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"github.com/redis/go-redis/v9"

	"github.com/donaina/echo/internal/gateway"
	"github.com/donaina/echo/internal/platform/caller"
	"github.com/donaina/echo/internal/platform/config"
	"github.com/donaina/echo/internal/platform/httpserver"
	"github.com/donaina/echo/internal/platform/keys"
	"github.com/donaina/echo/internal/platform/logging"
	"github.com/donaina/echo/internal/platform/telemetry"
)

// version is stamped at build time:
// go build -ldflags "-X main.version=$(git describe --always --dirty)".
var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "gateway:", err)
		os.Exit(1)
	}
}

func run() error {
	flag.Parse()

	r := config.New(os.LookupEnv)
	// No database URL: the gateway holds no money state and no session state
	// that survives a request (Article IX).
	cfg, err := config.LoadService(r, "gateway", ":8080", ":9080", "")
	if err != nil {
		return err
	}

	authURL, err := parseURL(r, "GATEWAY_AUTH_URL")
	if err != nil {
		return err
	}
	walletURL, err := parseURL(r, "GATEWAY_WALLET_URL")
	if err != nil {
		return err
	}
	transferURL, err := parseURL(r, "GATEWAY_TRANSFER_URL")
	if err != nil {
		return err
	}
	notificationURL, err := parseURL(r, "GATEWAY_NOTIFICATION_URL")
	if err != nil {
		return err
	}
	webhookURL, err := parseURL(r, "GATEWAY_WEBHOOK_URL")
	if err != nil {
		return err
	}
	reconURL, err := parseURL(r, "GATEWAY_RECON_URL")
	if err != nil {
		return err
	}
	feedURL, err := parseURL(r, "GATEWAY_FEED_URL")
	if err != nil {
		return err
	}
	jwksURL := r.String("GATEWAY_JWKS_URL", authURL.String()+"/auth/.well-known/jwks.json")
	redisURL := r.Required("GATEWAY_REDIS_URL")
	scale := 1.0
	if raw := r.String("GATEWAY_RATE_LIMIT_SCALE", ""); raw != "" {
		parsed, err := strconv.ParseFloat(raw, 64)
		if err != nil || parsed <= 0 {
			return fmt.Errorf("GATEWAY_RATE_LIMIT_SCALE must be a positive number, got %q", raw)
		}
		scale = parsed
	}
	signingKey := r.Required("GATEWAY_SIGNING_KEY_FILE")
	trustedProxies, err := gateway.ParseTrustedProxies(r.String("GATEWAY_TRUSTED_PROXIES", ""))
	if err != nil {
		return fmt.Errorf("GATEWAY_TRUSTED_PROXIES: %w", err)
	}
	clientIPHeader := r.String("GATEWAY_CLIENT_IP_HEADER", "")
	if err := r.Err(); err != nil {
		return err
	}

	logger := logging.New(os.Stdout, logging.Options{
		Service: "gateway",
		Version: version,
		Env:     cfg.Env,
		Level:   cfg.LogLevel,
		Format:  cfg.LogFormat,
	})
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pair, err := keys.LoadPrivate(signingKey)
	if err != nil {
		return err
	}

	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		return fmt.Errorf("GATEWAY_REDIS_URL: %w", err)
	}
	rdb := redis.NewClient(opts)
	defer rdb.Close()

	tel, err := telemetry.Setup(ctx, telemetry.Options{
		Service: "gateway",
		Version: version,
		Env:     cfg.Env,
	})
	if err != nil {
		return err
	}
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer cancel()
		if err := tel.Shutdown(shutCtx); err != nil {
			logger.Error("telemetry shutdown", "err", err)
		}
	}()

	probes := httpserver.NewProbes(logger)
	probes.Ready()

	handler := gateway.New(gateway.Config{
		Auth:           authURL,
		Wallet:         walletURL,
		Transfer:       transferURL,
		Notification:   notificationURL,
		Webhook:        webhookURL,
		Recon:          reconURL,
		Feed:           feedURL,
		Verifier:       gateway.NewVerifier(jwksURL, nil),
		Limiter:        gateway.NewLimiter(rdb, logger, scale),
		Denylist:       gateway.NewDenylist(rdb),
		Signer:         caller.NewSigner("gateway", pair.Private, caller.DefaultTTL),
		Logger:         logger,
		TrustedProxies: trustedProxies,
		ClientIPHeader: clientIPHeader,
	})

	srv := httpserver.New(httpserver.Options{
		Service:         "gateway",
		Addr:            cfg.HTTPAddr,
		MetricsAddr:     cfg.MetricsAddr,
		Handler:         handler,
		Logger:          logger,
		Probes:          probes,
		Metrics:         tel.Metrics,
		Registry:        tel.Registry,
		DrainDelay:      cfg.DrainDelay,
		ShutdownTimeout: cfg.ShutdownTimeout,
	})
	logger.Info("starting", "addr", cfg.HTTPAddr, "metrics_addr", cfg.MetricsAddr,
		"auth", authURL.String(), "wallet", walletURL.String(),
		"transfer", transferURL.String(), "notification", notificationURL.String(),
		"webhook", webhookURL.String(), "jwks", jwksURL)
	return srv.Run(ctx)
}

func parseURL(r *config.Reader, key string) (*url.URL, error) {
	raw := r.Required(key)
	if raw == "" {
		return nil, fmt.Errorf("%s is required", key)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("%s must be an absolute URL, got %q", key, raw)
	}
	return u, nil
}
