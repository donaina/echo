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

	authmigrations "github.com/donaina/echo/db/auth"
	"github.com/donaina/echo/internal/auth"
	"github.com/donaina/echo/internal/platform/caller"
	"github.com/donaina/echo/internal/platform/config"
	"github.com/donaina/echo/internal/platform/httpserver"
	"github.com/donaina/echo/internal/platform/keys"
	"github.com/donaina/echo/internal/platform/logging"
	"github.com/donaina/echo/internal/platform/migrate"
	"github.com/donaina/echo/internal/platform/postgres"
	"github.com/donaina/echo/internal/platform/telemetry"
	"github.com/redis/go-redis/v9"
)

// version is stamped at build time:
// go build -ldflags "-X main.version=$(git describe --always --dirty)".
var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "auth:", err)
		os.Exit(1)
	}
}

func run() error {
	migrateOnly := flag.Bool("migrate", false, "apply the service's migrations and exit")
	seedOperator := flag.Bool("seed-operator", false,
		"create the operator account named by AUTH_OPERATOR_EMAIL and AUTH_OPERATOR_PASSWORD")
	flag.Parse()

	r := config.New(os.LookupEnv)
	cfg, err := config.LoadService(r, "auth", ":8081", ":9081", "AUTH_DATABASE_URL")
	if err != nil {
		return err
	}
	logger := logging.New(os.Stdout, logging.Options{
		Service: "auth",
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
		if err := migrate.Up(ctx, pool, authmigrations.Migrations); err != nil {
			return err
		}
		v, err := migrate.Version(ctx, pool)
		if err != nil {
			return err
		}
		logger.Info("migrations applied", "version", v)
		return nil
	}

	if err := migrate.EnsureCurrent(ctx, pool, authmigrations.Migrations); err != nil {
		return err
	}

	// Runtime configuration is read only once the service is actually
	// serving: a migration run needs the database and nothing else.
	signingKey := r.Required("AUTH_SIGNING_KEY_FILE")
	publishedDir := r.String("AUTH_PUBLIC_KEYS_DIR", "")
	trustDir := r.String("AUTH_TRUST_DIR", "")
	redisURL := r.Required("AUTH_REDIS_URL")
	var operatorEmail, operatorPassword string
	if *seedOperator {
		operatorEmail = r.Required("AUTH_OPERATOR_EMAIL")
		operatorPassword = r.Required("AUTH_OPERATOR_PASSWORD")
	}
	if err := r.Err(); err != nil {
		return err
	}

	keyset, err := auth.LoadKeyset(signingKey, publishedDir)
	if err != nil {
		return err
	}

	var verifier *caller.Verifier
	if trustDir != "" {
		trusted, err := keys.LoadPublicDir(trustDir)
		if err != nil {
			return err
		}
		if err := keyset.RejectCallerKeys(trusted); err != nil {
			return fmt.Errorf("AUTH_PUBLIC_KEYS_DIR: %w", err)
		}
		verifier = caller.NewVerifier(trusted)
	}

	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		return fmt.Errorf("AUTH_REDIS_URL: %w", err)
	}
	rdb := redis.NewClient(opts)
	defer rdb.Close()

	svc := auth.NewService(auth.NewStore(pool), keyset, auth.NewDenylist(rdb))

	if *seedOperator {
		user, err := svc.CreateOperator(ctx, operatorEmail, operatorPassword)
		if errors.Is(err, auth.ErrEmailTaken) {
			logger.Info("operator already exists", "email", operatorEmail)
			return nil
		}
		if err != nil {
			return fmt.Errorf("seed operator: %w", err)
		}
		logger.Info("operator created", "user", user.ID, "email", user.Email)
		return nil
	}

	tel, err := telemetry.Setup(ctx, telemetry.Options{
		Service: "auth",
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
		Service:         "auth",
		Addr:            cfg.HTTPAddr,
		MetricsAddr:     cfg.MetricsAddr,
		Handler:         auth.NewHandler(svc, verifier),
		Logger:          logger,
		Probes:          probes,
		Metrics:         tel.Metrics,
		Registry:        tel.Registry,
		DrainDelay:      cfg.DrainDelay,
		ShutdownTimeout: cfg.ShutdownTimeout,
	})
	logger.Info("starting", "addr", cfg.HTTPAddr, "metrics_addr", cfg.MetricsAddr,
		"kid", keyset.KID())
	return srv.Run(ctx)
}
