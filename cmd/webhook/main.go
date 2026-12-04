package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	webhookmigrations "github.com/donaina/echo/db/webhook"
	"github.com/donaina/echo/internal/platform/caller"
	"github.com/donaina/echo/internal/platform/config"
	"github.com/donaina/echo/internal/platform/httpserver"
	"github.com/donaina/echo/internal/platform/keys"
	"github.com/donaina/echo/internal/platform/logging"
	"github.com/donaina/echo/internal/platform/migrate"
	"github.com/donaina/echo/internal/platform/natsx"
	"github.com/donaina/echo/internal/platform/postgres"
	"github.com/donaina/echo/internal/platform/telemetry"
	"github.com/donaina/echo/internal/webhook"
)

// version is stamped at build time:
// go build -ldflags "-X main.version=$(git describe --always --dirty)".
var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "webhook:", err)
		os.Exit(1)
	}
}

func run() error {
	migrateOnly := flag.Bool("migrate", false, "apply the service's migrations and exit")
	flag.Parse()

	r := config.New(os.LookupEnv)
	cfg, err := config.LoadService(r, "webhook", ":8085", ":9085", "WEBHOOK_DATABASE_URL")
	if err != nil {
		return err
	}

	logger := logging.New(os.Stdout, logging.Options{
		Service: "webhook",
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
		if err := migrate.Up(ctx, pool, webhookmigrations.Migrations); err != nil {
			return err
		}
		v, err := migrate.Version(ctx, pool)
		if err != nil {
			return err
		}
		logger.Info("migrations applied", "version", v)
		return nil
	}

	if err := migrate.EnsureCurrent(ctx, pool, webhookmigrations.Migrations); err != nil {
		return err
	}

	natcURL := r.Required("NATS_URL")
	secretKey := r.Required("WEBHOOK_SECRET_KEY")
	trustDir := r.Required("WEBHOOK_TRUST_DIR")
	allowPrivate := r.String("WEBHOOK_ALLOW_PRIVATE_HOSTS", "")
	if err := r.Err(); err != nil {
		return err
	}

	cipher, err := webhook.NewCipher(secretKey)
	if err != nil {
		return err
	}
	guard := webhook.NewGuard(strings.Split(allowPrivate, ","))
	trusted, err := keys.LoadPublicDir(trustDir)
	if err != nil {
		return err
	}
	verifier := caller.NewVerifier(trusted)

	store := webhook.NewStore(pool)
	service := webhook.NewService(store, cipher, guard)
	consumerHandler := webhook.NewConsumerHandler(store, logger)
	worker := webhook.NewWorker(store, cipher, guard.Client(10*time.Second), logger)
	go worker.Run(ctx)

	nc, js, err := natsx.Connect(ctx, natcURL, "webhook")
	if err != nil {
		return err
	}
	defer nc.Close()

	consumer := natsx.Consumer{
		Stream:  "PAYMENTS_TRANSFER",
		Durable: webhook.ConsumerName,
		Filter:  "payments.transfer.>",
		Logger:  logger,
	}
	go func() {
		if err := consumer.Subscribe(ctx, js, consumerHandler.Handle); err != nil && ctx.Err() == nil {
			logger.Error("consumer stopped", "err", err)
		}
	}()

	tel, err := telemetry.Setup(ctx, telemetry.Options{
		Service: "webhook",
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
		Service:         "webhook",
		Addr:            cfg.HTTPAddr,
		MetricsAddr:     cfg.MetricsAddr,
		Handler:         webhook.NewHandler(service, verifier),
		Logger:          logger,
		Probes:          probes,
		Metrics:         tel.Metrics,
		Registry:        tel.Registry,
		DrainDelay:      cfg.DrainDelay,
		ShutdownTimeout: cfg.ShutdownTimeout,
	})
	logger.Info("starting", "addr", cfg.HTTPAddr, "metrics_addr", cfg.MetricsAddr)
	return srv.Run(ctx)
}
