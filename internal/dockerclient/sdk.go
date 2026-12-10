package dockerclient

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// SDK implements Client using the official Moby/Docker client.
type SDK struct {
	cli *client.Client
}

// Compile-time proof that SDK satisfies the interface the rest of nursery uses.
var _ Client = (*SDK)(nil)

// New builds a client from the standard Docker environment variables
// (DOCKER_HOST, DOCKER_TLS_VERIFY, DOCKER_CERT_PATH, DOCKER_API_VERSION).
//
// API version negotiation is on by default in the current client, so nursery
// works against older daemons without hard-coding an API version. New does not
// contact the daemon; call Ping when a startup check is wanted.
func New() (*SDK, error) {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, fmt.Errorf("create docker client: %w", err)
	}
	return &SDK{cli: cli}, nil
}

// Close releases the client's transport resources.
func (s *SDK) Close() error { return s.cli.Close() }

// Ping verifies that the daemon is reachable and speaking a compatible API.
func (s *SDK) Ping(ctx context.Context) error {
	if _, err := s.cli.Ping(ctx, client.PingOptions{}); err != nil {
		return fmt.Errorf("ping docker: %w", err)
	}
	return nil
}

// List returns all containers, sorted by name so both the admin page and the
// seeding report are stable from run to run.
func (s *SDK) List(ctx context.Context) ([]Container, error) {
	result, err := s.cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}

	out := make([]Container, 0, len(result.Items))
	for _, summary := range result.Items {
		c := containerFromSummary(summary)
		if c.Name == "" {
			// A container always has a name, but skipping an empty one is
			// better than creating an unroutable entry in the admin table.
			continue
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Inspect returns one container by name or ID.
func (s *SDK) Inspect(ctx context.Context, name string) (Container, error) {
	result, err := s.cli.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		return Container{}, wrapContainerErr("inspect", name, err)
	}
	return containerFromInspect(result.Container), nil
}

// Start starts a container. Docker answers 304 when the container is already
// running; that is exactly the no-op nursery wants.
func (s *SDK) Start(ctx context.Context, name string) error {
	if _, err := s.cli.ContainerStart(ctx, name, client.ContainerStartOptions{}); err != nil {
		if errdefs.IsNotModified(err) {
			return nil
		}
		return wrapContainerErr("start", name, err)
	}
	return nil
}

// Stop sends the container's stop signal and waits up to timeout for it to
// exit before Docker force-kills it.
//
// A container that is already stopped, or has been removed entirely, is
// treated as success: the caller's intent ("this should not be running") is
// already satisfied.
func (s *SDK) Stop(ctx context.Context, name string, timeout time.Duration) error {
	seconds := stopTimeoutSeconds(timeout)

	_, err := s.cli.ContainerStop(ctx, name, client.ContainerStopOptions{Timeout: &seconds})
	if err != nil {
		if errdefs.IsNotModified(err) || errdefs.IsNotFound(err) {
			return nil
		}
		return wrapContainerErr("stop", name, err)
	}
	return nil
}

// stopTimeoutSeconds converts a duration to Docker's whole-second timeout,
// rounding up so a sub-second grace period does not become an immediate kill,
// and never returning a negative value.
func stopTimeoutSeconds(timeout time.Duration) int {
	seconds := int(timeout / time.Second)
	if timeout%time.Second != 0 {
		seconds++
	}
	if seconds < 0 {
		seconds = 0
	}
	return seconds
}

// wrapContainerErr turns the SDK's not-found error into our sentinel while
// keeping the operation and container name in the message.
func wrapContainerErr(op, name string, err error) error {
	if errdefs.IsNotFound(err) {
		return fmt.Errorf("%s container %q: %w", op, name, ErrNotFound)
	}
	return fmt.Errorf("%s container %q: %w", op, name, err)
}

// containerFromSummary adapts Docker's list response.
func containerFromSummary(summary container.Summary) Container {
	c := Container{
		ID:      summary.ID,
		Image:   summary.Image,
		State:   string(summary.State),
		Running: summary.State == container.StateRunning,
		Health:  HealthNone,
		Ports:   summaryPorts(summary.Ports),
	}
	if len(summary.Names) > 0 {
		// Docker list names are prefixed with a slash: "/app".
		c.Name = strings.TrimPrefix(summary.Names[0], "/")
	}
	if summary.Health != nil {
		c.Health = healthFromStatus(summary.Health.Status)
	}
	return c
}

// containerFromInspect adapts Docker's inspect response.
func containerFromInspect(resp container.InspectResponse) Container {
	c := Container{
		ID:     resp.ID,
		Name:   strings.TrimPrefix(resp.Name, "/"),
		Health: HealthNone,
	}
	if resp.Config != nil {
		c.Image = resp.Config.Image
	}
	if resp.State != nil {
		c.State = string(resp.State.Status)
		c.Running = resp.State.Running
		if resp.State.Health != nil {
			c.Health = healthFromStatus(resp.State.Health.Status)
		}
	}
	c.Ports = inspectPorts(resp)
	return c
}

// summaryPorts extracts the container-side TCP ports from a list response.
// UDP and SCTP are ignored because nursery only proxies HTTP(S), and the host
// port is irrelevant: nursery dials the container port directly.
func summaryPorts(ports []container.PortSummary) []int {
	out := make([]int, 0, len(ports))
	for _, port := range ports {
		if port.Type != "tcp" {
			continue
		}
		out = append(out, int(port.PrivatePort))
	}
	return uniqueSortedPorts(out)
}

// inspectPorts merges the two places Docker records ports: the image's exposed
// ports (Config.ExposedPorts) and the network bindings actually configured for
// this container. The union covers both "EXPOSE 3000" images and containers
// with explicit port mappings.
func inspectPorts(resp container.InspectResponse) []int {
	out := make([]int, 0)
	if resp.Config != nil {
		for port := range resp.Config.ExposedPorts {
			if string(port.Proto()) == "tcp" {
				out = append(out, int(port.Num()))
			}
		}
	}
	if resp.NetworkSettings != nil {
		for port := range resp.NetworkSettings.Ports {
			if string(port.Proto()) == "tcp" {
				out = append(out, int(port.Num()))
			}
		}
	}
	return uniqueSortedPorts(out)
}

// healthFromStatus maps Docker's health enum onto ours. Unknown values are
// treated as "no healthcheck", which falls back to the TCP probe rather than
// blocking forever on a status we do not understand.
func healthFromStatus(status container.HealthStatus) Health {
	switch status {
	case container.Healthy:
		return HealthHealthy
	case container.Unhealthy:
		return HealthUnhealthy
	case container.Starting:
		return HealthStarting
	case container.NoHealthcheck:
		return HealthNone
	default:
		return HealthNone
	}
}

// uniqueSortedPorts removes duplicates and impossible values and sorts the
// result. Docker reports one entry per protocol, so a container exposing both
// 80/tcp and 80/udp would otherwise appear twice.
func uniqueSortedPorts(ports []int) []int {
	seen := make(map[int]struct{}, len(ports))
	out := make([]int, 0, len(ports))
	for _, port := range ports {
		if port < 1 || port > 65535 {
			continue
		}
		if _, exists := seen[port]; exists {
			continue
		}
		seen[port] = struct{}{}
		out = append(out, port)
	}
	sort.Ints(out)
	return out
}
