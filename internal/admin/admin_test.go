package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nursery/internal/blueprint"
	"nursery/internal/dockerclient"
	"nursery/internal/dockerclient/fake"
	"nursery/internal/manager"
	"nursery/internal/store"
)

// testEnv is a fully wired admin handler backed by a temporary route file and
// the in-memory Docker client.
type testEnv struct {
	admin   *Admin
	server  *httptest.Server
	store   *store.Store
	docker  *fake.Fake
	manager *manager.Manager
}

func newTestEnv(t *testing.T, containers ...dockerclient.Container) *testEnv {
	t.Helper()

	path := filepath.Join(t.TempDir(), "config.yaml")
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open() error = %v", err)
	}
	fc := fake.New(containers...)
	mgr, err := manager.New(fc, manager.Options{
		StartTimeout: 2 * time.Second,
		PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("manager.New() error = %v", err)
	}
	a, err := New(st, mgr, fc, Options{})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)

	return &testEnv{admin: a, server: srv, store: st, docker: fc, manager: mgr}
}

// do sends a request and returns the response with its body already read.
func (e *testEnv) do(t *testing.T, method, path string, body any) (*http.Response, []byte) {
	t.Helper()

	var reader *bytes.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(data)
	} else {
		reader = bytes.NewReader(nil)
	}

	req, err := http.NewRequest(method, e.server.URL+path, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()

	var buf bytes.Buffer
	if _, err := buf.ReadFrom(res.Body); err != nil {
		t.Fatalf("read body: %v", err)
	}
	return res, buf.Bytes()
}

func (e *testEnv) mustRoute(t *testing.T, route store.Route) {
	t.Helper()
	if err := e.store.Upsert(route); err != nil {
		t.Fatalf("store.Upsert() error = %v", err)
	}
}

func TestIndexServesEmbeddedPageWithLockedDownHeaders(t *testing.T) {
	env := newTestEnv(t)
	res, body := env.do(t, http.MethodGet, "/", nil)

	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.StatusCode)
	}
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q, want text/html", ct)
	}
	if !strings.Contains(string(body), "<title>Nursery</title>") {
		t.Error("index body does not contain the page title")
	}
	if got := res.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	if got := res.Header.Get("X-Frame-Options"); got != "DENY" {
		t.Errorf("X-Frame-Options = %q, want DENY", got)
	}
	if csp := res.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("Content-Security-Policy = %q, want frame-ancestors 'none'", csp)
	}
}

func TestStateMergesRoutesAndContainers(t *testing.T) {
	env := newTestEnv(t,
		dockerclient.Container{Name: "app", Image: "app:latest", State: "running", Running: true, Health: dockerclient.HealthHealthy, Ports: []int{3000}},
	)
	env.mustRoute(t, store.Route{Host: "app.example.com", Container: "app", Port: 3000})
	env.mustRoute(t, store.Route{Host: "db.example.com", Target: "10.0.0.9", Port: 5432})

	res, body := env.do(t, http.MethodGet, "/api/state", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.StatusCode, body)
	}

	var got stateResponse
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if got.Defaults.IdleTimeout != "15m" {
		t.Errorf("defaults.idle_timeout = %q, want 15m", got.Defaults.IdleTimeout)
	}
	if got.Defaults.StartTimeout != "1m" {
		t.Errorf("defaults.start_timeout = %q, want 1m", got.Defaults.StartTimeout)
	}
	if len(got.Routes) != 2 {
		t.Fatalf("routes = %d, want 2", len(got.Routes))
	}

	byHost := make(map[string]routeView, len(got.Routes))
	for _, route := range got.Routes {
		byHost[route.Host] = route
	}
	app, ok := byHost["app.example.com"]
	if !ok {
		t.Fatal("app.example.com route is missing from the state response")
	}
	if app.IdleTimeout != "15m" || app.IdleOverride != "" {
		t.Errorf("app idle = %q override %q, want inherited 15m", app.IdleTimeout, app.IdleOverride)
	}
	// Sync adopts the running container, so the route should report running
	// even though the manager had not seen it before this request.
	if app.State != string(manager.StateRunning) {
		t.Errorf("app state = %q, want running", app.State)
	}
	if external := byHost["db.example.com"]; external.State != "external" {
		t.Errorf("target-only route state = %q, want external", external.State)
	}

	if len(got.Containers) != 1 {
		t.Fatalf("containers = %d, want 1", len(got.Containers))
	}
	if hosts := got.Containers[0].Hosts; len(hosts) != 1 || hosts[0] != "app.example.com" {
		t.Errorf("container hosts = %v, want [app.example.com]", hosts)
	}
}

