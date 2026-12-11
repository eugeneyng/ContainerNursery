// Package manager owns the runtime lifecycle of managed containers.
//
// The store package records what the operator wants ("host X uses container
// Y"); this package decides what is actually happening ("Y is starting", "Y is
// running with two active requests", "Y has been idle for 20 minutes"). Docker
// remains the authority on whether a container exists; the manager keeps a
// small state machine per container so requests can coordinate instead of all
// stampeding Docker with simultaneous starts. With recreation enabled, a start
// that discovers the container is gone first restores it from a saved
// blueprint.
package manager

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"sort"
	"strconv"
	"sync"
	"time"

	"nursery/internal/blueprint"
	"nursery/internal/dockerclient"
)

// ErrBusy is returned when a container has active requests and a non-forced
// stop was requested. The idle reaper treats it as "try again next tick".
var ErrBusy = errors.New("container has active requests")

// State is the manager's view of a container. Note that Running here means
// "started and ready to serve", not merely "the Docker process exists".
type State string

const (
	StateUnknown  State = "unknown"
	StateStopped  State = "stopped"
	StateStarting State = "starting"
	StateRunning  State = "running"
	StateStopping State = "stopping"
	StateMissing  State = "missing"
)

// Default timing values. Zero fields in Options select these.
const (
	DefaultStartTimeout = 60 * time.Second
	DefaultStopTimeout  = 10 * time.Second
	DefaultMinUptime    = 30 * time.Second
	DefaultPollInterval = 250 * time.Millisecond
)

// Target is where a request wants to go. Container is the lifecycle key and may
// be empty for an always-on external upstream. Address overrides the dial
// host; an empty Address means "use the container name", which Docker's
// embedded DNS resolves on a shared network.
type Target struct {
	Container string
	Address   string
	Port      int
}

// DialAddress returns the host:port to connect to.
func (t Target) DialAddress() string {
	host := t.Address
	if host == "" {
		host = t.Container
	}
	return net.JoinHostPort(host, strconv.Itoa(t.Port))
}

// Options tunes the manager's timers. Tests shrink them; production uses the
// defaults.
type Options struct {
	StartTimeout time.Duration
	StopTimeout  time.Duration
	MinUptime    time.Duration
	PollInterval time.Duration

	// Now is injectable so tests can move the clock without sleeping.
	Now func() time.Time

	// RecreateMissing enables the last-resort path: when a wake discovers the
	// container no longer exists, it is recreated from Blueprints before the
	// start is retried. It requires Blueprints.
	RecreateMissing bool

	// Blueprints persists container snapshots used by RecreateMissing. Nil
	// disables both snapshot storage and recreation.
	Blueprints *blueprint.Store
}

// Manager coordinates starts, stops, and reference counts per container.
type Manager struct {
	client dockerclient.Client

	startTimeout time.Duration
	stopTimeout  time.Duration
	minUptime    time.Duration
	pollInterval time.Duration
	now          func() time.Time

	recreateMissing bool
	blueprints      *blueprint.Store

	// probe checks whether an address accepts TCP connections. It is a field
	// so tests can avoid opening real sockets.
	probe func(ctx context.Context, address string) bool

	mu       sync.Mutex
	backends map[string]*backend
	waking   map[string]struct{}
}

// transition is one in-flight state change. Waiters receive on done and then
// read err; the owner writes err and closes done while holding the backend
// lock. Closing the channel gives waiters a happens-before edge, so err can be
// read without holding the lock after the receive.
type transition struct {
	done chan struct{}
	err  error
}

// backend is the mutable state for one container. All fields are guarded by mu.
//
// transition is non-nil only while Starting or Stopping. Waiters block on it
// instead of polling; whoever owns the transition closes it when the state
// settles.
type backend struct {
	mu         sync.Mutex
	state      State
	active     int
	startedAt  time.Time
	lastUsed   time.Time
	lastErr    string
	transition *transition
}

