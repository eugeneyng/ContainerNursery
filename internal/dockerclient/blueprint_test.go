package dockerclient

import (
	"encoding/json"
	"net/netip"
	"reflect"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
)

func TestBlueprintFromInspectSanitizes(t *testing.T) {
	resp := container.InspectResponse{
		ID: "abc123",
		Config: &container.Config{
			Image: "app:latest",
			Env:   []string{"SECRET=value"},
		},
		HostConfig: &container.HostConfig{
			AutoRemove:  true,
			NetworkMode: "appnet",
		},
		NetworkSettings: &container.NetworkSettings{
			Networks: map[string]*network.EndpointSettings{
				"nursery": {
					Aliases:   []string{"app"},
					NetworkID: "net-1",
					IPAddress: netip.MustParseAddr("172.18.0.5"),
					DNSNames:  []string{"app.nursery"},
				},
				"appnet": {
					Aliases: []string{"web"},
					Gateway: netip.MustParseAddr("172.19.0.1"),
				},
			},
		},
	}

	doc, err := blueprintFromInspect(resp)
	if err != nil {
		t.Fatalf("blueprintFromInspect() error = %v", err)
	}
	if doc.Version != blueprintVersion {
		t.Errorf("Version = %d, want %d", doc.Version, blueprintVersion)
	}
	if doc.SourceContainerID != "abc123" {
		t.Errorf("SourceContainerID = %q", doc.SourceContainerID)
	}
	if doc.Config.Image != "app:latest" || len(doc.Config.Env) != 1 {
		t.Errorf("Config was not preserved: %+v", doc.Config)
	}
	if doc.HostConfig.AutoRemove {
		t.Error("AutoRemove was preserved; a recreated container would delete itself on stop")
	}
	if len(doc.Networks) != 2 {
		t.Fatalf("len(Networks) = %d, want 2", len(doc.Networks))
	}
	// Names are sorted so the file is deterministic.
	if doc.Networks[0].Name != "appnet" || doc.Networks[1].Name != "nursery" {
		t.Fatalf("network order = %q, %q", doc.Networks[0].Name, doc.Networks[1].Name)
	}
	if got := doc.Networks[0].Endpoint.Aliases; !reflect.DeepEqual(got, []string{"web"}) {
		t.Errorf("appnet aliases = %v", got)
	}
	nursery := doc.Networks[1].Endpoint
	if !reflect.DeepEqual(nursery.Aliases, []string{"app"}) {
		t.Errorf("nursery aliases = %v", nursery.Aliases)
	}
	if nursery.NetworkID != "" || nursery.IPAddress.IsValid() || nursery.DNSNames != nil {
		t.Errorf("runtime network data was not removed: %+v", nursery)
	}
}

func TestSanitizeEndpointDropsRuntimeFields(t *testing.T) {
	in := network.EndpointSettings{
		Aliases:    []string{"alias"},
		Links:      []string{"other:alias"},
		DriverOpts: map[string]string{"opt": "value"},
		GwPriority: 5,
		NetworkID:  "network-id",
		EndpointID: "endpoint-id",
		Gateway:    netip.MustParseAddr("172.18.0.1"),
		IPAddress:  netip.MustParseAddr("172.18.0.9"),
		DNSNames:   []string{"dns"},
	}
	got := sanitizeEndpoint(in)
	if !reflect.DeepEqual(got.Aliases, in.Aliases) ||
		!reflect.DeepEqual(got.Links, in.Links) ||
		!reflect.DeepEqual(got.DriverOpts, in.DriverOpts) ||
		got.GwPriority != in.GwPriority {
		t.Errorf("create-time fields were not preserved: %+v", got)
	}
	if got.NetworkID != "" || got.EndpointID != "" || got.Gateway.IsValid() ||
		got.IPAddress.IsValid() || got.DNSNames != nil {
		t.Errorf("runtime fields were not cleared: %+v", got)
	}
}

