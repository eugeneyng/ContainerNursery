package manager

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nursery/internal/dockerclient"
	"nursery/internal/dockerclient/fake"
)

// clock is a manually advanced time source, so idle tests do not have to sleep.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock {
	return &clock{t: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// newTestManager builds a manager with fast polling and a probe that succeeds
// unless a test overrides it.
func newTestManager(t *testing.T, f *fake.Fake, opts Options) *Manager {
	t.Helper()
	if opts.PollInterval == 0 {
		opts.PollInterval = time.Millisecond
	}
	m, err := New(f, opts)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	m.probe = func(context.Context, string) bool { return true }
	return m
}

func healthyOnStart(c *dockerclient.Container) {
	c.Health = dockerclient.HealthHealthy
}

func TestAcquireWakesStoppedContainer(t *testing.T) {
	f := fake.New(dockerclient.Container{Name: "app", State: "exited", Health: dockerclient.HealthNone})
	f.OnStart = healthyOnStart
	clk := newClock()
	m := newTestManager(t, f, Options{Now: clk.Now})

	release, err := m.Acquire(context.Background(), Target{Container: "app", Port: 3000})
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	if got := f.StartCount("app"); got != 1 {
		t.Errorf("Start called %d times, want 1", got)
	}

	status := m.Status("app")
	if status.State != StateRunning {
		t.Errorf("State = %s, want running", status.State)
	}
	if status.Active != 1 {
		t.Errorf("Active = %d, want 1", status.Active)
	}
	if !status.StartedAt.Equal(clk.Now()) {
		t.Errorf("StartedAt = %s, want %s", status.StartedAt, clk.Now())
	}

	release()
	if got := m.Status("app").Active; got != 0 {
		t.Errorf("Active after release = %d, want 0", got)
	}
}

func TestWakeStartsWithoutHoldingARequest(t *testing.T) {
	f := fake.New(dockerclient.Container{Name: "app", State: "exited"})
	f.OnStart = healthyOnStart
	clk := newClock()
	m := newTestManager(t, f, Options{Now: clk.Now})

	if err := m.Wake(context.Background(), Target{Container: "app", Port: 3000}); err != nil {
		t.Fatalf("Wake() error = %v", err)
	}
	if got := f.StartCount("app"); got != 1 {
		t.Errorf("Start called %d times, want 1", got)
	}
	status := m.Status("app")
	if status.State != StateRunning {
		t.Errorf("State = %s, want running", status.State)
	}
	if status.Active != 0 {
		t.Errorf("Active = %d, want 0 for a wake without a request", status.Active)
	}
	if !status.LastUsed.Equal(clk.Now()) {
		t.Errorf("LastUsed = %s, want %s", status.LastUsed, clk.Now())
	}
}

func TestAcquireConcurrentSingleStart(t *testing.T) {
	f := fake.New(dockerclient.Container{Name: "app", State: "exited"})
	f.OnStart = healthyOnStart
	m := newTestManager(t, f, Options{})

	const callers = 20
	releases := make([]func(), callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			release, err := m.Acquire(context.Background(), Target{Container: "app", Port: 3000})
			if err != nil {
				t.Errorf("Acquire() error = %v", err)
				return
			}
			releases[i] = release
		}(i)
	}
	wg.Wait()

	if got := f.StartCount("app"); got != 1 {
		t.Errorf("Start called %d times, want exactly 1", got)
	}
	if got := m.Status("app").Active; got != callers {
		t.Errorf("Active = %d, want %d", got, callers)
	}

	for _, release := range releases {
		if release != nil {
			release()
		}
	}
	if got := m.Status("app").Active; got != 0 {
		t.Errorf("Active after releases = %d, want 0", got)
	}
}

func TestAcquireRetriesAfterStartFailure(t *testing.T) {
	f := fake.New(dockerclient.Container{Name: "app", State: "exited"})
	var calls atomic.Int32
	f.StartHook = func(_ context.Context, name string) error {
		if calls.Add(1) == 1 {
			return errors.New("boom")
		}
		c, _ := f.Get(name)
		c.Running = true
		c.State = "running"
		c.Health = dockerclient.HealthHealthy
		f.Set(c)
		return nil
	}
	m := newTestManager(t, f, Options{})

	if _, err := m.Acquire(context.Background(), Target{Container: "app", Port: 3000}); err == nil {
		t.Fatal("first Acquire() error = nil, want failure")
	}
	status := m.Status("app")
	if status.State != StateStopped {
		t.Errorf("State after failure = %s, want stopped", status.State)
	}
	if status.LastError == "" {
		t.Error("LastError is empty after a failed start")
	}

	release, err := m.Acquire(context.Background(), Target{Container: "app", Port: 3000})
	if err != nil {
		t.Fatalf("second Acquire() error = %v", err)
	}
	defer release()
	if got := f.StartCount("app"); got != 2 {
		t.Errorf("Start called %d times, want 2", got)
	}
	if got := m.Status("app").State; got != StateRunning {
		t.Errorf("State after retry = %s, want running", got)
	}
}