// New creates a manager. A nil client is a programming error, not a user error,
// so it is rejected here rather than panicking on the first request.
func New(client dockerclient.Client, opts Options) (*Manager, error) {
	if client == nil {
		return nil, errors.New("docker client is nil")
	}
	if opts.StartTimeout < 0 || opts.StopTimeout < 0 || opts.MinUptime < 0 || opts.PollInterval < 0 {
		return nil, errors.New("manager timeouts must not be negative")
	}
	if opts.StartTimeout == 0 {
		opts.StartTimeout = DefaultStartTimeout
	}
	if opts.StopTimeout == 0 {
		opts.StopTimeout = DefaultStopTimeout
	}
	if opts.MinUptime == 0 {
		opts.MinUptime = DefaultMinUptime
	}
	if opts.PollInterval == 0 {
		opts.PollInterval = DefaultPollInterval
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.RecreateMissing && opts.Blueprints == nil {
		return nil, errors.New("recreate missing containers requires a blueprint store")
	}

	return &Manager{
		client:          client,
		startTimeout:    opts.StartTimeout,
		stopTimeout:     opts.StopTimeout,
		minUptime:       opts.MinUptime,
		pollInterval:    opts.PollInterval,
		now:             opts.Now,
		probe:           tcpProbe,
		backends:        make(map[string]*backend),
		waking:          make(map[string]struct{}),
		recreateMissing: opts.RecreateMissing,
		blueprints:      opts.Blueprints,
	}, nil
}

// backend returns the state for a container, creating it on first use.
func (m *Manager) backend(name string) *backend {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.backends[name]
	if !ok {
		b = &backend{state: StateUnknown}
		m.backends[name] = b
	}
	return b
}

// Acquire makes sure a target is ready and registers one active request. The
// returned release function must be called when the request finishes; it is
// safe to call more than once.
//
// Concurrent callers for the same stopped container coordinate through the
// state machine: one transition is claimed, the start runs in its own
// goroutine, and every caller waits on that transition. That is the
// singleflight behavior that keeps a burst of traffic from starting the same
// container many times.
//
// The start itself is detached from ctx. If the caller gives up (a browser
// navigates away, a proxy timeout fires), the container still finishes waking
// for the requests queued behind it; only the wait is abandoned.
func (m *Manager) Acquire(ctx context.Context, target Target) (func(), error) {
	return m.acquire(ctx, target, true)
}

// Wake makes a target ready without registering an active request.
//
// This is what the holding page uses: the browser should see the "starting"
// page immediately while the container boots, not a request that appears to
// hang for a minute. The wake still records LastUsed, so the idle reaper gives
// the container a full idle timeout after it becomes ready.
func (m *Manager) Wake(ctx context.Context, target Target) error {
	_, err := m.acquire(ctx, target, false)
	return err
}

// WakeAsync starts a wake in the background and returns immediately.
//
// Only one background wake per container is allowed at a time. That matters
// because a holding page reloads every couple of seconds: without the guard,
// each reload would launch another goroutine, and after a failed start those
// goroutines would take turns retrying Docker in a tight loop. With it, a reload
// during a start joins the existing attempt; the next reload after a failure
// tries again.
func (m *Manager) WakeAsync(target Target) {
	if target.Container == "" {
		return
	}

	m.mu.Lock()
	if _, exists := m.waking[target.Container]; exists {
		m.mu.Unlock()
		return
	}
	m.waking[target.Container] = struct{}{}
	m.mu.Unlock()

	go func() {
		defer func() {
			m.mu.Lock()
			delete(m.waking, target.Container)
			m.mu.Unlock()
		}()
		// There is deliberately no timeout here: Wake's own internal start
		// timeout bounds the work, and the goroutine must not be canceled by
		// whichever HTTP request happened to trigger it. The error is logged
		// because the holding page has nowhere to show it.
		if err := m.Wake(context.Background(), target); err != nil {
			log.Printf("manager: background wake failed: %v", err)
		}
	}()
}

// TryAcquire is the non-blocking form of Acquire: it succeeds only when the
// container is already running and ready.
//
// The holding page uses this to decide between forwarding immediately and
// showing the "starting" page. Doing the state check and the active-count
// increment under one lock also closes the race where the idle reaper stops a
// container between "it looks running" and "count this request".
func (m *Manager) TryAcquire(target Target) (release func(), ready bool, err error) {
	if target.Container == "" {
		return func() {}, true, nil
	}
	if target.Port < 1 || target.Port > 65535 {
		return nil, false, fmt.Errorf("container %q: port %d is invalid", target.Container, target.Port)
	}

	b := m.backend(target.Container)
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.state != StateRunning {
		return nil, false, nil
	}
	b.active++
	b.lastUsed = m.now()
	return m.releaseFunc(b), true, nil
}

// acquire is the shared implementation behind Acquire and Wake. When hold is
// true the caller is a live request and the active count is incremented.
func (m *Manager) acquire(ctx context.Context, target Target, hold bool) (func(), error) {
	if target.Container == "" {
		// An external upstream has no lifecycle to manage.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return func() {}, nil
	}
	if target.Port < 1 || target.Port > 65535 {
		return nil, fmt.Errorf("container %q: port %d is invalid", target.Container, target.Port)
	}

	b := m.backend(target.Container)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		b.mu.Lock()
		switch b.state {
		case StateRunning:
			// The common path: no Docker calls at all.
			if hold {
				b.active++
			}
			b.lastUsed = m.now()
			b.mu.Unlock()
			if hold {
				return m.releaseFunc(b), nil
			}
			return func() {}, nil

		case StateStarting:
			// A start is already in flight. Wait for it, then either take a
			// ready container or report the start's error to every waiter.
			t := b.transition
			b.mu.Unlock()
			if t == nil {
				continue
			}
			if err := waitFor(ctx, t.done); err != nil {
				return nil, err
			}
			if t.err != nil {
				return nil, t.err
			}

		case StateStopping:
			// A stop is in flight. Wait for it, then start the container again
			// if the caller still needs it.
			t := b.transition
			b.mu.Unlock()
			if t == nil {
				continue
			}
			if err := waitFor(ctx, t.done); err != nil {
				return nil, err
			}

		default:
			// Claim the transition. The start itself runs in a separate
			// goroutine so this caller's context only bounds how long it is
			// willing to wait, not how long the container is allowed to boot.
			t := &transition{done: make(chan struct{})}
			b.state = StateStarting
			b.transition = t
			b.lastErr = ""
			b.mu.Unlock()

			go m.runStart(b, t, target)

			if err := waitFor(ctx, t.done); err != nil {
				return nil, err
			}
			if t.err != nil {
				return nil, t.err
			}
		}
	}
}

