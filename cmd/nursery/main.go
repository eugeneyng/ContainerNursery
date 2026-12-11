// Command nursery is a scale-to-zero reverse proxy for Docker containers.
//
// It runs two HTTP listeners: the data path (public traffic, normally behind a
// front proxy such as Nginx Proxy Manager) and the admin UI. A background
// reaper stops containers that have been idle for longer than their route's
// timeout. The route table lives in a YAML file; Docker remains the source of
// truth for what is actually running.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"nursery/internal/admin"
	"nursery/internal/blueprint"
	"nursery/internal/config"
	"nursery/internal/dockerclient"
	"nursery/internal/manager"
	"nursery/internal/proxy"
	"nursery/internal/store"
)

const (
	// reapInterval is how often the idle reaper looks for containers to stop.
	// One minute is frequent enough for a 15-minute default idle timeout and
	// keeps Docker API traffic negligible.
	reapInterval = time.Minute

	// reapTimeout bounds one reconciliation pass so a wedged Docker daemon
	// cannot leave the loop stuck forever. It is deliberately shorter than
	// reapInterval.
	reapTimeout = 30 * time.Second

	// startupTimeout bounds the Docker calls made before the listeners start.
	startupTimeout = 15 * time.Second

	// shutdownTimeout is how long graceful shutdown waits for in-flight
	// requests. WebSockets are hijacked connections and are not waited for by
	// http.Server.Shutdown; the process exit closes them.
	shutdownTimeout = 10 * time.Second
)