func TestStateReportsRecreateAndBlueprintAvailability(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	fc := fake.New(dockerclient.Container{
		Name: "app", Image: "app:latest", State: "running", Running: true, Health: dockerclient.HealthHealthy,
	})
	blueprints, err := blueprint.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := manager.New(fc, manager.Options{
		StartTimeout:    2 * time.Second,
		PollInterval:    time.Millisecond,
		RecreateMissing: true,
		Blueprints:      blueprints,
	})
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(st, mgr, fc, Options{})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)
	env := &testEnv{admin: a, server: srv, store: st, docker: fc, manager: mgr}

	env.mustRoute(t, store.Route{Host: "app.example.com", Container: "app", Port: 3000})
	if err := mgr.RecordBlueprints(context.Background(), []string{"app"}); err != nil {
		t.Fatal(err)
	}

	res, body := env.do(t, http.MethodGet, "/api/state", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.StatusCode, body)
	}
	var got stateResponse
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if !got.RecreateMissing {
		t.Error("recreate_missing = false, want true")
	}
	if got.BlueprintDir != blueprints.Dir() {
		t.Errorf("blueprint_dir = %q, want %q", got.BlueprintDir, blueprints.Dir())
	}
	if len(got.Routes) != 1 || !got.Routes[0].Blueprint {
		t.Errorf("route blueprint = false, want true: %+v", got.Routes)
	}

	// A pruned container keeps its blueprint and is reported as missing.
	fc.Remove("app")
	res, body = env.do(t, http.MethodGet, "/api/state", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status after prune = %d, body = %s", res.StatusCode, body)
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Routes) != 1 {
		t.Fatalf("routes after prune = %d, want 1", len(got.Routes))
	}
	if got.Routes[0].State != string(manager.StateMissing) {
		t.Errorf("route state after prune = %q, want missing", got.Routes[0].State)
	}
	if !got.Routes[0].Blueprint {
		t.Error("blueprint disappeared after the container was removed")
	}
	if got.Routes[0].LastError == "" {
		t.Error("missing route has no explanatory last_error")
	}
}

func TestStateStillWorksWhenDockerIsDown(t *testing.T) {
	env := newTestEnv(t)
	env.mustRoute(t, store.Route{Host: "app.example.com", Container: "app", Port: 3000})
	env.docker.ListHook = func(context.Context) ([]dockerclient.Container, error) {
		return nil, errors.New("daemon is asleep")
	}

	res, body := env.do(t, http.MethodGet, "/api/state", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.StatusCode, body)
	}
	var got stateResponse
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.DockerError, "daemon is asleep") {
		t.Errorf("docker_error = %q, want the daemon error", got.DockerError)
	}
	if len(got.Routes) != 1 {
		t.Errorf("routes = %d, want the route table to survive a Docker outage", len(got.Routes))
	}
}

func TestMutationsRequireJSON(t *testing.T) {
	env := newTestEnv(t)
	req, err := http.NewRequest(http.MethodPost, env.server.URL+"/api/routes", strings.NewReader("host=app"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusUnsupportedMediaType {
		t.Errorf("status = %d, want 415", res.StatusCode)
	}

	// GET and HEAD must not need a JSON content type.
	res2, _ := env.do(t, http.MethodGet, "/api/state", nil)
	if res2.StatusCode != http.StatusOK {
		t.Errorf("GET status = %d, want 200", res2.StatusCode)
	}
}

func TestMutationsRejectCrossOrigin(t *testing.T) {
	env := newTestEnv(t)
	req, err := http.NewRequest(http.MethodPost, env.server.URL+"/api/routes", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://evil.example")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Errorf("status = %d, want 403", res.StatusCode)
	}
}

func TestSameOrigin(t *testing.T) {
	cases := []struct {
		name    string
		origin  string
		fetch   string
		wantErr bool
	}{
		{name: "no origin", wantErr: false},
		{name: "same origin", origin: "http://example.com", wantErr: false},
		{name: "different origin", origin: "http://evil.example", wantErr: true},
		{name: "invalid origin", origin: "://nope", wantErr: true},
		{name: "cross-site fetch", fetch: "cross-site", wantErr: true},
		{name: "direct navigation", fetch: "none", wantErr: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://example.com/api/routes", nil)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.fetch != "" {
				req.Header.Set("Sec-Fetch-Site", tc.fetch)
			}
			err := sameOrigin(req)
			if (err != nil) != tc.wantErr {
				t.Errorf("sameOrigin() error = %v, wantErr = %t", err, tc.wantErr)
			}
		})
	}
}