// runStart performs one container start and readiness check, then publishes the
// result. It always runs on its own goroutine: callers wait on t.done with
// their own contexts, so a slow boot does not pin a request handler and a
// canceled request does not abort work other requests are waiting for.
func (m *Manager) runStart(b *backend, t *transition, target Target) {
	err := m.startAndWait(target)

	b.mu.Lock()
	if err != nil {
		// "Not found" means the route points at a container that no longer
		// exists; keep that distinct from a failed boot. The next request may
		// still recreate it if a blueprint is available.
		if errors.Is(err, dockerclient.ErrNotFound) {
			b.state = StateMissing
		} else {
			b.state = StateStopped
		}
		b.lastErr = err.Error()
	} else {
		now := m.now()
		b.state = StateRunning
		b.startedAt = now
		b.lastUsed = now
		b.lastErr = ""
	}
	t.err = err
	b.transition = nil
	b.mu.Unlock()

	close(t.done)
}

// releaseFunc returns an idempotent decrementer for one acquired request.
func (m *Manager) releaseFunc(b *backend) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			if b.active > 0 {
				b.active--
			}
			b.lastUsed = m.now()
			b.mu.Unlock()
		})
	}
}

// startAndWait starts the container and blocks until it is genuinely ready.
//
// It always runs detached from any request: a browser that navigates away
// mid-wake should not abort a start that other queued requests are waiting on.
// StartTimeout still bounds the work.
func (m *Manager) startAndWait(target Target) error {
	ctx, cancel := context.WithTimeout(context.Background(), m.startTimeout)
	defer cancel()

	if err := m.startOrRecreate(ctx, target.Container); err != nil {
		return fmt.Errorf("wake %s: %w", target.Container, err)
	}
	if err := m.waitReady(ctx, target); err != nil {
		// Do not leave behind a container that booted but never became usable.
		// Best effort: the original readiness error is the useful one.
		stopCtx, stopCancel := context.WithTimeout(context.Background(), m.stopTimeout+5*time.Second)
		_ = m.client.Stop(stopCtx, target.Container, m.stopTimeout)
		stopCancel()
		return fmt.Errorf("wake %s: %w", target.Container, err)
	}
	return nil
}