func main() {
	// run returns on startup failures, server failures, or a termination
	// signal. main is kept tiny so every deferred cleanup inside run executes
	// before the process exits.
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

// run wires the service together and blocks until it is told to stop.
func run() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load configuration: %w", err)
	}

	st, err := store.Open(cfg.ConfigPath)
	if err != nil {
		return fmt.Errorf("open route store: %w", err)
	}

	docker, err := dockerclient.New()
	if err != nil {
		return fmt.Errorf("create docker client: %w", err)
	}
	defer func() {
		if err := docker.Close(); err != nil {
			log.Printf("nursery: close docker client: %v", err)
		}
	}()

	// Fail fast if Docker is unreachable. Nothing useful can happen without it,
	// and a crash-loop with a clear log line is easier to diagnose than a
	// process that starts and then 502s every request.
	pingCtx, cancel := context.WithTimeout(context.Background(), startupTimeout)
	err = docker.Ping(pingCtx)
	cancel()
	if err != nil {
		return fmt.Errorf("connect to docker: %w", err)
	}

	// On a fresh install the route table starts empty. Routes are added by hand
	// through the admin page (or by editing the YAML file) rather than being
	// guessed from whichever containers happen to exist at first start.
	defaults := st.Defaults()
	var blueprints *blueprint.Store
	if cfg.RecreateMissing {
		blueprints, err = blueprint.Open(cfg.BlueprintPath)
		if err != nil {
			return fmt.Errorf("open blueprint store: %w", err)
		}
	}
	mgr, err := manager.New(docker, manager.Options{
		StartTimeout:    time.Duration(defaults.StartTimeout),
		StopTimeout:     manager.DefaultStopTimeout,
		MinUptime:       manager.DefaultMinUptime,
		PollInterval:    manager.DefaultPollInterval,
		RecreateMissing: cfg.RecreateMissing,
		Blueprints:      blueprints,
	})
	if err != nil {
		return fmt.Errorf("create container manager: %w", err)
	}

	// Adopt containers that were running before this process started. Without
	// this, they would look Unknown and never be reaped until the first admin
	// poll or reaper tick.
	syncCtx, syncCancel := context.WithTimeout(context.Background(), startupTimeout)
	err = mgr.Sync(syncCtx)
	syncCancel()
	if err != nil {
		log.Printf("nursery: initial docker sync: %v", err)
	} else {
		captureCtx, captureCancel := context.WithTimeout(context.Background(), startupTimeout)
		if err := mgr.RecordBlueprints(captureCtx, managedNames(st.Snapshot())); err != nil {
			log.Printf("nursery: initial blueprint capture: %v", err)
		}
		captureCancel()
	}

	dataHandler, err := proxy.New(st, mgr, proxy.Options{
		AllowExternalTargets: cfg.AllowExternalTargets,
	})
	if err != nil {
		return fmt.Errorf("create data proxy: %w", err)
	}

	adminHandler, err := admin.New(st, mgr, docker, admin.Options{
		AllowExternalTargets: cfg.AllowExternalTargets,
	})
	if err != nil {
		return fmt.Errorf("create admin handler: %w", err)
	}

	// No WriteTimeout on either server: the data path must be able to hold a
	// WebSocket open indefinitely, and starting a container from the admin page
	// can legitimately take a while. ReadHeaderTimeout still protects against
	// slowloris-style connections, and IdleTimeout reclaims unused keep-alives.
	dataServer := &http.Server{
		Addr:              cfg.DataAddr,
		Handler:           dataHandler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    1 << 20,
	}
	adminServer := &http.Server{
		Addr:              cfg.AdminAddr,
		Handler:           adminHandler.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    1 << 20,
	}

	log.Printf("nursery: %d routes from %s", len(st.Snapshot().Routes), cfg.ConfigPath)
	log.Printf("nursery: data listener on %s", cfg.DataAddr)
	log.Printf("nursery: admin UI on %s", cfg.AdminAddr)
	if isPublicBind(cfg.AdminAddr) {
		log.Printf("nursery: warning: the admin UI has no authentication and is reachable on %s", cfg.AdminAddr)
	}
	if cfg.AllowExternalTargets {
		log.Printf("nursery: warning: external route targets are enabled")
	}
	if cfg.RecreateMissing {
		log.Printf("nursery: missing-container recreation is enabled (blueprints in %s)", cfg.BlueprintPath)
	}

	// One context controls the reaper and both listeners: a signal cancels it,
	// and any fatal server error also cancels it before shutdown.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The reaper is joined on shutdown so a stop that is already in progress
	// gets a chance to finish instead of being cut off by process exit.
	reaperDone := make(chan struct{})
	go func() {
		defer close(reaperDone)
		runReaper(ctx, st, mgr)
	}()

	// Buffered so a listener goroutine never blocks trying to report an error
	// after run has already returned.
	serverErr := make(chan error, 2)
	go serve(dataServer, serverErr)
	go serve(adminServer, serverErr)

	var runErr error
	select {
	case <-ctx.Done():
		log.Printf("nursery: shutdown signal received")
	case runErr = <-serverErr:
		log.Printf("nursery: server failed: %v", runErr)
		// Canceling the signal context also stops the reaper.
		stop()
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer shutdownCancel()

	// Shut both listeners down even if one of them failed, so a port conflict
	// does not leave the other one running in a half-dead process.
	var shutdownErrs []error
	if err := dataServer.Shutdown(shutdownCtx); err != nil {
		shutdownErrs = append(shutdownErrs, fmt.Errorf("shut down data listener: %w", err))
	}
	if err := adminServer.Shutdown(shutdownCtx); err != nil {
		shutdownErrs = append(shutdownErrs, fmt.Errorf("shut down admin listener: %w", err))
	}

	// The listener shutdown may have consumed the whole grace period; in that
	// case the reaper is told to stop and the process exits without waiting
	// any longer.
	select {
	case <-reaperDone:
	case <-shutdownCtx.Done():
		log.Printf("nursery: reaper did not stop before the shutdown deadline")
	}

	shutdownErr := errors.Join(shutdownErrs...)

	// A server failure is a real error even if shutdown then also complained.
	// A signal-triggered shutdown that runs past the grace period is reported
	// but still exits cleanly: the process is going away either way, and a
	// non-zero status would look like a crash to an orchestrator.
	if runErr != nil {
		return errors.Join(runErr, shutdownErr)
	}
	if shutdownErr != nil {
		log.Printf("nursery: shutdown: %v", shutdownErr)
	}
	return nil
}