func TestUpsertAndDeleteRoute(t *testing.T) {
	env := newTestEnv(t)

	res, body := env.do(t, http.MethodPost, "/api/routes", routeRequest{
		Host:        "App.Example.com:443",
		Container:   "app",
		Port:        3000,
		IdleTimeout: "5m",
	})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("upsert status = %d, body = %s", res.StatusCode, body)
	}

	route, ok := env.store.Route("app.example.com")
	if !ok {
		t.Fatal("route was not saved")
	}
	if route.Host != "app.example.com" {
		t.Errorf("saved host = %q, want normalized app.example.com", route.Host)
	}
	if route.IdleTimeout != store.Duration(5*time.Minute) {
		t.Errorf("idle timeout = %s, want 5m", route.IdleTimeout)
	}
	if !route.IsEnabled() {
		t.Error("route saved disabled, want enabled by default")
	}

	res, body = env.do(t, http.MethodDelete, "/api/routes", map[string]string{"host": "app.example.com"})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("delete status = %d, body = %s", res.StatusCode, body)
	}
	if _, ok := env.store.Route("app.example.com"); ok {
		t.Error("route still present after delete")
	}

	res, _ = env.do(t, http.MethodDelete, "/api/routes", map[string]string{"host": "app.example.com"})
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("second delete status = %d, want 404", res.StatusCode)
	}
}

func TestUpsertCanDisableAndDoesNotSilentlyReEnable(t *testing.T) {
	env := newTestEnv(t)
	env.mustRoute(t, store.Route{
		Host:      "app.example.com",
		Container: "app",
		Port:      3000,
		Enabled:   store.Bool(false),
	})

	// Omitting "enabled" must leave the disabled route disabled.
	res, body := env.do(t, http.MethodPost, "/api/routes", routeRequest{
		Host:         "app.example.com",
		Container:    "app",
		Port:         3000,
		OriginalHost: "app.example.com",
	})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.StatusCode, body)
	}
	if route, _ := env.store.Route("app.example.com"); route.IsEnabled() {
		t.Error("route was silently re-enabled")
	}

	// An explicit value is still honoured.
	disabled := false
	res, body = env.do(t, http.MethodPost, "/api/routes", routeRequest{
		Host:         "app.example.com",
		Container:    "app",
		Port:         3000,
		Enabled:      &disabled,
		OriginalHost: "app.example.com",
	})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.StatusCode, body)
	}
}

func TestUpsertMovesRouteToNewHost(t *testing.T) {
	env := newTestEnv(t)
	env.mustRoute(t, store.Route{Host: "old.example.com", Container: "app", Port: 3000})

	res, body := env.do(t, http.MethodPost, "/api/routes", routeRequest{
		Host:         "new.example.com",
		Container:    "app",
		Port:         3000,
		OriginalHost: "old.example.com",
	})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.StatusCode, body)
	}
	if _, ok := env.store.Route("old.example.com"); ok {
		t.Error("old host still present after move")
	}
	if _, ok := env.store.Route("new.example.com"); !ok {
		t.Error("new host missing after move")
	}
}

func TestUpsertRefusesToOverwriteAnotherRoute(t *testing.T) {
	env := newTestEnv(t)
	env.mustRoute(t, store.Route{Host: "a.example.com", Container: "a", Port: 3000})
	env.mustRoute(t, store.Route{Host: "b.example.com", Container: "b", Port: 3000})

	res, body := env.do(t, http.MethodPost, "/api/routes", routeRequest{
		Host:         "b.example.com",
		Container:    "a",
		Port:         3000,
		OriginalHost: "a.example.com",
	})
	if res.StatusCode != http.StatusConflict {
		t.Fatalf("status = %d, want 409, body = %s", res.StatusCode, body)
	}
	if route, _ := env.store.Route("b.example.com"); route.Container != "b" {
		t.Error("the conflicting route was overwritten")
	}
}