// startOrRecreate starts a container, recreating it first when Docker reports
// that it no longer exists and the operator opted in.
//
// Recreation is deliberately limited to a saved blueprint. A name that was
// never captured (a typo, or a container pruned before nursery saw it) produces
// an explanation instead of an infinite retry loop.
func (m *Manager) startOrRecreate(ctx context.Context, name string) error {
	err := m.client.Start(ctx, name)
	if err == nil {
		return nil
	}
	if !errors.Is(err, dockerclient.ErrNotFound) {
		return err
	}
	if !m.recreateMissing || m.blueprints == nil {
		return err
	}

	saved, ok, err := m.blueprints.Get(name)
	if err != nil {
		return fmt.Errorf("%w: read saved blueprint: %v", dockerclient.ErrNotFound, err)
	}
	if !ok {
		return fmt.Errorf("%w: no blueprint was saved; redeploy the container (for example, docker compose up -d)", dockerclient.ErrNotFound)
	}

	if err := m.client.Recreate(ctx, name, saved); err != nil {
		if errors.Is(err, dockerclient.ErrConflict) {
			// Something else created the name between the failed start and the
			// recreate. Try that container once rather than failing the wake.
			if startErr := m.client.Start(ctx, name); startErr == nil {
				return nil
			}
			return fmt.Errorf("recreate from blueprint: %w", err)
		}
		return fmt.Errorf("%w: recreate from blueprint: %v", dockerclient.ErrNotFound, err)
	}

	log.Printf("manager: recreated missing container %q from blueprint", name)
	if err := m.client.Start(ctx, name); err != nil {
		return fmt.Errorf("start recreated container: %w", err)
	}
	return nil
}

