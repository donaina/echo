package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	feedmigrations "github.com/donaina/echo/db/feed"
	"github.com/donaina/echo/internal/feed"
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
		fmt.Fprintln(os.Stderr, "feed:", err)
		os.Exit(1)
	}
}

func run() error {
	migrateOnly := flag.Bool("migrate", false, "apply the service's migrations and exit")
	flag.Parse()

	r := config.New(os.LookupEnv)
	cfg, err := config.LoadService(r, "feed", ":8087", ":9087", "FEED_DATABASE_URL")
	if err != nil {
		return err
	}

	logger := logging.New(os.Stdout, logging.Options{
		Service: "feed", Version: version, Env: cfg.Env,
		Level: cfg.LogLevel, Format: cfg.LogFormat,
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
		if err := migrate.Up(ctx, pool, feedmigrations.Migrations); err != nil {
			return err
		}
		v, err := migrate.Version(ctx, pool)
		if err != nil {
			return err
		}
		logger.Info("migrations applied", "version", v)
		return nil
	}

	if err := migrate.EnsureCurrent(ctx, pool, feedmigrations.Migrations); err != nil {
		return err
	}

	natcURL := r.Required("NATS_URL")
	trustDir := r.Required("FEED_TRUST_DIR")
	if err := r.Err(); err != nil {
		return err
	}

	trusted, err := keys.LoadPublicDir(trustDir)
	if err != nil {
		return err
	}
	verifier := caller.NewVerifier(trusted)

	store := feed.NewStore(pool)
	nc, js, err := natsx.Connect(ctx, natcURL, "feed")
	if err != nil {
		return err
	}
	defer nc.Close()

	// One durable consumer per stream: a projection is allowed to lag, but it
	// must never skip a stream it subscribes to.
	consumers := []natsx.Consumer{
		{Stream: "PAYMENTS_TRANSFER", Durable: feed.TransferConsumer, Filter: "payments.transfer.>", Logger: logger},
		{Stream: "PAYMENTS_WALLET", Durable: feed.WalletConsumer, Filter: "payments.wallet.>", Logger: logger},
	}
	for _, consumer := range consumers {
		handler := feed.NewConsumerHandler(store, consumer.Durable, logger)
		go func(c natsx.Consumer, h *feed.Handler) {
			if err := c.Subscribe(ctx, js, h.Handle); err != nil && !errors.Is(err, context.Canceled) && ctx.Err() == nil {
				logger.Error("consumer stopped", "durable", c.Durable, "err", err)
			}
		}(consumer, handler)
	}

	tel, err := telemetry.Setup(ctx, telemetry.Options{Service: "feed", Version: version, Env: cfg.Env})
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
		Service: "feed", Addr: cfg.HTTPAddr, MetricsAddr: cfg.MetricsAddr,
		Handler: feed.NewHTTPHandler(store, verifier),
		Logger:  logger, Probes: probes, Metrics: tel.Metrics, Registry: tel.Registry,
		DrainDelay: cfg.DrainDelay, ShutdownTimeout: cfg.ShutdownTimeout,
	})
	logger.Info("starting", "addr", cfg.HTTPAddr, "metrics_addr", cfg.MetricsAddr)
	return srv.Run(ctx)
}
