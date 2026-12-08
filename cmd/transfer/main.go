package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	transfermigrations "github.com/donaina/echo/db/transfer"
	"github.com/donaina/echo/internal/platform/caller"
	"github.com/donaina/echo/internal/platform/config"
	"github.com/donaina/echo/internal/platform/httpserver"
	"github.com/donaina/echo/internal/platform/idempotency"
	"github.com/donaina/echo/internal/platform/keys"
	"github.com/donaina/echo/internal/platform/logging"
	"github.com/donaina/echo/internal/platform/migrate"
	"github.com/donaina/echo/internal/platform/natsx"
	"github.com/donaina/echo/internal/platform/outbox"
	"github.com/donaina/echo/internal/platform/postgres"
	"github.com/donaina/echo/internal/platform/telemetry"
	"github.com/donaina/echo/internal/transfer"
	"github.com/donaina/echo/internal/transfer/walletclient"
)

// version is stamped at build time:
// go build -ldflags "-X main.version=$(git describe --always --dirty)".
var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "transfer:", err)
		os.Exit(1)
	}
}

func run() error {
	migrateOnly := flag.Bool("migrate", false, "apply the service's migrations and exit")
	flag.Parse()

	r := config.New(os.LookupEnv)
	cfg, err := config.LoadService(r, "transfer", ":8083", ":9083", "TRANSFER_DATABASE_URL")
	if err != nil {
		return err
	}

	logger := logging.New(os.Stdout, logging.Options{
		Service: "transfer",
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
		if err := migrate.Up(ctx, pool, transfermigrations.Migrations); err != nil {
			return err
		}
		v, err := migrate.Version(ctx, pool)
		if err != nil {
			return err
		}
		logger.Info("migrations applied", "version", v)
		return nil
	}

	if err := migrate.EnsureCurrent(ctx, pool, transfermigrations.Migrations); err != nil {
		return err
	}

	// This service signs its calls to the wallet as itself, carrying the user
	// it acts for. It trusts the gateway, and nobody else, for its own API.
	signingKey := r.Required("TRANSFER_SIGNING_KEY_FILE")
	trustDir := r.Required("TRANSFER_TRUST_DIR")
	natcURL := r.Required("NATS_URL")
	walletURL := r.Required("WALLET_URL")
	internalAddr := r.String("TRANSFER_INTERNAL_ADDR", ":8183")
	if err := r.Err(); err != nil {
		return err
	}

	pair, err := keys.LoadPrivate(signingKey)
	if err != nil {
		return err
	}
	trusted, err := keys.LoadPublicDir(trustDir)
	if err != nil {
		return err
	}
	verifier := caller.NewVerifier(trusted)
	signer := caller.NewSigner("transfer", pair.Private, caller.DefaultTTL)

	wallet, err := walletclient.New(walletURL, signer)
	if err != nil {
		return err
	}

	tel, err := telemetry.Setup(ctx, telemetry.Options{
		Service: "transfer",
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

	nc, js, err := natsx.Connect(ctx, natcURL, "transfer")
	if err != nil {
		return err
	}
	defer nc.Close()

	probes := httpserver.NewProbes(logger)
	probes.Add("postgres", postgres.Ready(pool))
	probes.Add("nats", natsx.Healthy(nc))
	probes.Ready()

	// Article VI: the saga writes its terminal event; this relay is the only
	// thing that publishes it.
	relay := outbox.NewRelay(pool, js, logger, "transfer")
	go relay.Run(ctx)

	store := transfer.NewStore(pool)
	orchestrator := transfer.NewOrchestrator(store, wallet, transfer.NewStubDestination(), logger)
	go orchestrator.Run(ctx)
	go store.ReportStates(ctx, 15*time.Second)

	idemStore := idempotency.NewStore(pool)
	svc := transfer.NewService(store, orchestrator.Wake)
	internal := transfer.NewHandler(svc, verifier, idempotency.NewMiddleware(idemStore, logger))
	go sweep(ctx, logger, idemStore)

	srv := httpserver.New(httpserver.Options{
		Service:         "transfer",
		Addr:            cfg.HTTPAddr,
		InternalAddr:    internalAddr,
		InternalHandler: internal,
		MetricsAddr:     cfg.MetricsAddr,
		Logger:          logger,
		Probes:          probes,
		Metrics:         tel.Metrics,
		Registry:        tel.Registry,
		DrainDelay:      cfg.DrainDelay,
		ShutdownTimeout: cfg.ShutdownTimeout,
	})
	logger.Info("starting",
		"addr", cfg.HTTPAddr, "internal_addr", internalAddr,
		"wallet", walletURL, "metrics_addr", cfg.MetricsAddr)
	return srv.Run(ctx)
}

func sweep(ctx context.Context, logger *slog.Logger, keys *idempotency.Store) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := keys.Sweep(ctx); err != nil {
				logger.Warn("sweep idempotency keys", "err", err)
			}
		}
	}
}