// serve runs one listener and reports unexpected failures. ErrServerClosed is
// the normal result of Shutdown and is not an error.
func serve(srv *http.Server, errCh chan<- error) {
	err := srv.ListenAndServe()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		errCh <- fmt.Errorf("%s: %w", srv.Addr, err)
	}
}

// isPublicBind reports whether an admin address is reachable beyond loopback.
// The admin UI has no authentication, so binding it publicly deserves a warning
// at startup even though it is a documented default.
func isPublicBind(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		// Config validation already checked this; treat an unexpected form as
		// public so the warning errs on the side of being seen.
		return true
	}
	switch host {
	case "", "0.0.0.0", "::":
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return !ip.IsLoopback()
	}
	// Any other hostname is assumed to resolve to a public interface; only
	// "localhost" is unambiguously local.
	return !strings.EqualFold(host, "localhost")
}

// runReaper stops idle containers on a fixed schedule until ctx is canceled.
func runReaper(ctx context.Context, st *store.Store, mgr *manager.Manager) {
	ticker := time.NewTicker(reapInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// The pass gets a context that is not canceled by shutdown, so a
			// stop that has already started is allowed to finish. reapTimeout
			// still bounds it, and the shutdown deadline caps how long the
			// process waits for the reaper to exit.
			reapOnce(context.WithoutCancel(ctx), st, mgr)
		}
	}
}

// reapOnce performs one reconciliation pass: adopt external Docker changes,
// then stop any container that has been idle long enough.
//
// Sync runs first so a container stopped outside nursery is marked stopped
// rather than being treated as idle-and-running. The manager still protects
// active requests and enforces its minimum uptime, so this pass is safe to run
// concurrently with traffic.
func reapOnce(ctx context.Context, st *store.Store, mgr *manager.Manager) {
	ctx, cancel := context.WithTimeout(ctx, reapTimeout)
	defer cancel()

	if err := mgr.Sync(ctx); err != nil {
		log.Printf("nursery: reaper sync: %v", err)
		return
	}

	// Refresh blueprints before stopping anything. A stopped container is still
	// inspectable, so capturing here covers both the running and idle states.
	if err := mgr.RecordBlueprints(ctx, managedNames(st.Snapshot())); err != nil {
		log.Printf("nursery: reaper blueprints: %v", err)
	}

	targets := idleTargets(st.Snapshot())
	stopped, err := mgr.StopIdle(ctx, targets)
	if len(stopped) > 0 {
		log.Printf("nursery: reaper stopped %s", strings.Join(stopped, ", "))
	}
	if err != nil {
		log.Printf("nursery: reaper: %v", err)
	}
}

// managedNames returns the unique container names referenced by routes. It is
// what the blueprint recorder snapshots: target-only routes have no lifecycle
// and unrelated containers are deliberately left alone.
func managedNames(file store.File) []string {
	seen := make(map[string]struct{}, len(file.Routes))
	names := make([]string, 0, len(file.Routes))
	for _, route := range file.Routes {
		if route.Container == "" {
			continue
		}
		if _, exists := seen[route.Container]; exists {
			continue
		}
		seen[route.Container] = struct{}{}
		names = append(names, route.Container)
	}
	sort.Strings(names)
	return names
}

// idleTargets converts the route file into the container/timeout pairs the
// manager's idle reaper expects.
//
// Multiple hosts may point at the same container with different timeouts; the
// manager keeps the longest one. Target-only (always-on) routes are skipped
// because they have no lifecycle to manage. Disabled routes are included: they
// stop serving traffic, but their container should still be stopped after it
// has been idle instead of running forever.
func idleTargets(file store.File) []manager.IdleTarget {
	targets := make([]manager.IdleTarget, 0, len(file.Routes))
	for _, route := range file.Routes {
		if route.Container == "" {
			continue
		}
		idle := route.IdleTimeout.Or(file.Defaults.IdleTimeout)
		if idle <= 0 {
			continue
		}
		targets = append(targets, manager.IdleTarget{
			Container:   route.Container,
			IdleTimeout: time.Duration(idle),
		})
	}
	return targets
}
