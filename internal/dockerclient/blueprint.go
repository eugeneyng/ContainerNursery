package dockerclient

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// blueprintVersion is the schema version of the JSON written by Snapshot. A
// future field change that older nursery binaries cannot read must bump it.
const blueprintVersion = 1

// blueprintDocument is the client-owned payload inside a Blueprint.
//
// It deliberately stores Docker's own Config and HostConfig types: they already
// describe the container completely, and using them means a new Docker field
// does not require a parallel nursery field. Runtime-only data (state, mounts,
// network addresses) is excluded.
type blueprintDocument struct {
	Version           int                  `json:"version"`
	SourceContainerID string               `json:"source_container_id,omitempty"`
	Config            container.Config     `json:"config"`
	HostConfig        container.HostConfig `json:"host_config"`
	Networks          []blueprintNetwork   `json:"networks,omitempty"`
}

// blueprintNetwork is one network attachment. Endpoint is sanitized: it keeps
// the configuration supplied at create time (aliases, links, static IPs) and
// drops the addresses Docker assigned at runtime.
type blueprintNetwork struct {
	Name     string                   `json:"name"`
	Endpoint network.EndpointSettings `json:"endpoint"`
}

// Snapshot captures everything needed to recreate a container.
func (s *SDK) Snapshot(ctx context.Context, name string) (Blueprint, error) {
	result, err := s.cli.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		return nil, wrapContainerErr("inspect", name, err)
	}

	doc, err := blueprintFromInspect(result.Container)
	if err != nil {
		return nil, fmt.Errorf("snapshot container %q: %w", name, err)
	}
	encoded, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("encode blueprint for %q: %w", name, err)
	}
	return Blueprint(encoded), nil
}

// Recreate creates a container from a snapshot without starting it. Network
// attachments are replayed so Docker DNS aliases continue to work. If a
// non-primary network cannot be attached, the half-created container is
// removed instead of being left in a state where later starts would silently
// use the wrong network.
func (s *SDK) Recreate(ctx context.Context, name string, blueprint Blueprint) error {
	var doc blueprintDocument
	if err := json.Unmarshal(blueprint, &doc); err != nil {
		return fmt.Errorf("decode blueprint for %q: %w", name, err)
	}
	if doc.Version != blueprintVersion {
		return fmt.Errorf("blueprint for %q has unsupported version %d", name, doc.Version)
	}
	if doc.Config.Image == "" {
		return fmt.Errorf("blueprint for %q has no image", name)
	}

	hc := doc.HostConfig
	// A container created with --rm deletes itself when nursery stops it, so it
	// could never be started again. The snapshot always turns that off.
	hc.AutoRemove = false

	primary, extras, err := planNetworks(hc.NetworkMode, doc.Networks)
	if err != nil {
		return fmt.Errorf("blueprint for %q: %w", name, err)
	}
	if primary != nil && (hc.NetworkMode == "" || hc.NetworkMode.IsDefault()) {
		// Be explicit so Docker does not also attach its platform default.
		hc.NetworkMode = container.NetworkMode(primary.Name)
	}

	var networking *network.NetworkingConfig
	if primary != nil && !isPlatformDefaultNetwork(primary.Name) {
		endpoint := primary.Endpoint
		networking = &network.NetworkingConfig{
			EndpointsConfig: map[string]*network.EndpointSettings{primary.Name: &endpoint},
		}
	}

	// Check the extra networks before creating anything. Otherwise a network
	// removed by the same prune that removed the container would leave a
	// half-attached replacement behind.
	for _, extra := range extras {
		if _, err := s.cli.NetworkInspect(ctx, extra.Name, client.NetworkInspectOptions{}); err != nil {
			return fmt.Errorf("recreate container %q: network %q is not available: %w", name, extra.Name, err)
		}
	}

	created, err := s.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name:             name,
		Config:           &doc.Config,
		HostConfig:       &hc,
		NetworkingConfig: networking,
	})
	if err != nil {
		if errdefs.IsConflict(err) {
			return fmt.Errorf("create container %q: %w", name, ErrConflict)
		}
		return wrapContainerErr("create", name, err)
	}

	for _, extra := range extras {
		endpoint := extra.Endpoint
		if _, err := s.cli.NetworkConnect(ctx, extra.Name, client.NetworkConnectOptions{
			Container:      created.ID,
			EndpointConfig: &endpoint,
		}); err != nil {
			// Use a detached context: cleanup must still happen when the caller
			// gave up on the wake.
			removeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, removeErr := s.cli.ContainerRemove(removeCtx, created.ID, client.ContainerRemoveOptions{Force: true})
			cancel()

			if removeErr != nil {
				return fmt.Errorf("recreate container %q: connect network %q: %w (cleanup also failed: %v)", name, extra.Name, err, removeErr)
			}
			return fmt.Errorf("recreate container %q: connect network %q: %w", name, extra.Name, err)
		}
	}
	return nil
}