// RecordBlueprints snapshots every named container and saves it for a future
// recreate. Missing containers are skipped so their last good blueprint is not
// deleted just because Docker has already pruned them. Failures are collected
// rather than aborting the pass: one unreadable container must not stop the
// others from being protected.
func (m *Manager) RecordBlueprints(ctx context.Context, names []string) error {
	if m.blueprints == nil {
		return nil
	}

	unique := make(map[string]struct{}, len(names))
	ordered := make([]string, 0, len(names))
	for _, name := range names {
		if name == "" {
			continue
		}
		if _, exists := unique[name]; exists {
			continue
		}
		unique[name] = struct{}{}
		ordered = append(ordered, name)
	}
	sort.Strings(ordered)

	var errs []error
	for _, name := range ordered {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		if err := m.snapshotOne(ctx, name); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// snapshotOne captures and stores one container. A container that has already
// vanished is marked missing and returns no error, so a refresh can never delete
// the last good blueprint.
func (m *Manager) snapshotOne(ctx context.Context, name string) error {
	if m.blueprints == nil {
		return nil
	}
	snapshot, err := m.client.Snapshot(ctx, name)
	switch {
	case errors.Is(err, dockerclient.ErrNotFound):
		m.noteMissing(name)
		return nil
	case err != nil:
		return fmt.Errorf("snapshot %s: %w", name, err)
	}
	if len(snapshot) == 0 {
		return fmt.Errorf("snapshot %s: empty blueprint", name)
	}
	if err := m.blueprints.Put(name, snapshot); err != nil {
		return fmt.Errorf("save blueprint %s: %w", name, err)
	}
	return nil
}

// noteMissing records that a container referenced by a route no longer exists.
// An in-flight start or stop owns the state and is left alone.
func (m *Manager) noteMissing(name string) {
	b := m.backend(name)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == StateStarting || b.state == StateStopping {
		return
	}
	if b.state != StateMissing {
		b.state = StateMissing
		if b.lastErr == "" {
			b.lastErr = "container no longer exists; it may have been removed by docker prune"
		}
	}
}

// HasBlueprint reports whether a saved blueprint exists for a container.
func (m *Manager) HasBlueprint(name string) bool {
	if m.blueprints == nil || name == "" {
		return false
	}
	_, ok, err := m.blueprints.Get(name)
	return err == nil && ok
}

// RecreateEnabled reports whether missing containers are recreated from
// blueprints. The admin page uses it to explain the current behavior.
func (m *Manager) RecreateEnabled() bool {
	return m.recreateMissing && m.blueprints != nil
}

// BlueprintDir returns where blueprints are stored, or an empty string when
// recreation is disabled.
func (m *Manager) BlueprintDir() string {
	if m.blueprints == nil {
		return ""
	}
	return m.blueprints.Dir()
}

// waitReady polls until the container passes its healthcheck or accepts a TCP
// connection.
//
// Healthchecks are preferred because "the port is open" often happens before
// the application is actually ready (migrations, caches, workers). A container
// with no healthcheck falls back to the TCP probe, which is the best signal
// available.
func (m *Manager) waitReady(ctx context.Context, target Target) error {
	ticker := time.NewTicker(m.pollInterval)
	defer ticker.Stop()

	for {
		info, err := m.client.Inspect(ctx, target.Container)
		switch {
		case errors.Is(err, dockerclient.ErrNotFound):
			return dockerclient.ErrNotFound
		case err != nil:
			// Transient Docker errors should not fail the wake immediately;
			// keep trying until StartTimeout expires.

		case !info.Running:
			return fmt.Errorf("container is not running (state %q)", info.State)

		default:
			switch info.Health {
			case dockerclient.HealthHealthy:
				return nil
			case dockerclient.HealthUnhealthy:
				return errors.New("container healthcheck reports unhealthy")
			case dockerclient.HealthStarting:
				// Wait for the healthcheck; TCP may already be open but the
				// application says it is not ready yet.
			default:
				if m.probe(ctx, target.DialAddress()) {
					return nil
				}
			}
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("not ready after %s: %w", m.startTimeout, ctx.Err())
		case <-ticker.C:
		}
	}
}

// Stop shuts a container down. Unless force is true, a container with active
// requests is left alone and ErrBusy is returned.
func (m *Manager) Stop(ctx context.Context, name string, force bool) error {
	_, err := m.stop(ctx, name, force, nil)
	return err
}

// errNotStoppable means a caller-supplied guard declined the stop. It is an
// internal signal: StopIdle uses it to report "not actually idle after all"
// without treating that as a failure.
var errNotStoppable = errors.New("container is not stoppable")

// stop is the shared implementation behind Stop and the idle reaper.
//
// guard, when non-nil, is called with the backend lock held immediately before
// the Running -> Stopping transition. If it returns false, nothing happens.
// This closes the race where a request or wake arrives between the reaper
// deciding a container looks idle and the stop being issued.
//
// The boolean result reports whether a Docker stop was actually performed; a
// container that was already stopped returns false with no error.
func (m *Manager) stop(ctx context.Context, name string, force bool, guard func(*backend) bool) (bool, error) {
	if name == "" {
		return false, errors.New("container name is empty")
	}

	// Refresh the blueprint while the container still exists. The reaper also
	// captures every pass, but a manual stop can happen between passes and be
	// followed immediately by a prune.
	if m.blueprints != nil {
		snapshotCtx, snapshotCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		if err := m.snapshotOne(snapshotCtx, name); err != nil {
			log.Printf("manager: refresh blueprint %s before stop: %v", name, err)
		}
		snapshotCancel()
	}

	b := m.backend(name)
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}

		b.mu.Lock()
		switch b.state {
		case StateStopped, StateMissing:
			b.mu.Unlock()
			return false, nil

		case StateStarting, StateStopping:
			t := b.transition
			b.mu.Unlock()
			if t == nil {
				continue
			}
			if err := waitFor(ctx, t.done); err != nil {
				return false, err
			}

		default:
			if guard != nil && !guard(b) {
				b.mu.Unlock()
				return false, errNotStoppable
			}
			if !force && b.active > 0 {
				b.mu.Unlock()
				return false, ErrBusy
			}
			t := &transition{done: make(chan struct{})}
			b.state = StateStopping
			b.transition = t
			b.mu.Unlock()

			// Once a stop has been committed to, finish it even if the admin
			// page's request is canceled: a half-stopped container is worse
			// than a slightly late response.
			stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.stopTimeout+10*time.Second)
			err := m.client.Stop(stopCtx, name, m.stopTimeout)
			cancel()

			b.mu.Lock()
			if err != nil {
				// The container may still be running. Say so, so the reaper
				// can try again instead of assuming it is down.
				b.state = StateRunning
				b.lastErr = err.Error()
			} else {
				b.state = StateStopped
				b.lastErr = ""
			}
			t.err = err
			b.transition = nil
			b.mu.Unlock()
			close(t.done)
			return err == nil, err
		}
	}
}