func TestUpsertValidatesInput(t *testing.T) {
	env := newTestEnv(t)

	cases := []struct {
		name string
		req  routeRequest
		want int
	}{
		{
			name: "bad duration",
			req:  routeRequest{Host: "app.example.com", Container: "app", Port: 3000, IdleTimeout: "soon"},
			want: http.StatusBadRequest,
		},
		{
			name: "missing backend",
			req:  routeRequest{Host: "app.example.com", Port: 3000},
			want: http.StatusBadRequest,
		},
		{
			name: "bad port",
			req:  routeRequest{Host: "app.example.com", Container: "app", Port: 70000},
			want: http.StatusBadRequest,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, body := env.do(t, http.MethodPost, "/api/routes", tc.req)
			if res.StatusCode != tc.want {
				t.Errorf("status = %d, want %d, body = %s", res.StatusCode, tc.want, body)
			}
		})
	}
}

func TestJSONBodyIsStrict(t *testing.T) {
	env := newTestEnv(t)

	// Use an endpoint that decodes a body so unknown fields are checked.
	res, _ := env.do(t, http.MethodPost, "/api/containers/start", map[string]string{"unexpected": "field"})
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown field status = %d, want 400", res.StatusCode)
	}

	req, err := http.NewRequest(http.MethodPost, env.server.URL+"/api/containers/start", strings.NewReader(`{"container":"app"} {}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("trailing data status = %d, want 400", res.StatusCode)
	}
}

func TestGetConfigReturnsFile(t *testing.T) {
	env := newTestEnv(t)
	env.mustRoute(t, store.Route{Host: "app.example.com", Container: "app", Port: 3000})

	res, body := env.do(t, http.MethodGet, "/api/config", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.StatusCode, body)
	}
	var got configResponse
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.Path != env.store.Path() {
		t.Errorf("path = %q, want %q", got.Path, env.store.Path())
	}
	if !strings.Contains(got.YAML, "app.example.com") {
		t.Errorf("yaml does not contain the saved route:\n%s", got.YAML)
	}
}

func TestGetConfigMissingFileReturnsDefault(t *testing.T) {
	env := newTestEnv(t)

	res, body := env.do(t, http.MethodGet, "/api/config", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.StatusCode, body)
	}
	var got configResponse
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.YAML, "version: 1") {
		t.Errorf("default document is unexpected:\n%s", got.YAML)
	}
}

func TestPutConfigReplacesFile(t *testing.T) {
	env := newTestEnv(t)
	const body = `# hand-written
version: 1
defaults:
  idle_timeout: 10m
  start_timeout: 30s
routes:
  - host: app.example.com
    container: app
    port: 3000
`
	res, reply := env.do(t, http.MethodPut, "/api/config", configRequest{YAML: body})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.StatusCode, reply)
	}
	route, ok := env.store.Route("app.example.com")
	if !ok || route.Port != 3000 {
		t.Fatalf("route = %+v, %t, want the replaced route", route, ok)
	}
	onDisk, err := os.ReadFile(env.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	if string(onDisk) != body {
		t.Error("the raw save did not write the submitted bytes verbatim")
	}
}

func TestPutConfigRejectsInvalidYAML(t *testing.T) {
	env := newTestEnv(t)
	env.mustRoute(t, store.Route{Host: "app.example.com", Container: "app", Port: 3000})

	res, body := env.do(t, http.MethodPut, "/api/config", configRequest{
		YAML: "version: 1\nroutes:\n  - host: bad.example.com\n",
	})
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400, body = %s", res.StatusCode, body)
	}
	if _, ok := env.store.Route("app.example.com"); !ok {
		t.Error("a rejected edit dropped the existing route")
	}
}

func TestStartAndStopContainer(t *testing.T) {
	env := newTestEnv(t,
		dockerclient.Container{Name: "app", State: "exited", Ports: []int{3000}},
	)
	env.docker.OnStart = func(c *dockerclient.Container) {
		c.Health = dockerclient.HealthHealthy
	}
	env.mustRoute(t, store.Route{Host: "app.example.com", Container: "app", Port: 3000})

	res, body := env.do(t, http.MethodPost, "/api/containers/start", map[string]string{"container": "app"})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("start status = %d, body = %s", res.StatusCode, body)
	}
	var started actionResponse
	if err := json.Unmarshal(body, &started); err != nil {
		t.Fatal(err)
	}
	if started.State != string(manager.StateRunning) {
		t.Errorf("state after start = %q, want running", started.State)
	}
	if got := env.docker.StartCount("app"); got != 1 {
		t.Errorf("Start called %d times, want 1", got)
	}

	res, body = env.do(t, http.MethodPost, "/api/containers/stop", map[string]any{"container": "app"})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("stop status = %d, body = %s", res.StatusCode, body)
	}
	var stopped actionResponse
	if err := json.Unmarshal(body, &stopped); err != nil {
		t.Fatal(err)
	}
	if stopped.State != string(manager.StateStopped) {
		t.Errorf("state after stop = %q, want stopped", stopped.State)
	}
}

func TestStartUnknownContainerReturnsNotFound(t *testing.T) {
	env := newTestEnv(t)

	res, body := env.do(t, http.MethodPost, "/api/containers/start", map[string]string{"container": "ghost"})
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want 404, body = %s", res.StatusCode, body)
	}
}

func TestStopBusyContainerReturnsConflict(t *testing.T) {
	env := newTestEnv(t,
		dockerclient.Container{Name: "app", State: "exited", Ports: []int{3000}},
	)
	env.docker.OnStart = func(c *dockerclient.Container) {
		c.Health = dockerclient.HealthHealthy
	}
	env.mustRoute(t, store.Route{Host: "app.example.com", Container: "app", Port: 3000})

	release, err := env.manager.Acquire(context.Background(), manager.Target{Container: "app", Port: 3000})
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	res, body := env.do(t, http.MethodPost, "/api/containers/stop", map[string]any{"container": "app"})
	if res.StatusCode != http.StatusConflict {
		t.Errorf("status = %d, want 409, body = %s", res.StatusCode, body)
	}
}

func TestTargetForPrefersRouteOverride(t *testing.T) {
	env := newTestEnv(t,
		dockerclient.Container{Name: "app", State: "exited", Ports: []int{3000}},
	)
	env.mustRoute(t, store.Route{Host: "app.example.com", Container: "app", Target: "10.0.0.5", Port: 8080})

	target, err := env.admin.targetFor(context.Background(), "app")
	if err != nil {
		t.Fatal(err)
	}
	want := manager.Target{Container: "app", Address: "10.0.0.5", Port: 8080}
	if target != want {
		t.Errorf("targetFor() = %+v, want %+v", target, want)
	}
}

func TestTargetForFallsBackToExposedPort(t *testing.T) {
	env := newTestEnv(t,
		dockerclient.Container{Name: "app", State: "exited", Ports: []int{3000, 3001}},
	)

	target, err := env.admin.targetFor(context.Background(), "app")
	if err != nil {
		t.Fatal(err)
	}
	if target != (manager.Target{Container: "app", Port: 3000}) {
		t.Errorf("targetFor() = %+v, want app:3000", target)
	}
}

func TestTargetForRejectsContainerWithoutPorts(t *testing.T) {
	env := newTestEnv(t, dockerclient.Container{Name: "worker", State: "exited"})

	if _, err := env.admin.targetFor(context.Background(), "worker"); err == nil {
		t.Fatal("targetFor() error = nil, want an explanation about ports")
	}
}

func TestErrorStatus(t *testing.T) {
	cases := []struct {
		err  error
		want int
	}{
		{dockerclient.ErrNotFound, http.StatusNotFound},
		{manager.ErrBusy, http.StatusConflict},
		{context.DeadlineExceeded, http.StatusGatewayTimeout},
		{errors.New("other"), http.StatusBadGateway},
	}
	for _, tc := range cases {
		if got := errorStatus(tc.err); got != tc.want {
			t.Errorf("errorStatus(%v) = %d, want %d", tc.err, got, tc.want)
		}
	}
}

func TestNewRejectsMissingDependencies(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := manager.New(fake.New(), manager.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(nil, mgr, fake.New(), Options{}); err == nil {
		t.Error("New(nil store) error = nil, want an error")
	}
	if _, err := New(st, nil, fake.New(), Options{}); err == nil {
		t.Error("New(nil manager) error = nil, want an error")
	}
	if _, err := New(st, mgr, nil, Options{}); err == nil {
		t.Error("New(nil docker) error = nil, want an error")
	}
}

func TestFormatTime(t *testing.T) {
	if got := formatTime(time.Time{}); got != "" {
		t.Errorf("formatTime(zero) = %q, want empty", got)
	}
	ts := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	if got := formatTime(ts); got != "2026-12-10T12:00:00Z" {
		t.Errorf("formatTime() = %q", got)
	}
}