// blueprintFromInspect adapts Docker's inspect response into the stored schema.
func blueprintFromInspect(resp container.InspectResponse) (blueprintDocument, error) {
	if resp.Config == nil {
		return blueprintDocument{}, fmt.Errorf("inspect response has no config")
	}
	if resp.Config.Image == "" {
		return blueprintDocument{}, fmt.Errorf("inspect response has no image")
	}

	cfg := *resp.Config
	hostConfig := container.HostConfig{}
	if resp.HostConfig != nil {
		hostConfig = *resp.HostConfig
	}
	hostConfig.AutoRemove = false

	doc := blueprintDocument{
		Version:           blueprintVersion,
		SourceContainerID: resp.ID,
		Config:            cfg,
		HostConfig:        hostConfig,
	}

	if resp.NetworkSettings == nil || len(resp.NetworkSettings.Networks) == 0 {
		return doc, nil
	}

	names := make([]string, 0, len(resp.NetworkSettings.Networks))
	for name := range resp.NetworkSettings.Networks {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		endpoint := resp.NetworkSettings.Networks[name]
		if endpoint == nil {
			continue
		}
		doc.Networks = append(doc.Networks, blueprintNetwork{
			Name:     name,
			Endpoint: sanitizeEndpoint(*endpoint),
		})
	}
	return doc, nil
}

// sanitizeEndpoint keeps create-time configuration and drops operational data
// Docker fills in after the container starts.
func sanitizeEndpoint(endpoint network.EndpointSettings) network.EndpointSettings {
	return network.EndpointSettings{
		IPAMConfig: endpoint.IPAMConfig,
		Links:      endpoint.Links,
		Aliases:    endpoint.Aliases,
		DriverOpts: endpoint.DriverOpts,
		GwPriority: endpoint.GwPriority,
		MacAddress: endpoint.MacAddress,
	}
}

// planNetworks chooses the network to attach at create time and the rest to
// attach with network connect. Modes that own the network stack (host, none,
// container:<id>) get no attachments.
func planNetworks(mode container.NetworkMode, networks []blueprintNetwork) (*blueprintNetwork, []blueprintNetwork, error) {
	name := string(mode)
	switch name {
	case "host", "none":
		return nil, nil, nil
	}
	if strings.HasPrefix(name, "container:") {
		return nil, nil, nil
	}
	if len(networks) == 0 {
		// No network data to replay. Let HostConfig.NetworkMode decide; Docker
		// will fail the create if the named network no longer exists.
		return nil, nil, nil
	}

	index := -1
	switch name {
	case "", "default":
		// Platform default: prefer bridge, then nat on Windows.
		index = networkIndex(networks, network.NetworkBridge)
		if index < 0 {
			index = networkIndex(networks, network.NetworkNat)
		}
		if index < 0 {
			index = 0
		}
	default:
		index = networkIndex(networks, name)
		if index < 0 {
			// An explicitly named network disappeared. Do not silently attach
			// the container to a different one: let NetworkMode fail the create
			// with Docker's own "network not found" message.
			return nil, nil, fmt.Errorf("network %q from the blueprint no longer exists", name)
		}
	}

	primary := networks[index]
	extras := make([]blueprintNetwork, 0, len(networks)-1)
	for i := range networks {
		if i == index {
			continue
		}
		extras = append(extras, networks[i])
	}
	return &primary, extras, nil
}

func networkIndex(networks []blueprintNetwork, name string) int {
	for i := range networks {
		if networks[i].Name == name {
			return i
		}
	}
	return -1
}

// isPlatformDefaultNetwork reports whether a network is the built-in default.
// Docker attaches these through NetworkMode alone; user-defined aliases and
// static addresses are not supported there, so passing an EndpointsConfig can
// fail or be ignored depending on the daemon.
func isPlatformDefaultNetwork(name string) bool {
	return name == network.NetworkBridge || name == network.NetworkNat
}
