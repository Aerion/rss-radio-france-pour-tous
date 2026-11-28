// Command server runs the Radio France RSS HTTP server.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Aerion/rss-radio-france-pour-tous/internal/config"
	"github.com/Aerion/rss-radio-france-pour-tous/internal/httpapi"
	"github.com/Aerion/rss-radio-france-pour-tous/internal/mobilefeed"
	"github.com/Aerion/rss-radio-france-pour-tous/internal/mobileprovider"
	"github.com/Aerion/rss-radio-france-pour-tous/internal/observability"
	"github.com/Aerion/rss-radio-france-pour-tous/internal/rfbudget"
	"github.com/Aerion/rss-radio-france-pour-tous/internal/shows"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	serviceName = "radio-france-rss"

	showRegistryBufferSize = 1000
	showRegistryWorkers    = 2
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))

	if err := run(); err != nil {
		slog.Error("server exited with error", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	obs, err := observability.New(serviceName)
	if err != nil {
		return err
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := obs.Shutdown(shutdownCtx); err != nil {
			slog.Error("error shutting down observability providers", "error", err)
		}
	}()

	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	showRegistry := shows.NewRegistry(pool, showRegistryBufferSize, showRegistryWorkers)

	budget := rfbudget.New(nil, obs, cfg.RadioFranceRateLimit, func(req *http.Request) (string, string) {
		endpoint := mobileprovider.Endpoint(req)
		switch endpoint {
		case "aod", "download":
			return "transistor", endpoint
		default:
			return "sapik", endpoint
		}
	})
	budget.IsRetry = mobileprovider.IsRetry
	provider := mobileprovider.New(&http.Client{Transport: budget, Timeout: 15 * time.Second})
	provider.Observe = obs.ObserveCatalogueEvent
	mobile := mobilefeed.New(ctx, pool, provider, cfg.PublicBaseURL, cfg.FeedCacheTTL, obs)
	defer func() { stop(); mobile.Wait() }()
	obs.ObserveMobileQueue(mobile.Queue)
	obs.ObserveOldestSubscription(mobile.OldestFirstSubscription)
	server := httpapi.Server{Search: provider, Feeds: mobile, ShowRegistry: showRegistry, PublicBaseURL: cfg.PublicBaseURL, OnDelivery: obs.ObserveDelivery, OnRSSBytes: obs.ObserveRSSBytes}
	mux := http.NewServeMux()
	mux.Handle("/", server.Routes(obs))
	mux.Handle("GET /metrics", obs.Handler())

	httpServer := &http.Server{
		Addr:    ":" + cfg.Port,
		Handler: mux,
	}

	serveErr := make(chan error, 1)
	go func() {
		slog.Info("listening", "addr", httpServer.Addr, "publicBaseURL", cfg.PublicBaseURL, "qps", cfg.RadioFranceRateLimit)
		serveErr <- httpServer.ListenAndServe()
	}()

	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		slog.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return httpServer.Shutdown(shutdownCtx)
	}
}
