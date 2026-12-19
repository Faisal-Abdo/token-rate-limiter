// Command ratelimiter runs the rate limiter service: a public check API and a
// localhost-only admin API, both backed by Redis.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Faisal-Abdo/token-rate-limiter/internal/config"
	"github.com/Faisal-Abdo/token-rate-limiter/internal/httpapi"
	"github.com/Faisal-Abdo/token-rate-limiter/internal/metrics"
	"github.com/Faisal-Abdo/token-rate-limiter/internal/ratelimit"
	"github.com/Faisal-Abdo/token-rate-limiter/internal/redisstore"
	"github.com/Faisal-Abdo/token-rate-limiter/internal/stats"
)

func main() {
	if err := run(); err != nil {
		slog.Error("ratelimiter stopped with an error", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	slog.SetDefault(log)
	redisstore.UseLogger(log)

	rdb := redisstore.NewClient(cfg.Redis)
	// Deferred, so it runs only after both servers have drained (design §7.5).
	defer rdb.Close()

	ping := func(ctx context.Context) error { return redisstore.Ping(ctx, rdb, cfg.Redis.Timeout) }
	// Start even if Redis is down: checks return 503 until it is back (design §7.3).
	if err := ping(context.Background()); err != nil {
		log.Warn("redis is not reachable at startup; checks return 503 until it is", "addr", cfg.Redis.Addr, "err", err)
	}

	instanceID := cfg.InstanceID
	if instanceID == "" {
		instanceID = defaultInstanceID()
	}
	if cfg.AdminAllowNonLoopback {
		log.Warn("admin API is allowed on a non-loopback address; it has no authentication, so keep the port private",
			"admin_addr", cfg.AdminAddr)
	}

	m := metrics.New()
	recorder := stats.NewRecorder(rdb, instanceID, log)
	configs := redisstore.NewConfigStore(rdb, cfg.Redis.Timeout, cfg.DefaultLimit.Mode)
	checker := ratelimit.NewChecker(configs, redisstore.NewLimiter(rdb, cfg.Redis.Timeout), cfg.DefaultLimit)
	public := newServer(httpapi.NewPublicHandler(checker, ping, m, log, httpapi.WithRecorder(recorder)), log)
	admin := newServer(httpapi.NewAdminHandler(configs, ping, m, log,
		httpapi.WithStats(stats.NewReader(rdb, cfg.Redis.Timeout))), log)

	// Bind both ports before serving, so a port conflict fails startup at once.
	publicLn, err := net.Listen("tcp", cfg.PublicAddr)
	if err != nil {
		return fmt.Errorf("public listener: %w", err)
	}
	adminLn, err := net.Listen("tcp", cfg.AdminAddr)
	if err != nil {
		publicLn.Close()
		return fmt.Errorf("admin listener: %w", err)
	}
	log.Info("ratelimiter started", "public_addr", publicLn.Addr().String(), "admin_addr", adminLn.Addr().String(),
		"default_limit", fmt.Sprintf("%+v", cfg.DefaultLimit))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// If either server fails, gctx is canceled and the shutdown goroutine stops the other.
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return serve(public, publicLn) })
	g.Go(func() error { return serve(admin, adminLn) })
	// Dashboard stats flush once a second; the final flush on shutdown runs after
	// the servers have drained, so the last requests are counted too.
	statsDone := make(chan struct{})
	statsCtx, stopStats := context.WithCancel(context.Background())
	go func() {
		defer close(statsDone)
		recorder.Run(statsCtx, time.Second)
	}()
	defer func() { stopStats(); <-statsDone }()
	g.Go(func() error {
		<-gctx.Done()
		log.Info("shutting down", "timeout", cfg.ShutdownTimeout.String())
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer cancel()

		// Stop accepting and drain in-flight requests on both servers in parallel.
		// There is no limiter state to flush: every decision is already in Redis.
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i, srv := range []*http.Server{public, admin} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = srv.Shutdown(shutdownCtx)
			}()
		}
		wg.Wait()
		return errors.Join(errs...)
	})

	if err := g.Wait(); err != nil {
		return err
	}
	log.Info("ratelimiter stopped")
	return nil
}

// defaultInstanceID is the hostname plus a random suffix, so two instances on one
// host (or two containers with the same hostname) still get distinct heartbeats.
func defaultInstanceID() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "ratelimiter"
	}
	var b [4]byte
	_, _ = rand.Read(b[:])
	return host + "-" + hex.EncodeToString(b[:])
}

func newServer(h http.Handler, log *slog.Logger) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 2 * time.Second, // slowloris protection
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      5 * time.Second,
		IdleTimeout:       60 * time.Second, // keep-alive for callers making many checks
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
}

// serve treats the normal "server closed by Shutdown" result as success.
func serve(srv *http.Server, ln net.Listener) error {
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