// IdleTarget is one container and the idle timeout that applies to it. The
// caller (eventually the reaper wired to the route table) supplies these
// because only the store knows per-route overrides.
type IdleTarget struct {
	Container   string
	IdleTimeout time.Duration
}

// StopIdle stops running containers whose last request is older than their idle
// timeout. It never touches a container with active requests, and it enforces
// MinUptime so a container that was just woken is not immediately put back to
// sleep.
//
// If the same container appears more than once (several hosts pointing at it),
// the longest timeout wins: the container should stay up until every route that
// uses it has been idle long enough.
func (m *Manager) StopIdle(ctx context.Context, targets []IdleTarget) ([]string, error) {
	timeouts := make(map[string]time.Duration, len(targets))
	for _, target := range targets {
		if target.Container == "" || target.IdleTimeout <= 0 {
			continue
		}
		if target.IdleTimeout > timeouts[target.Container] {
			timeouts[target.Container] = target.IdleTimeout
		}
	}

	names := make([]string, 0, len(timeouts))
	for name := range timeouts {
		names = append(names, name)
	}
	sort.Strings(names)

	now := m.now()
	var stopped []string
	var errs []error
	for _, name := range names {
		timeout := timeouts[name]

		// Re-check everything under the backend lock at the moment of stopping.
		// A request (or a holding-page wake) may have touched the container
		// since the candidate list was built; if so, the guard declines and the
		// next tick will reconsider.
		guard := func(b *backend) bool {
			lastUsed := b.lastUsed
			if lastUsed.IsZero() {
				lastUsed = b.startedAt
			}
			return b.state == StateRunning &&
				b.active == 0 &&
				!lastUsed.IsZero() &&
				now.Sub(lastUsed) >= timeout &&
				(b.startedAt.IsZero() || now.Sub(b.startedAt) >= m.minUptime)
		}

		didStop, err := m.stop(ctx, name, false, guard)
		switch {
		case errors.Is(err, errNotStoppable), errors.Is(err, ErrBusy):
			// Not idle any more, or a request arrived at the last instant.
			continue
		case err != nil:
			errs = append(errs, fmt.Errorf("stop idle %s: %w", name, err))
			continue
		}
		if didStop {
			stopped = append(stopped, name)
		}
	}

	return stopped, errors.Join(errs...)
}

// Sync reconciles the manager's cached state with Docker. It is meant to run at
// startup and in the idle reaper: without it, containers started or stopped by
// a previous nursery process (or by hand) would keep a stale state.
func (m *Manager) Sync(ctx context.Context) error {
	containers, err := m.client.List(ctx)
	if err != nil {
		return fmt.Errorf("sync containers: %w", err)
	}
	m.SyncFrom(containers)
	return nil
}

