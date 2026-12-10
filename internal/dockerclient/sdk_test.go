package dockerclient

import (
	"reflect"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
)

func TestHealthFromStatus(t *testing.T) {
	cases := map[container.HealthStatus]Health{
		container.Healthy:       HealthHealthy,
		container.Unhealthy:     HealthUnhealthy,
		container.Starting:      HealthStarting,
		container.NoHealthcheck: HealthNone,
		"something-new":         HealthNone, // unknown values fall back to the TCP probe
	}
	for status, want := range cases {
		if got := healthFromStatus(status); got != want {
			t.Errorf("healthFromStatus(%q) = %q, want %q", status, got, want)
		}
	}
}

func TestSummaryPorts(t *testing.T) {
	ports := []container.PortSummary{
		{PrivatePort: 3000, Type: "tcp"},
		{PrivatePort: 3000, Type: "tcp"}, // duplicate protocol entry
		{PrivatePort: 53, Type: "udp"},   // not proxied by nursery
		{PrivatePort: 8080, Type: "tcp"},
		{PrivatePort: 0, Type: "tcp"}, // impossible, ignored
	}
	got := summaryPorts(ports)
	want := []int{3000, 8080}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("summaryPorts() = %v, want %v", got, want)
	}
}

func TestInspectPorts(t *testing.T) {
	resp := container.InspectResponse{
		Config: &container.Config{
			ExposedPorts: network.PortSet{
				network.MustParsePort("3000/tcp"): {},
				network.MustParsePort("53/udp"):   {},
			},
		},
		NetworkSettings: &container.NetworkSettings{
			Ports: network.PortMap{
				network.MustParsePort("8080/tcp"): nil,
				network.MustParsePort("3000/tcp"): nil, // duplicate of the exposed port
			},
		},
	}
	got := inspectPorts(resp)
	want := []int{3000, 8080}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("inspectPorts() = %v, want %v", got, want)
	}
}

func TestContainerFromSummary(t *testing.T) {
	summary := container.Summary{
		ID:     "abc123",
		Names:  []string{"/app"},
		Image:  "app:latest",
		State:  container.StateRunning,
		Health: &container.HealthSummary{Status: container.Healthy},
		Ports:  []container.PortSummary{{PrivatePort: 3000, Type: "tcp"}},
	}
	got := containerFromSummary(summary)
	want := Container{
		ID:      "abc123",
		Name:    "app",
		Image:   "app:latest",
		State:   "running",
		Running: true,
		Health:  HealthHealthy,
		Ports:   []int{3000},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("containerFromSummary() = %+v, want %+v", got, want)
	}
}

func TestContainerFromInspect(t *testing.T) {
	resp := container.InspectResponse{
		ID:   "abc123",
		Name: "/app",
		Config: &container.Config{
			Image: "app:latest",
			ExposedPorts: network.PortSet{
				network.MustParsePort("3000/tcp"): {},
			},
		},
		State: &container.State{
			Status:  container.StateRunning,
			Running: true,
			Health:  &container.Health{Status: container.Starting},
		},
	}
	got := containerFromInspect(resp)
	want := Container{
		ID:      "abc123",
		Name:    "app",
		Image:   "app:latest",
		State:   "running",
		Running: true,
		Health:  HealthStarting,
		Ports:   []int{3000},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("containerFromInspect() = %+v, want %+v", got, want)
	}
}

func TestStopTimeoutSeconds(t *testing.T) {
	cases := []struct {
		in   time.Duration
		want int
	}{
		{0, 0},
		{500 * time.Millisecond, 1},
		{time.Second, 1},
		{10*time.Second + time.Millisecond, 11},
		{-time.Second, 0},
	}
	for _, tc := range cases {
		if got := stopTimeoutSeconds(tc.in); got != tc.want {
			t.Errorf("stopTimeoutSeconds(%s) = %d, want %d", tc.in, got, tc.want)
		}
	}
}
