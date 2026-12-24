package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/joho/godotenv"
	"github.com/sirupsen/logrus"

	"github.com/Ritik-The-Dev/stocky-backend/internal/config"
	"github.com/Ritik-The-Dev/stocky-backend/internal/db"
	"github.com/Ritik-The-Dev/stocky-backend/internal/httpapi"
	"github.com/Ritik-The-Dev/stocky-backend/internal/pricing"
	"github.com/Ritik-The-Dev/stocky-backend/internal/service"
)

func main() {
	// Load .env if present; real environment variables always win.
	_ = godotenv.Load()

	cfg, err := config.Load()
	if err != nil {
		stdlog := logrus.New()
		stdlog.WithError(err).Fatal("invalid configuration")
	}

	log := newLogger(cfg)
	gin.SetMode(cfg.GinMode)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := db.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		log.WithError(err).Fatal("could not connect to PostgreSQL")
	}
	defer pool.Close()

	if err := db.Migrate(ctx, pool); err != nil {
		log.WithError(err).Fatal("database migration failed")
	}
	log.Info("database migrations applied")

	provider := pricing.NewRandomProvider(cfg.PriceFailureRate)
	svc := service.New(service.Options{
		Pool:            pool,
		Logger:          log,
		Provider:        provider,
		ProviderTimeout: cfg.PriceProviderTimeout,
		StaleAfter:      cfg.PriceStaleAfter,
		Clock:           time.Now,
	})
	refresher := pricing.NewRefresher(pool, provider, log, cfg.PriceProviderTimeout, time.Now)

	// Hourly job: refresh prices, then persist one valuation snapshot per user.
	runCycle := func(cycleCtx context.Context) {
		summary, err := refresher.RefreshPrices(cycleCtx)
		if err != nil {
			log.WithError(err).Error("price refresh cycle failed")
		} else if !summary.Skipped {
			log.WithFields(logrus.Fields{
				"symbolsTried":   summary.SymbolsTried,
				"symbolsUpdated": summary.SymbolsUpdated,
				"symbolsFailed":  summary.SymbolsFailed,
			}).Info("price refresh cycle finished")
		}

		// Also recalculate when some symbols failed: last known prices are reused
		// and flagged stale, so valuations remain available during downtime.
		stored, vErr := svc.RecalculateValuations(cycleCtx)
		if vErr != nil {
			log.WithError(vErr).Error("portfolio valuation cycle failed")
		} else {
			log.WithField("snapshotsStored", stored).Info("portfolio valuation snapshots updated")
		}
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		runScheduler(ctx, cfg.PriceRefreshInterval, log, runCycle)
	}()

	router := httpapi.NewRouter(svc, log, cfg.APIKey)
	server := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           router,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      35 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	serverErr := make(chan error, 1)
	go func() {
		log.WithFields(logrus.Fields{
			"port":                 cfg.Port,
			"priceRefreshInterval": cfg.PriceRefreshInterval.String(),
			"priceStaleAfter":      cfg.PriceStaleAfter.String(),
		}).Info("Stocky backend listening")
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	select {
	case <-ctx.Done():
		log.Info("shutdown signal received")
	case err := <-serverErr:
		log.WithError(err).Error("http server failed")
		stop()
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.WithError(err).Warn("graceful http shutdown did not complete")
	}
	wg.Wait()
	log.Info("shutdown complete")
}

func newLogger(cfg config.Config) *logrus.Logger {
	log := logrus.New()
	log.SetOutput(os.Stdout)

	level, err := logrus.ParseLevel(strings.ToLower(cfg.LogLevel))
	if err != nil {
		level = logrus.InfoLevel
	}
	log.SetLevel(level)

	if strings.EqualFold(cfg.LogFormat, "json") {
		log.SetFormatter(&logrus.JSONFormatter{TimestampFormat: time.RFC3339})
	} else {
		log.SetFormatter(&logrus.TextFormatter{
			FullTimestamp:   true,
			TimestampFormat: time.RFC3339,
			DisableColors:   true,
		})
	}
	return log
}

// runScheduler runs one cycle immediately, then at every interval boundary
// (e.g. every hour on the hour) until ctx is cancelled.
func runScheduler(ctx context.Context, interval time.Duration, log *logrus.Logger, cycle func(context.Context)) {
	runSafely := func() {
		cycleCtx, cancel := context.WithTimeout(ctx, maxDuration(interval, 2*time.Minute))
		defer cancel()
		cycle(cycleCtx)
	}

	runSafely()
	for {
		now := time.Now()
		next := now.Truncate(interval).Add(interval)
		if !next.After(now) {
			next = now.Add(interval)
		}
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			runSafely()
		}
	}
}

func maxDuration(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}
