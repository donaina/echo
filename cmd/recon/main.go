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

	reconmigrations "github.com/donaina/echo/db/recon"
	"github.com/donaina/echo/internal/platform/caller"
	"github.com/donaina/echo/internal/platform/config"
	"github.com/donaina/echo/internal/platform/httpserver"
	"github.com/donaina/echo/internal/platform/keys"
	"github.com/donaina/echo/internal/platform/logging"
	"github.com/donaina/echo/internal/platform/migrate"
	"github.com/donaina/echo/internal/platform/postgres"
	"github.com/donaina/echo/internal/platform/telemetry"
	"github.com/donaina/echo/internal/recon"
)

// version is stamped at build time:
// go build -ldflags "-X main.version=$(git describe --always --dirty)".
var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "recon:", err)
		os.Exit(1)
	}
}

func run() error {
	migrateOnly := flag.Bool("migrate", false, "apply the service's migrations and exit")
	flag.Parse()

	r := config.New(os.LookupEnv)
	cfg, err := config.LoadService(r, "recon", ":8086", ":9086", "RECON_DATABASE_URL")
	if err != nil {
		return err
	}

	logger := logging.New(os.Stdout, logging.Options{
		Service: "recon",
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
		if err := migrate.Up(ctx, pool, reconmigrations.Migrations); err != nil {
			return err
		}
		v, err := migrate.Version(ctx, pool)
		if err != nil {
			return err
		}
		logger.Info("migrations applied", "version", v)
		return nil
	}

	if err := migrate.EnsureCurrent(ctx, pool, reconmigrations.Migrations); err != nil {
		return err
	}

	signingKey := r.Required("RECON_SIGNING_KEY_FILE")
	trustDir := r.Required("RECON_TRUST_DIR")
	walletURL := r.Required("WALLET_URL")
	statementURL := r.String("RECON_CORE_STATEMENT_URL", "")
	transferURL := r.String("RECON_TRANSFER_URL", "")
	mockDrop := r.String("RECON_MOCK_DROP_REFERENCES", "")
	coreToken := r.String("CORE_TOKEN", "")
	currency := r.String("RECON_CURRENCY", "NGN")
	dailyHour := r.Int("RECON_DAILY_HOUR", 23)
	intradayEvery := r.Duration("RECON_INTRADAY_INTERVAL", 15*time.Minute)
	highValue := r.Int("RECON_HIGH_VALUE_MINOR", 1_000_000)
	if err := r.Err(); err != nil {
		return err
	}

	pair, err := keys.LoadPrivate(signingKey)
	if err != nil {
		return err
	}
	signer := caller.NewSigner("recon", pair.Private, caller.DefaultTTL)
	trusted, err := keys.LoadPublicDir(trustDir)
	if err != nil {
		return err
	}
	verifier := caller.NewVerifier(trusted)

	payments, err := recon.NewWalletClient(walletURL, signer)
	if err != nil {
		return err
	}
	var statement recon.Statement
	if statementURL == "" {
		// No core configured: the local stack reconciles against a mock that
		// mirrors the postings, so a clean day has no breaks.
		logger.Warn("RECON_CORE_STATEMENT_URL is empty: using the mock statement source")
		mock := recon.NewMockStatement(payments)
		if mockDrop != "" {
			// A game day: the mock core "loses" the references named here, so
			// the next run finds a real break.
			mock.Drop(strings.Split(mockDrop, ",")...)
			logger.Warn("mock core is dropping references", "patterns", mockDrop)
		}
		statement = mock
	} else {
		statement, err = recon.NewHTTPStatement(statementURL, coreToken)
		if err != nil {
			return err
		}
	}

	store := recon.NewStore(pool)
	svc := recon.NewService(store, payments, statement)

	railOn := false
	if transferURL != "" {
		cycles, err := recon.NewTransferClient(transferURL, signer)
		if err != nil {
			return err
		}
		railLedger, err := recon.NewWalletRail(walletURL, signer)
		if err != nil {
			return err
		}
		svc.WithRail(cycles, railLedger)
		railOn = true
	}

	scheduler := recon.NewScheduler(svc, logger)
	scheduler.Currency = currency
	scheduler.DailyHourUTC = dailyHour
	scheduler.IntradayEvery = intradayEvery
	scheduler.HighValueMinor = int64(highValue)
	scheduler.Rail = railOn
	go scheduler.Run(ctx)

	tel, err := telemetry.Setup(ctx, telemetry.Options{
		Service: "recon",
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

	srv := httpserver.New(httpserver.Options{
		Service:         "recon",
		Addr:            cfg.HTTPAddr,
		MetricsAddr:     cfg.MetricsAddr,
		Handler:         recon.NewHandler(svc, verifier),
		Logger:          logger,
		Probes:          probes,
		Metrics:         tel.Metrics,
		Registry:        tel.Registry,
		DrainDelay:      cfg.DrainDelay,
		ShutdownTimeout: cfg.ShutdownTimeout,
	})
	logger.Info("starting", "addr", cfg.HTTPAddr, "metrics_addr", cfg.MetricsAddr,
		"daily_hour_utc", dailyHour, "intraday", intradayEvery.String())
	return srv.Run(ctx)
}
