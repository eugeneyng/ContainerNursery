// Package dockerclient is nursery's narrow view of the Docker API.
//
// The manager needs to list, inspect, start, stop, and (when recreation is
// enabled) snapshot and recreate containers, so that is all this package
// exposes. Keeping the interface small has two benefits: the Docker SDK stays
// out of the rest of the codebase, and tests can swap in an in-memory fake
// without a daemon.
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

// ErrConflict is returned when creating a container whose name is already
// taken. It is separate from ErrNotFound so a recreate can tell "something
// created it while I was working" from "the container is still gone".
var ErrConflict = errors.New("container name is already in use")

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

// Blueprint is an opaque, client-owned description of a container: enough
// Docker configuration to recreate it after Docker has removed it. Central code
// treats it as bytes; only the client implementation interprets it.
type Blueprint []byte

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
	// Snapshot captures a container's configuration so it can be recreated
	// later. It returns ErrNotFound when the container no longer exists.
	Snapshot(ctx context.Context, name string) (Blueprint, error)
	// Recreate creates a container from a snapshot. The caller starts it
	// separately, so a failed readiness check leaves the normal stop path in
	// charge. It returns ErrConflict when the name is already taken.
	Recreate(ctx context.Context, name string, blueprint Blueprint) error
}
