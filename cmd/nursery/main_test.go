package main

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"nursery/internal/dockerclient"
	"nursery/internal/dockerclient/fake"
	"nursery/internal/manager"
	"nursery/internal/store"
)

func TestIdleTargetsUsesEffectiveTimeouts(t *testing.T) {
	file := store.File{
		Version: store.Version,
		Defaults: store.Defaults{
			IdleTimeout:  store.Duration(15 * time.Minute),
			StartTimeout: store.Duration(time.Minute),
		},
		Routes: []store.Route{
			{Host: "a.example.com", Container: "app", Port: 3000},
			{Host: "b.example.com", Container: "app", Port: 3000, IdleTimeout: store.Duration(30 * time.Minute)},
			{Host: "off.example.com", Container: "off", Port: 3000, Enabled: store.Bool(false)},
			{Host: "external.example.com", Target: "10.0.0.5", Port: 80},
		},
	}

	got := idleTargets(file)
	want := []manager.IdleTarget{
		{Container: "app", IdleTimeout: 15 * time.Minute},
		{Container: "app", IdleTimeout: 30 * time.Minute},
		{Container: "off", IdleTimeout: 15 * time.Minute},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("idleTargets() = %+v, want %+v", got, want)
	}
}

func TestIdleTargetsSkipsMissingDefault(t *testing.T) {
	file := store.File{
		Version: store.Version,
		Routes: []store.Route{
			{Host: "a.example.com", Container: "app", Port: 3000},
		},
	}
	if got := idleTargets(file); len(got) != 0 {
		t.Errorf("idleTargets() = %+v, want none when there is no timeout", got)
	}
}

func TestIdleTargetsIncludesDisabledButSkipsTargetOnly(t *testing.T) {
	file := store.File{
		Version: store.Version,
		Defaults: store.Defaults{
			IdleTimeout: store.Duration(time.Minute),
		},
		Routes: []store.Route{
			{Host: "off.example.com", Container: "app", Port: 3000, Enabled: store.Bool(false)},
			{Host: "external.example.com", Target: "10.0.0.5", Port: 80},
		},
	}
	got := idleTargets(file)
	want := []manager.IdleTarget{{Container: "app", IdleTimeout: time.Minute}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("idleTargets() = %+v, want %+v", got, want)
	}
}

func TestReapOnceStopsIdleManagedContainers(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Upsert(store.Route{
		Host:      "app.example.com",
		Container: "app",
		Port:      3000,
	}); err != nil {
		t.Fatal(err)
	}

	client := fake.New(dockerclient.Container{Name: "app", State: "running", Running: true})
	now := time.Now()
	mgr, err := manager.New(client, manager.Options{
		Now:          func() time.Time { return now },
		MinUptime:    time.Second,
		PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := mgr.Sync(ctx); err != nil {
		t.Fatal(err)
	}

	// The initial pass adopts the container with a fresh idle clock, so it
	// must not stop it immediately.
	reapOnce(ctx, st, mgr)
	if got := client.StopCount("app"); got != 0 {
		t.Errorf("Stop called %d times before the idle timeout elapsed, want 0", got)
	}

	// Move the clock past the route's default idle timeout.
	now = now.Add(2 * time.Duration(store.DefaultIdleTimeout))
	reapOnce(ctx, st, mgr)

	if got := client.StopCount("app"); got != 1 {
		t.Errorf("Stop called %d times after the idle timeout, want 1", got)
	}
	if got := mgr.Status("app").State; got != manager.StateStopped {
		t.Errorf("state = %q, want stopped", got)
	}
}

func TestReapOnceStopsContainersForDisabledRoutes(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Upsert(store.Route{
		Host:      "app.example.com",
		Container: "app",
		Port:      3000,
		Enabled:   store.Bool(false),
	}); err != nil {
		t.Fatal(err)
	}

	client := fake.New(dockerclient.Container{Name: "app", State: "running", Running: true})
	now := time.Now()
	mgr, err := manager.New(client, manager.Options{
		Now:          func() time.Time { return now },
		MinUptime:    time.Second,
		PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := mgr.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Duration(store.DefaultIdleTimeout))
	reapOnce(ctx, st, mgr)

	if got := client.StopCount("app"); got != 1 {
		t.Errorf("Stop called %d times for a disabled route, want 1", got)
	}
}

func TestSeedFromDockerCreatesOnlyUnambiguousRoutes(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	client := fake.New(
		dockerclient.Container{Name: "app", Ports: []int{3000}},
		dockerclient.Container{Name: "multi", Ports: []int{3000, 3001}},
		dockerclient.Container{Name: "noport"},
	)

	result, err := seedFromDocker(context.Background(), client, st)
	if err != nil {
		t.Fatalf("seedFromDocker() error = %v", err)
	}
	if !reflect.DeepEqual(result.Added, []string{"app"}) {
		t.Errorf("Added = %v, want [app]", result.Added)
	}
	if len(result.Skipped) != 2 {
		t.Errorf("Skipped = %v, want two entries", result.Skipped)
	}

	route, ok := st.Route("app")
	if !ok {
		t.Fatal("seed did not create the app route")
	}
	if route.Container != "app" || route.Port != 3000 {
		t.Errorf("route = %+v, want app:3000", route)
	}
}

func TestSeedFromDockerReportsListFailure(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	client := fake.New()
	client.ListHook = func(context.Context) ([]dockerclient.Container, error) {
		return nil, errors.New("daemon unavailable")
	}

	if _, err := seedFromDocker(context.Background(), client, st); err == nil {
		t.Fatal("seedFromDocker() error = nil, want the Docker error")
	}
}

func TestIsPublicBind(t *testing.T) {
	cases := map[string]bool{
		"0.0.0.0:8081":     true,
		":8081":            true,
		"[::]:8081":        true,
		"192.168.1.5:8081": true,
		"admin.example:80": true,
		"127.0.0.1:8081":   false,
		"localhost:8081":   false,
		"[::1]:8081":       false,
	}
	for addr, want := range cases {
		if got := isPublicBind(addr); got != want {
			t.Errorf("isPublicBind(%q) = %t, want %t", addr, got, want)
		}
	}
}
