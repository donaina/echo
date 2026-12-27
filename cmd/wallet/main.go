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

	walletmigrations "github.com/donaina/echo/db/wallet"
	"github.com/donaina/echo/internal/platform/caller"
	"github.com/donaina/echo/internal/platform/config"
	"github.com/donaina/echo/internal/platform/httpserver"
	"github.com/donaina/echo/internal/platform/idempotency"
	"github.com/donaina/echo/internal/platform/keys"
	"github.com/donaina/echo/internal/platform/logging"
	"github.com/donaina/echo/internal/platform/migrate"
	"github.com/donaina/echo/internal/platform/postgres"
	"github.com/donaina/echo/internal/platform/telemetry"
	"github.com/donaina/echo/internal/wallet"
	"github.com/donaina/echo/internal/wallet/posting"
)

// version is stamped at build time:
// go build -ldflags "-X main.version=$(git describe --always --dirty)".
var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "wallet:", err)
		os.Exit(1)
	}
}

func run() error {
	migrateOnly := flag.Bool("migrate", false, "apply the service's migrations and exit")
	flag.Parse()

	r := config.New(os.LookupEnv)
	cfg, err := config.LoadService(r, "wallet", ":8082", ":9082", "WALLET_DATABASE_URL")
	if err != nil {
		return err
	}

	logger := logging.New(os.Stdout, logging.Options{
		Service: "wallet",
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
		if err := migrate.Up(ctx, pool, walletmigrations.Migrations); err != nil {
			return err
		}
		v, err := migrate.Version(ctx, pool)
		if err != nil {
			return err
		}
		logger.Info("migrations applied", "version", v)
		return nil
	}

	// A service refuses to serve a database older than the code it ships with.
	if err := migrate.EnsureCurrent(ctx, pool, walletmigrations.Migrations); err != nil {
		return err
	}

	// The internal API accepts only callers whose signature verifies against
	// a key in the trust directory: the gateway, and the transfer service.
	trustDir := r.Required("WALLET_TRUST_DIR")
	internalAddr := r.String("WALLET_INTERNAL_ADDR", ":8182")
	if err := r.Err(); err != nil {
		return err
	}
	trusted, err := keys.LoadPublicDir(trustDir)
	if err != nil {
		return err
	}
	verifier := caller.NewVerifier(trusted)

	tel, err := telemetry.Setup(ctx, telemetry.Options{
		Service: "wallet",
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
	probes.Ready()

	// The public port serves health and nothing else until Stage 4. The money
	// API lives on the internal port, behind the service token.
	statementsDir := r.String("WALLET_STATEMENTS_DIR", ".run/statements")
	store := wallet.NewStore(pool).WithStatementsDir(statementsDir)
	svc := wallet.NewService(store)

	// The core's edge. The mock is the local stack; the HTTP adapter speaks
	// the contract in reference/api.md, which a real core wraps.
	coreMode := r.String("CORE_MODE", "mock")
	var poster posting.Poster
	switch coreMode {
	case "mock":
		poster = posting.NewMock()
	case "http":
		coreURL := r.Required("CORE_URL")
		coreToken := r.String("CORE_TOKEN", "")
		if err := r.Err(); err != nil {
			return err
		}
		poster, err = posting.NewHTTP(coreURL, coreToken, 10*time.Second)
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("CORE_MODE must be mock or http, got %q", coreMode)
	}
	svc.WithCore(poster)
	posterWorker := wallet.NewPostingWorker(store, poster, logger)
	go posterWorker.Run(ctx)
	idemStore := idempotency.NewStore(pool)
	internal := wallet.NewHandler(svc, verifier, idempotency.NewMiddleware(idemStore, logger))

	// Housekeeping: expired idempotency keys, holds whose saga died, the
	// checkpoints derivation uses, and the integrity job that deletes a
	// checkpoint that disagrees with the entries.
	checkpointEvery := r.Duration("WALLET_CHECKPOINT_INTERVAL", 10*time.Minute)
	integrityEvery := r.Duration("WALLET_INTEGRITY_INTERVAL", time.Hour)
	if err := r.Err(); err != nil {
		return err
	}
	go sweep(ctx, logger, store, idemStore, checkpointEvery, integrityEvery)

	srv := httpserver.New(httpserver.Options{
		Service:         "wallet",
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
		"addr", cfg.HTTPAddr, "internal_addr", internalAddr, "metrics_addr", cfg.MetricsAddr)
	return srv.Run(ctx)
}

func sweep(ctx context.Context, logger *slog.Logger, store *wallet.Store, keys *idempotency.Store,
	checkpointEvery, integrityEvery time.Duration) {
	minute := time.NewTicker(time.Minute)
	defer minute.Stop()
	checkpoints := time.NewTicker(checkpointEvery)
	defer checkpoints.Stop()
	integrity := time.NewTicker(integrityEvery)
	defer integrity.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-minute.C:
			if n, err := store.ExpireHolds(ctx); err != nil {
				logger.Warn("expire holds", "err", err)
			} else if n > 0 {
				logger.Info("expired holds", "count", n)
			}
			if err := store.ReportSuspense(ctx); err != nil {
				logger.Warn("report suspense credits", "err", err)
			}
			if err := store.ReportPostings(ctx); err != nil {
				logger.Warn("report postings", "err", err)
			}
			if _, err := keys.Sweep(ctx); err != nil {
				logger.Warn("sweep idempotency keys", "err", err)
			}
		case <-checkpoints.C:
			// A checkpoint is a cache with an expiry: refresh it before the
			// lag it covers grows the derivation cost back up.
			n, err := store.CheckpointDue(ctx, checkpointEvery, 200)
			if err != nil {
				logger.Warn("create checkpoints", "err", err)
			} else if n > 0 {
				logger.Info("checkpoints written", "count", n)
			}
		case <-integrity.C:
			checked, breaks, err := store.IntegritySweep(ctx, 200)
			if err != nil {
				logger.Warn("integrity sweep", "err", err)
			} else {
				logger.Info("integrity sweep", "checked", checked, "breaks", breaks)
			}
		}
	}
}