// SyncFrom applies an already-fetched container list to the manager's state.
//
// Splitting the Docker call out lets a caller that also needs the list (the
// admin page) fetch it once and use it for both reconciliation and rendering.
// A container that Docker reports running is adopted with a fresh idle clock, so
// a nursery restart gives everything a grace period instead of stopping
// containers immediately.
func (m *Manager) SyncFrom(containers []dockerclient.Container) {
	found := make(map[string]dockerclient.Container, len(containers))
	for _, c := range containers {
		found[c.Name] = c
	}

	// Include both discovered containers and names we already knew about, so a
	// container that disappeared from Docker is marked stopped too.
	m.mu.Lock()
	names := make([]string, 0, len(found)+len(m.backends))
	seen := make(map[string]struct{}, len(found)+len(m.backends))
	for name := range found {
		names = append(names, name)
		seen[name] = struct{}{}
	}
	for name := range m.backends {
		if _, ok := seen[name]; !ok {
			names = append(names, name)
		}
	}
	m.mu.Unlock()

	now := m.now()
	for _, name := range names {
		b := m.backend(name)
		c, exists := found[name]

		b.mu.Lock()
		// Never stomp on an operation that is currently in flight.
		if b.state == StateStarting || b.state == StateStopping {
			b.mu.Unlock()
			continue
		}
		if exists && c.Running {
			if b.state != StateRunning {
				b.state = StateRunning
				b.startedAt = now
				b.lastUsed = now
				b.lastErr = ""
			}
		} else if exists {
			if b.state == StateMissing {
				// The operator redeployed or recreated it; the old "gone"
				// message no longer applies.
				b.lastErr = ""
			}
			b.state = StateStopped
		} else {
			// The name is known to nursery but Docker no longer lists it. That
			// is different from "stopped": there is no container to start.
			if b.state != StateMissing {
				b.state = StateMissing
				if b.lastErr == "" {
					b.lastErr = "container no longer exists; it may have been removed by docker prune"
				}
			}
		}
		b.mu.Unlock()
	}
}

// MarkUnavailable records that a container stopped serving traffic even though
// the manager believed it was running. That happens when the process crashed,
// Docker stopped it externally, or the network path broke.
//
// The state drops to Unknown so the next request tries a wake instead of
// trusting a stale Running flag. An in-flight start or stop owns the truth and
// is left alone.
func (m *Manager) MarkUnavailable(name, reason string) {
	if name == "" {
		return
	}
	b := m.backend(name)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == StateRunning {
		b.state = StateUnknown
		if reason != "" {
			b.lastErr = reason
		}
	}
}

// Status is a point-in-time view for the admin page.
type Status struct {
	Container string
	State     State
	Active    int
	StartedAt time.Time
	LastUsed  time.Time
	LastError string
}

// Status returns one container's current state.
func (m *Manager) Status(name string) Status {
	b := m.backend(name)
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.status(name)
}

// Snapshot returns every known container's state, sorted by name.
func (m *Manager) Snapshot() []Status {
	m.mu.Lock()
	backends := make(map[string]*backend, len(m.backends))
	for name, b := range m.backends {
		backends[name] = b
	}
	m.mu.Unlock()

	out := make([]Status, 0, len(backends))
	for name, b := range backends {
		b.mu.Lock()
		out = append(out, b.status(name))
		b.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Container < out[j].Container })
	return out
}

// status builds a Status. The caller must hold b.mu.
func (b *backend) status(name string) Status {
	return Status{
		Container: name,
		State:     b.state,
		Active:    b.active,
		StartedAt: b.startedAt,
		LastUsed:  b.lastUsed,
		LastError: b.lastErr,
	}
}

// waitFor blocks until a transition completes or the caller gives up.
func waitFor(ctx context.Context, ch <-chan struct{}) error {
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// tcpProbe is the fallback readiness check for containers without a
// healthcheck. It only proves that something is listening, not that the
// application is ready, which is why healthchecks are preferred.
func tcpProbe(ctx context.Context, address string) bool {
	dialer := net.Dialer{Timeout: time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}
