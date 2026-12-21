// Command mailchute runs the Mailchute web console and background
// Microsoft 365 workflow runner with split-ingress routing and graceful SIGTERM drain.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jstillwa/mailchute/internal/auth"
	"github.com/jstillwa/mailchute/internal/config"
	"github.com/jstillwa/mailchute/internal/db"
	"github.com/jstillwa/mailchute/internal/mailrun"
	"github.com/jstillwa/mailchute/internal/web"
)

var (
	version     = "dev"
	releaseDate = ""
)

func resolveBuildInfo(ver, relDate string) (string, string) {
	return resolveBuildInfoWith(ver, relDate, debug.ReadBuildInfo)
}

func resolveBuildInfoWith(ver, relDate string, readInfo func() (*debug.BuildInfo, bool)) (string, string) {
	ver = strings.TrimSpace(ver)
	relDate = strings.TrimSpace(relDate)
	if ver == "" {
		ver = "dev"
	}
	if relDate == "" && readInfo != nil {
		if info, ok := readInfo(); ok && info != nil {
			for _, s := range info.Settings {
				if s.Key != "vcs.time" {
					continue
				}
				if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(s.Value)); err == nil {
					relDate = t.UTC().Format("2006-01-02")
				}
				break
			}
		}
	}
	return ver, relDate
}

type appWiring struct {
	devWiring
	sessions *auth.SessionManager
	server   *web.Server
	runner   *mailrun.Runner
	subs     *mailrun.SubscriptionManager
	webhooks *mailrun.WebhookHandler
}

func initLogger(w io.Writer) *slog.Logger {
	logger := slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)
	return logger
}

func newHTTPServer(addr string, handler http.Handler, baseCtx context.Context) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		BaseContext:       func(net.Listener) context.Context { return baseCtx },
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
}

func drainHTTPServer(srv *http.Server, cancelReqs context.CancelFunc, timeout time.Duration, logger *slog.Logger) {
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), timeout)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && logger != nil {
		logger.Warn("mailchute: http shutdown error", "error", err.Error())
	}
	cancelReqs()
}

func main() {
	logger := initLogger(os.Stdout)
	if err := run(logger); err != nil {
		logger.Error("mailchute: fatal exit", "error", err.Error())
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}

	rootCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	openCtx, openCancel := context.WithTimeout(rootCtx, 15*time.Second)
	database, err := db.Open(openCtx, cfg.DBPath)
	openCancel()
	if err != nil {
		return err
	}
	defer database.Close()

	wired, err := wireApp(rootCtx, cfg, database, logger)
	if err != nil {
		return err
	}

	reqCtx, cancelReqs := context.WithCancel(context.Background())
	defer cancelReqs()

	srv := newHTTPServer(cfg.ListenAddr, wired.server.Handler(), reqCtx)

	appVersion, appReleaseDate := resolveBuildInfo(version, releaseDate)

	errCh := make(chan error, 2)
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		logger.Info("mailchute: starting http server",
			"addr", cfg.ListenAddr,
			"env", cfg.Env,
			"dev_mode", cfg.DevMode,
			"version", appVersion,
			"release_date", appReleaseDate,
		)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("http server: %w", err)
			return
		}
		errCh <- nil
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		errCh <- wired.runner.Run(rootCtx)
	}()

	if wired.subs != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runSubscriptionRenewer(rootCtx, wired.runner, wired.subs, logger)
		}()
	}

	var runErr error
	select {
	case <-rootCtx.Done():
		logger.Info("mailchute: shutdown signal received; draining")
	case err := <-errCh:
		runErr = err
	}

	stop()
	drainHTTPServer(srv, cancelReqs, 6*time.Second, logger)
	if wired.webhooks != nil {
		wired.webhooks.Wait()
	}
	wg.Wait()
	return runErr
}

func runSubscriptionRenewer(ctx context.Context, runner *mailrun.Runner, subs *mailrun.SubscriptionManager, logger *slog.Logger) {
	const (
		waitForLeaseInterval = 5 * time.Second
		renewInterval        = 10 * time.Minute
	)

	reconciledStartup := false
	for {
		delay := waitForLeaseInterval
		if leaseCtx, ok := runner.LeaseContext(); ok {
			if !reconciledStartup {
				rCtx, cancel := context.WithTimeout(leaseCtx, 30*time.Second)
				if err := subs.ReconcileStartup(rCtx); err != nil {
					logger.Warn("mailchute: startup subscription reconcile failed", "error", err.Error())
				} else {
					logger.Info("mailchute: startup subscription reconcile completed")
					reconciledStartup = true
					delay = renewInterval
				}
				cancel()
			} else {
				rCtx, cancel := context.WithTimeout(leaseCtx, 30*time.Second)
				if err := subs.RenewExpiring(rCtx); err != nil {
					logger.Warn("mailchute: subscription renewal failed", "error", err.Error())
				}
				cancel()
				delay = renewInterval
			}
		} else {
			reconciledStartup = false
		}

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
