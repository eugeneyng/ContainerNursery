// Package dockerclient is nursery's narrow view of the Docker API.
//
// The manager only needs to list, inspect, start, and stop containers, so that
// is all this package exposes. Keeping the interface small has two benefits:
// the Docker SDK stays out of the rest of the codebase, and tests can swap in
// an in-memory fake without a daemon.
package dockerclient

import (
	"context"
	"errors"
	"time"
)

// ErrNotFound is returned when the named container does not exist. Callers can
// use errors.Is to distinguish "the container was removed" from a transient
// Docker failure worth retrying.
var ErrNotFound = errors.New("container not found")

// Health is the container's healthcheck state. Docker reports "none" when the
// container has no healthcheck configured; nursery falls back to a TCP probe in
// that case.
type Health string

const (
	HealthNone      Health = "none"
	HealthStarting  Health = "starting"
	HealthHealthy   Health = "healthy"
	HealthUnhealthy Health = "unhealthy"
)

// Container is a backend as nursery sees it. It is deliberately smaller than
// Docker's own inspect response: only the fields used for routing, readiness,
// and the admin table are kept.
type Container struct {
	ID      string
	Name    string // container name without Docker's leading slash
	Image   string // image name, not the image ID
	State   string // created, running, exited, paused, ...
	Running bool
	Health  Health
	Ports   []int // distinct TCP ports the image exposes
}

// Client is the subset of Docker operations nursery depends on.
type Client interface {
	// Ping checks that the daemon is reachable.
	Ping(ctx context.Context) error
	// List returns every container, running or not.
	List(ctx context.Context) ([]Container, error)
	// Inspect returns one container by name or ID.
	Inspect(ctx context.Context, name string) (Container, error)
	// Start starts a stopped container. Starting an already-running container
	// is not an error.
	Start(ctx context.Context, name string) error
	// Stop stops a container, giving it timeout to shut down gracefully.
	// Stopping an already-stopped or removed container is not an error.
	Stop(ctx context.Context, name string, timeout time.Duration) error
}
