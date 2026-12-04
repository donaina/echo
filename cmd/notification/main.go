package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	notificationmigrations "github.com/donaina/echo/db/notification"
	"github.com/donaina/echo/internal/notification"
	"github.com/donaina/echo/internal/notification/authclient"
	"github.com/donaina/echo/internal/platform/caller"
	"github.com/donaina/echo/internal/platform/config"
	"github.com/donaina/echo/internal/platform/httpserver"
	"github.com/donaina/echo/internal/platform/keys"
	"github.com/donaina/echo/internal/platform/logging"
	"github.com/donaina/echo/internal/platform/migrate"
	"github.com/donaina/echo/internal/platform/natsx"
	"github.com/donaina/echo/internal/platform/postgres"
	"github.com/donaina/echo/internal/platform/telemetry"
)

// version is stamped at build time:
// go build -ldflags "-X main.version=$(git describe --always --dirty)".
var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "notification:", err)
		os.Exit(1)
	}
}

func run() error {
	migrateOnly := flag.Bool("migrate", false, "apply the service's migrations and exit")
	flag.Parse()

	r := config.New(os.LookupEnv)
	cfg, err := config.LoadService(r, "notification", ":8084", ":9084", "NOTIFICATION_DATABASE_URL")
	if err != nil {
		return err
	}

	logger := logging.New(os.Stdout, logging.Options{
		Service: "notification",
		Version: version,
		Env:     cfg.Env,
		Level:   cfg.LogLevel,
		Format:  cfg.LogFormat,
	})
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := postgres.NewPool(ctx, cfg.DatabaseURL, cfg.MaxConns)
	if err != nil {
		return err
	}
	defer pool.Close()

	if *migrateOnly {
		if err := migrate.Up(ctx, pool, notificationmigrations.Migrations); err != nil {
			return err
		}
		v, err := migrate.Version(ctx, pool)
		if err != nil {
			return err
		}
		logger.Info("migrations applied", "version", v)
		return nil
	}

	if err := migrate.EnsureCurrent(ctx, pool, notificationmigrations.Migrations); err != nil {
		return err
	}

	// Templates are proved at startup: a missing parameter is a failure here,
	// never a half-rendered message to a customer.
	if err := notification.Load(); err != nil {
		return err
	}

	natcURL := r.Required("NATS_URL")
	authURL := r.Required("AUTH_URL")
	signingKey := r.Required("NOTIFICATION_SIGNING_KEY_FILE")
	trustDir := r.Required("NOTIFICATION_TRUST_DIR")
	providerName := r.String("NOTIFICATION_PROVIDER", "file")
	messageDir := r.String("NOTIFICATION_MESSAGE_DIR", ".run/mail")
	smtpAddr := r.String("NOTIFICATION_SMTP_ADDR", "localhost:1025")
	smtpFrom := r.String("NOTIFICATION_SMTP_FROM", "Echo <no-reply@echo.local>")
	smtpUser := r.String("NOTIFICATION_SMTP_USER", "")
	smtpPassword := r.String("NOTIFICATION_SMTP_PASSWORD", "")
	if err := r.Err(); err != nil {
		return err
	}

	var provider notification.Provider
	switch providerName {
	case "file":
		provider, err = notification.NewFileProvider(messageDir, logger)
		if err != nil {
			return err
		}
	case "smtp":
		provider = notification.NewSMTPProvider(smtpAddr, smtpFrom, smtpUser, smtpPassword)
	default:
		return fmt.Errorf("NOTIFICATION_PROVIDER must be file or smtp, got %q", providerName)
	}

	pair, err := keys.LoadPrivate(signingKey)
	if err != nil {
		return err
	}
	signer := caller.NewSigner("notification", pair.Private, caller.DefaultTTL)
	trusted, err := keys.LoadPublicDir(trustDir)
	if err != nil {
		return err
	}
	verifier := caller.NewVerifier(trusted)

	users, err := authclient.New(authURL, signer)
	if err != nil {
		return err
	}

	store := notification.NewStore(pool)
	handler := notification.NewHandler(store, logger)
	worker := notification.NewWorker(store, provider, users, logger)
	go worker.Run(ctx)

	nc, js, err := natsx.Connect(ctx, natcURL, "notification")
	if err != nil {
		return err
	}
	defer nc.Close()

	consumer := natsx.Consumer{
		Stream:  "PAYMENTS_TRANSFER",
		Durable: notification.ConsumerName,
		Filter:  "payments.transfer.>",
		Logger:  logger,
	}
	go func() {
		if err := consumer.Subscribe(ctx, js, handler.Handle); err != nil && ctx.Err() == nil {
			logger.Error("consumer stopped", "err", err)
		}
	}()

	tel, err := telemetry.Setup(ctx, telemetry.Options{
		Service: "notification",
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
	probes.Add("postgres", postgres.Ready(pool))
	probes.Add("nats", natsx.Healthy(nc))
	probes.Ready()

	srv := httpserver.New(httpserver.Options{
		Service:         "notification",
		Addr:            cfg.HTTPAddr,
		MetricsAddr:     cfg.MetricsAddr,
		Handler:         notification.NewHTTPHandler(store, verifier),
		Logger:          logger,
		Probes:          probes,
		Metrics:         tel.Metrics,
		Registry:        tel.Registry,
		DrainDelay:      cfg.DrainDelay,
		ShutdownTimeout: cfg.ShutdownTimeout,
	})
	logger.Info("starting", "addr", cfg.HTTPAddr, "metrics_addr", cfg.MetricsAddr,
		"provider", provider.Name())
	return srv.Run(ctx)
}