func TestAcquireUnhealthyFailsAndStops(t *testing.T) {
	f := fake.New(dockerclient.Container{Name: "app", State: "exited"})
	f.OnStart = func(c *dockerclient.Container) {
		c.Health = dockerclient.HealthUnhealthy
	}
	m := newTestManager(t, f, Options{})

	_, err := m.Acquire(context.Background(), Target{Container: "app", Port: 3000})
	if err == nil {
		t.Fatal("Acquire() error = nil, want an unhealthy failure")
	}
	if got := m.Status("app").State; got != StateStopped {
		t.Errorf("State = %s, want stopped", got)
	}
	if got := f.StopCount("app"); got != 1 {
		t.Errorf("Stop called %d times, want 1 (clean up the failed boot)", got)
	}
	if c, _ := f.Get("app"); c.Running {
		t.Error("container is still running after a failed readiness check")
	}
}

func TestAcquireWaitsThroughStartingHealth(t *testing.T) {
	f := fake.New(dockerclient.Container{Name: "app", State: "exited"})
	f.OnStart = func(c *dockerclient.Container) {
		c.Health = dockerclient.HealthStarting
	}
	var inspects atomic.Int32
	f.InspectHook = func(_ context.Context, name string) (dockerclient.Container, error) {
		c, ok := f.Get(name)
		if !ok {
			return dockerclient.Container{}, fmt.Errorf("inspect %q: %w", name, dockerclient.ErrNotFound)
		}
		if inspects.Add(1) < 3 {
			c.Health = dockerclient.HealthStarting
		} else {
			c.Health = dockerclient.HealthHealthy
		}
		return c, nil
	}
	m := newTestManager(t, f, Options{StartTimeout: 2 * time.Second})

	release, err := m.Acquire(context.Background(), Target{Container: "app", Port: 3000})
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	defer release()
	if got := inspects.Load(); got < 3 {
		t.Errorf("Inspect called %d times, want at least 3", got)
	}
}

func TestAcquireFallsBackToTCPProbe(t *testing.T) {
	f := fake.New(dockerclient.Container{Name: "app", State: "exited", Health: dockerclient.HealthNone})
	var probes atomic.Int32
	m := newTestManager(t, f, Options{StartTimeout: 2 * time.Second})
	m.probe = func(context.Context, string) bool {
		return probes.Add(1) >= 3
	}

	release, err := m.Acquire(context.Background(), Target{Container: "app", Port: 3000})
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	defer release()
	if got := probes.Load(); got < 3 {
		t.Errorf("probe called %d times, want at least 3", got)
	}
}

func TestAcquireTimeoutCleansUp(t *testing.T) {
	f := fake.New(dockerclient.Container{Name: "app", State: "exited"})
	f.OnStart = func(c *dockerclient.Container) {
		c.Health = dockerclient.HealthStarting
	}
	m := newTestManager(t, f, Options{
		StartTimeout: 10 * time.Millisecond,
		PollInterval: time.Millisecond,
	})

	_, err := m.Acquire(context.Background(), Target{Container: "app", Port: 3000})
	if err == nil {
		t.Fatal("Acquire() error = nil, want a timeout")
	}
	if got := f.StopCount("app"); got != 1 {
		t.Errorf("Stop called %d times, want 1 after a readiness timeout", got)
	}
}

