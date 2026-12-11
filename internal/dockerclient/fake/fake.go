// Package fake provides an in-memory dockerclient.Client for tests.
//
// It is a separate package rather than a _test.go file because more than one
// package's tests need it, and because a fake that lives next to the interface
// documents what the interface is expected to do.
package fake

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"

	"nursery/internal/dockerclient"
)

// Fake is a concurrency-safe Client backed by a map of containers.
//
// The default behavior is enough for most tests: Start flips a container to
// running, Stop flips it to exited, Snapshot encodes the name and image, and
// Recreate inserts a created container. List/Inspect read the map. Hooks let a
// test simulate failures, slow starts, or health transitions. A hook replaces
// the default behavior.
//
// Hooks are called without the fake's lock held, so they may read or mutate the
// fake. The OnStart callback is the exception: it runs while the started
// container is being written and must not call Fake methods.
type Fake struct {
	mu         sync.Mutex
	containers map[string]dockerclient.Container
	starts     map[string]int
	stops      map[string]int
	snapshots  map[string]int
	recreates  map[string]int

	PingHook    func(context.Context) error
	ListHook    func(context.Context) ([]dockerclient.Container, error)
	InspectHook func(context.Context, string) (dockerclient.Container, error)
	StartHook   func(context.Context, string) error
	StopHook    func(context.Context, string, time.Duration) error

	SnapshotHook func(context.Context, string) (dockerclient.Blueprint, error)
	RecreateHook func(context.Context, string, dockerclient.Blueprint) error

	// OnStart runs after a successful default Start, before the container is
	// stored. It is the easy way to simulate a healthcheck that is starting or
	// unhealthy immediately after boot.
	OnStart func(*dockerclient.Container)
}

// Compile-time proof that Fake satisfies the same interface as the real client.
var _ dockerclient.Client = (*Fake)(nil)

// New returns a Fake containing the given containers, keyed by name.
func New(containers ...dockerclient.Container) *Fake {
	f := &Fake{
		containers: make(map[string]dockerclient.Container, len(containers)),
		starts:     make(map[string]int),
		stops:      make(map[string]int),
		snapshots:  make(map[string]int),
		recreates:  make(map[string]int),
	}
	for _, c := range containers {
		f.containers[c.Name] = c
	}
	return f
}

// Set adds or replaces a container.
func (f *Fake) Set(c dockerclient.Container) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.containers[c.Name] = c
}

// Get returns a copy of a container.
func (f *Fake) Get(name string) (dockerclient.Container, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.containers[name]
	return c, ok
}

// Remove deletes a container, simulating docker prune's effect on a stopped
// container.
func (f *Fake) Remove(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.containers, name)
}

// SnapshotCount reports how many times Snapshot was called for a container,
// including calls that failed.
func (f *Fake) SnapshotCount(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snapshots[name]
}

// RecreateCount reports how many times Recreate was called for a container,
// including calls that failed.
func (f *Fake) RecreateCount(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.recreates[name]
}

// StartCount reports how many times Start was called for a container, including
// calls that failed. It is the assertion used to prove singleflight behavior.
func (f *Fake) StartCount(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts[name]
}

// StopCount reports how many times Stop was called for a container.
func (f *Fake) StopCount(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stops[name]
}

// Ping reports success unless PingHook says otherwise.
func (f *Fake) Ping(ctx context.Context) error {
	if f.PingHook != nil {
		return f.PingHook(ctx)
	}
	return nil
}

// List returns every container sorted by name.
func (f *Fake) List(ctx context.Context) ([]dockerclient.Container, error) {
	if f.ListHook != nil {
		return f.ListHook(ctx)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]dockerclient.Container, 0, len(f.containers))
	for _, c := range f.containers {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Inspect returns one container.
func (f *Fake) Inspect(ctx context.Context, name string) (dockerclient.Container, error) {
	if f.InspectHook != nil {
		return f.InspectHook(ctx, name)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.containers[name]
	if !ok {
		return dockerclient.Container{}, fmt.Errorf("inspect %q: %w", name, dockerclient.ErrNotFound)
	}
	return c, nil
}

// Start starts a container. By default it becomes running with whatever health
// state already exists; use OnStart or StartHook to simulate a real app boot.
func (f *Fake) Start(ctx context.Context, name string) error {
	f.mu.Lock()
	f.starts[name]++
	hook := f.StartHook
	f.mu.Unlock()

	if hook != nil {
		return hook(ctx, name)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.containers[name]
	if !ok {
		return fmt.Errorf("start %q: %w", name, dockerclient.ErrNotFound)
	}
	c.Running = true
	c.State = "running"
	if f.OnStart != nil {
		f.OnStart(&c)
	}
	f.containers[name] = c
	return nil
}

// Stop stops a container. A stopped or missing container is already in the
// desired state, matching the real client's idempotent behavior.
func (f *Fake) Stop(ctx context.Context, name string, timeout time.Duration) error {
	f.mu.Lock()
	f.stops[name]++
	hook := f.StopHook
	f.mu.Unlock()

	if hook != nil {
		return hook(ctx, name, timeout)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.containers[name]
	if !ok {
		return nil
	}
	c.Running = false
	c.State = "exited"
	f.containers[name] = c
	return nil
}

// Snapshot returns an opaque blueprint describing the container. Tests do not
// need a real Docker config; capturing the name and image is enough to prove
// the manager saved something for the right container.
func (f *Fake) Snapshot(ctx context.Context, name string) (dockerclient.Blueprint, error) {
	f.mu.Lock()
	f.snapshots[name]++
	hook := f.SnapshotHook
	f.mu.Unlock()

	if hook != nil {
		return hook(ctx, name)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.containers[name]
	if !ok {
		return nil, fmt.Errorf("snapshot %q: %w", name, dockerclient.ErrNotFound)
	}
	encoded, err := json.Marshal(map[string]string{"name": c.Name, "image": c.Image})
	if err != nil {
		return nil, err
	}
	return dockerclient.Blueprint(encoded), nil
}

// Recreate inserts a created (not running) container, mirroring the real
// client's behavior of creating and leaving the start to the caller.
func (f *Fake) Recreate(ctx context.Context, name string, blueprint dockerclient.Blueprint) error {
	f.mu.Lock()
	f.recreates[name]++
	hook := f.RecreateHook
	f.mu.Unlock()

	if hook != nil {
		return hook(ctx, name, blueprint)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if _, exists := f.containers[name]; exists {
		return fmt.Errorf("recreate %q: %w", name, dockerclient.ErrConflict)
	}
	f.containers[name] = dockerclient.Container{
		Name:   name,
		State:  "created",
		Health: dockerclient.HealthNone,
	}
	return nil
}