func TestBlueprintDocumentJSONRoundTrip(t *testing.T) {
	doc := blueprintDocument{
		Version:           blueprintVersion,
		SourceContainerID: "abc123",
		Config: container.Config{
			Image:  "app:latest",
			Env:    []string{"A=B"},
			Labels: map[string]string{"com.example/role": "web"},
			ExposedPorts: network.PortSet{
				network.MustParsePort("3000/tcp"): {},
			},
		},
		HostConfig: container.HostConfig{
			NetworkMode: "appnet",
			RestartPolicy: container.RestartPolicy{
				Name: container.RestartPolicyUnlessStopped,
			},
			PortBindings: network.PortMap{
				network.MustParsePort("3000/tcp"): []network.PortBinding{{HostPort: "3000"}},
			},
		},
		Networks: []blueprintNetwork{
			{Name: "appnet", Endpoint: network.EndpointSettings{Aliases: []string{"web"}}},
		},
	}

	encoded, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	var decoded blueprintDocument
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if !reflect.DeepEqual(decoded, doc) {
		t.Errorf("round trip changed the blueprint:\n got %+v\nwant %+v", decoded, doc)
	}
}

func TestIsPlatformDefaultNetwork(t *testing.T) {
	if !isPlatformDefaultNetwork("bridge") || !isPlatformDefaultNetwork("nat") {
		t.Error("platform default networks were not recognized")
	}
	if isPlatformDefaultNetwork("nursery") {
		t.Error("a user-defined network was treated as a platform default")
	}
}

func TestPlanNetworks(t *testing.T) {
	nets := []blueprintNetwork{
		{Name: "appnet", Endpoint: network.EndpointSettings{Aliases: []string{"web"}}},
		{Name: "nursery", Endpoint: network.EndpointSettings{Aliases: []string{"app"}}},
	}
	bridge := []blueprintNetwork{
		{Name: "bridge"},
		{Name: "other"},
	}

	tests := []struct {
		name        string
		mode        container.NetworkMode
		nets        []blueprintNetwork
		wantPrimary string
		wantExtras  []string
		wantErr     bool
	}{
		{name: "named network", mode: "appnet", nets: nets, wantPrimary: "appnet", wantExtras: []string{"nursery"}},
		{name: "default prefers bridge", mode: "default", nets: bridge, wantPrimary: "bridge", wantExtras: []string{"other"}},
		{name: "empty mode falls back to first", mode: "", nets: nets, wantPrimary: "appnet", wantExtras: []string{"nursery"}},
		{name: "host has no attachments", mode: "host", nets: nets},
		{name: "none has no attachments", mode: "none", nets: nets},
		{name: "container mode has no attachments", mode: "container:abc", nets: nets},
		{name: "missing named network is an error", mode: "gone", nets: nets, wantErr: true},
		{name: "no network data", mode: "appnet", nets: nil},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			primary, extras, err := planNetworks(tc.mode, tc.nets)
			if tc.wantErr {
				if err == nil {
					t.Fatal("planNetworks() error = nil, want an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("planNetworks() error = %v", err)
			}
			gotPrimary := ""
			if primary != nil {
				gotPrimary = primary.Name
			}
			if gotPrimary != tc.wantPrimary {
				t.Errorf("primary = %q, want %q", gotPrimary, tc.wantPrimary)
			}
			gotExtras := make([]string, 0, len(extras))
			for _, extra := range extras {
				gotExtras = append(gotExtras, extra.Name)
			}
			if len(gotExtras) != len(tc.wantExtras) {
				t.Errorf("extras = %v, want %v", gotExtras, tc.wantExtras)
			} else {
				for i := range gotExtras {
					if gotExtras[i] != tc.wantExtras[i] {
						t.Errorf("extras = %v, want %v", gotExtras, tc.wantExtras)
						break
					}
				}
			}
		})
	}
}