func TestAcquireCanceledWhileStarting(t *testing.T) {
	f := fake.New(dockerclient.Container{Name: "app", State: "exited"})
	started := make(chan struct{})
	unblock := make(chan struct{})
	var once sync.Once
	f.StartHook = func(_ context.Context, name string) error {
		once.Do(func() { close(started) })
		<-unblock
		c, _ := f.Get(name)
		c.Running = true
		c.State = "running"
		c.Health = dockerclient.HealthHealthy
		f.Set(c)
		return nil
	}
	m := newTestManager(t, f, Options{StartTimeout: 2 * time.Second})

	first := make(chan error, 1)
	go func() {
		release, err := m.Acquire(context.Background(), Target{Container: "app", Port: 3000})
		if err == nil {
			release()
		}
		first <- err
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("start did not begin")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Acquire(ctx, Target{Container: "app", Port: 3000}); !errors.Is(err, context.Canceled) {
		t.Errorf("waiting Acquire() error = %v, want context.Canceled", err)
	}

	close(unblock)
	if err := <-first; err != nil {
		t.Fatalf("first Acquire() error = %v", err)
	}
}

func TestReleaseIsIdempotent(t *testing.T) {
	f := fake.New(dockerclient.Container{Name: "app", State: "exited"})
	f.OnStart = healthyOnStart
	m := newTestManager(t, f, Options{})

	release, err := m.Acquire(context.Background(), Target{Container: "app", Port: 3000})
	if err != nil {
		t.Fatal(err)
	}
	release()
	release()
	if got := m.Status("app").Active; got != 0 {
		t.Errorf("Active = %d, want 0 after double release", got)
	}
}

func TestStopRefusesBusyUnlessForced(t *testing.T) {
	f := fake.New(dockerclient.Container{Name: "app", State: "exited"})
	f.OnStart = healthyOnStart
	m := newTestManager(t, f, Options{})

	release, err := m.Acquire(context.Background(), Target{Container: "app", Port: 3000})
	if err != nil {
		t.Fatal(err)
	}

	if err := m.Stop(context.Background(), "app", false); !errors.Is(err, ErrBusy) {
		t.Fatalf("Stop() error = %v, want ErrBusy", err)
	}
	if got := f.StopCount("app"); got != 0 {
		t.Errorf("Stop called %d times while busy, want 0", got)
	}

	if err := m.Stop(context.Background(), "app", true); err != nil {
		t.Fatalf("forced Stop() error = %v", err)
	}
	if got := m.Status("app").State; got != StateStopped {
		t.Errorf("State = %s, want stopped", got)
	}

	release()
	if got := m.Status("app").Active; got != 0 {
		t.Errorf("Active = %d, want 0", got)
	}
}

func TestSyncAdoptsRunningContainers(t *testing.T) {
	f := fake.New(
		dockerclient.Container{Name: "app", State: "running", Running: true},
		dockerclient.Container{Name: "db", State: "exited"},
	)
	clk := newClock()
	m := newTestManager(t, f, Options{Now: clk.Now})

	if err := m.Sync(context.Background()); err != nil {
		t.Fatalf("Sync() error = %v", err)
	}
	app := m.Status("app")
	if app.State != StateRunning {
		t.Errorf("app state = %s, want running", app.State)
	}
	if !app.LastUsed.Equal(clk.Now()) {
		t.Errorf("app LastUsed = %s, want %s", app.LastUsed, clk.Now())
	}
	if got := m.Status("db").State; got != StateStopped {
		t.Errorf("db state = %s, want stopped", got)
	}

	// A second Sync must not keep resetting the idle clock for a container that
	// was already running.
	clk.Advance(10 * time.Minute)
	if err := m.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := m.Status("app").LastUsed; !got.Equal(app.LastUsed) {
		t.Errorf("LastUsed moved from %s to %s on a no-op Sync", app.LastUsed, got)
	}

	// A container that disappears from Docker is marked stopped.
	f.Set(dockerclient.Container{Name: "app", State: "exited"})
	if err := m.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := m.Status("app").State; got != StateStopped {
		t.Errorf("app state after disappearing = %s, want stopped", got)
	}
}

func TestStopIdle(t *testing.T) {
	f := fake.New(dockerclient.Container{Name: "app", State: "running", Running: true})
	clk := newClock()
	m := newTestManager(t, f, Options{Now: clk.Now, MinUptime: time.Nanosecond})

	if err := m.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}

	clk.Advance(14 * time.Minute)
	stopped, err := m.StopIdle(context.Background(), []IdleTarget{{Container: "app", IdleTimeout: 15 * time.Minute}})
	if err != nil {
		t.Fatal(err)
	}
	if len(stopped) != 0 {
		t.Errorf("stopped = %v before the timeout, want none", stopped)
	}

	clk.Advance(2 * time.Minute)
	stopped, err = m.StopIdle(context.Background(), []IdleTarget{{Container: "app", IdleTimeout: 15 * time.Minute}})
	if err != nil {
		t.Fatal(err)
	}
	if len(stopped) != 1 || stopped[0] != "app" {
		t.Errorf("stopped = %v, want [app]", stopped)
	}
	if got := f.StopCount("app"); got != 1 {
		t.Errorf("Stop called %d times, want 1", got)
	}
}

func TestStopIdleSkipsBusyContainer(t *testing.T) {
	f := fake.New(dockerclient.Container{Name: "app", State: "running", Running: true})
	clk := newClock()
	m := newTestManager(t, f, Options{Now: clk.Now, MinUptime: time.Nanosecond})
	if err := m.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}

	release, err := m.Acquire(context.Background(), Target{Container: "app", Port: 3000})
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(time.Hour)

	stopped, err := m.StopIdle(context.Background(), []IdleTarget{{Container: "app", IdleTimeout: time.Minute}})
	if err != nil {
		t.Fatal(err)
	}
	if len(stopped) != 0 {
		t.Errorf("stopped = %v, want none while a request is active", stopped)
	}

	release()
	clk.Advance(time.Hour)
	stopped, err = m.StopIdle(context.Background(), []IdleTarget{{Container: "app", IdleTimeout: time.Minute}})
	if err != nil {
		t.Fatal(err)
	}
	if len(stopped) != 1 {
		t.Errorf("stopped = %v after release, want [app]", stopped)
	}
}

func TestStopIdleRespectsMinUptime(t *testing.T) {
	f := fake.New(dockerclient.Container{Name: "app", State: "running", Running: true})
	clk := newClock()
	m := newTestManager(t, f, Options{Now: clk.Now, MinUptime: time.Hour})
	if err := m.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}

	clk.Advance(30 * time.Minute)
	stopped, err := m.StopIdle(context.Background(), []IdleTarget{{Container: "app", IdleTimeout: 15 * time.Minute}})
	if err != nil {
		t.Fatal(err)
	}
	if len(stopped) != 0 {
		t.Errorf("stopped = %v before MinUptime, want none", stopped)
	}

	clk.Advance(40 * time.Minute)
	stopped, err = m.StopIdle(context.Background(), []IdleTarget{{Container: "app", IdleTimeout: 15 * time.Minute}})
	if err != nil {
		t.Fatal(err)
	}
	if len(stopped) != 1 {
		t.Errorf("stopped = %v after MinUptime, want [app]", stopped)
	}
}

func TestStopIdleUsesLongestTimeoutForSharedContainer(t *testing.T) {
	f := fake.New(dockerclient.Container{Name: "app", State: "running", Running: true})
	clk := newClock()
	m := newTestManager(t, f, Options{Now: clk.Now, MinUptime: time.Nanosecond})
	if err := m.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}

	clk.Advance(30 * time.Minute)
	stopped, err := m.StopIdle(context.Background(), []IdleTarget{
		{Container: "app", IdleTimeout: 10 * time.Minute},
		{Container: "app", IdleTimeout: 2 * time.Hour},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(stopped) != 0 {
		t.Errorf("stopped = %v before the longest timeout, want none", stopped)
	}
}

func TestExternalTargetNeedsNoLifecycle(t *testing.T) {
	f := fake.New()
	m := newTestManager(t, f, Options{})

	release, err := m.Acquire(context.Background(), Target{Address: "10.0.0.5", Port: 80})
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	release()

	if got := len(m.Snapshot()); got != 0 {
		t.Errorf("Snapshot has %d backends for an external target, want 0", got)
	}
}

func TestAcquireRejectsBadPort(t *testing.T) {
	f := fake.New(dockerclient.Container{Name: "app", State: "exited"})
	m := newTestManager(t, f, Options{})

	if _, err := m.Acquire(context.Background(), Target{Container: "app", Port: 0}); err == nil {
		t.Fatal("Acquire() error = nil, want a port error")
	}
	if got := f.StartCount("app"); got != 0 {
		t.Errorf("Start called %d times for an invalid target, want 0", got)
	}
}

func TestTargetDialAddress(t *testing.T) {
	cases := []struct {
		target Target
		want   string
	}{
		{Target{Container: "app", Port: 3000}, "app:3000"},
		{Target{Container: "app", Address: "10.0.0.5", Port: 8080}, "10.0.0.5:8080"},
		{Target{Container: "app", Address: "::1", Port: 80}, "[::1]:80"},
	}
	for _, tc := range cases {
		if got := tc.target.DialAddress(); got != tc.want {
			t.Errorf("DialAddress(%+v) = %q, want %q", tc.target, got, tc.want)
		}
	}
}

func TestNewRejectsInvalidOptions(t *testing.T) {
	if _, err := New(nil, Options{}); err == nil {
		t.Error("New(nil) error = nil, want an error")
	}
	if _, err := New(fake.New(), Options{StartTimeout: -time.Second}); err == nil {
		t.Error("New() with a negative timeout error = nil, want an error")
	}
}

func TestNewAppliesDefaults(t *testing.T) {
	m, err := New(fake.New(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if m.startTimeout != DefaultStartTimeout {
		t.Errorf("startTimeout = %s, want %s", m.startTimeout, DefaultStartTimeout)
	}
	if m.stopTimeout != DefaultStopTimeout {
		t.Errorf("stopTimeout = %s, want %s", m.stopTimeout, DefaultStopTimeout)
	}
	if m.minUptime != DefaultMinUptime {
		t.Errorf("minUptime = %s, want %s", m.minUptime, DefaultMinUptime)
	}
	if m.pollInterval != DefaultPollInterval {
		t.Errorf("pollInterval = %s, want %s", m.pollInterval, DefaultPollInterval)
	}
}
