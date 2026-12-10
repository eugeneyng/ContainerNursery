package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nursery/internal/dockerclient"
	"nursery/internal/dockerclient/fake"
	"nursery/internal/manager"
	"nursery/internal/store"
)

// testEnv wires a store, fake Docker client, manager, and proxy behind a real
// httptest server. Using a real server (rather than calling ServeHTTP directly)
// means forwarded requests, upgrades, and hijacking are exercised end to end.
type testEnv struct {
	proxy   *Proxy
	server  *httptest.Server
	store   *store.Store
	docker  *fake.Fake
	manager *manager.Manager
}

func newTestEnv(t *testing.T, opts Options, containers ...dockerclient.Container) *testEnv {
	t.Helper()

	st, err := store.Open(t.TempDir() + "/nursery.yaml")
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
	p, err := New(st, mgr, opts)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)

	env := &testEnv{proxy: p, server: srv, store: st, docker: fc, manager: mgr}
	if err := mgr.Sync(context.Background()); err != nil {
		t.Fatalf("manager.Sync() error = %v", err)
	}
	return env
}

// addRoute installs a route whose target points at a real backend listener.
func (e *testEnv) addRoute(t *testing.T, host, container, target string, port int) {
	t.Helper()
	if err := e.store.Upsert(store.Route{
		Host:      host,
		Container: container,
		Target:    target,
		Port:      port,
	}); err != nil {
		t.Fatalf("store.Upsert() error = %v", err)
	}
}

// backend starts an HTTP server and returns its host, port, and a hit counter.
func backend(t *testing.T, handler http.HandlerFunc) (host string, port int, hits *atomic.Int32) {
	t.Helper()
	hits = &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		handler(w, r)
	}))
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	host, rawPort, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatal(err)
	}
	p, err := strconv.Atoi(rawPort)
	if err != nil {
		t.Fatal(err)
	}
	return host, p, hits
}

// do sends a request through the proxy with a chosen Host header.
func (e *testEnv) do(t *testing.T, method, host, path string, body io.Reader) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, e.server.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return res, string(data)
}

func waitForState(t *testing.T, m *manager.Manager, name string, want manager.State) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if m.Status(name).State == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("container %q did not reach %q (last %q)", name, want, m.Status(name).State)
}

func healthyOnStart(c *dockerclient.Container) {
	c.Health = dockerclient.HealthHealthy
}

func echoBackend(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	fmt.Fprintf(w, "method=%s host=%s uri=%s proto=%s body=%s",
		r.Method, r.Host, r.URL.RequestURI(), r.Header.Get("X-Forwarded-Proto"), string(body))
}

func TestForwardsAndPreservesHostAndForwardedProto(t *testing.T) {
	env := newTestEnv(t, Options{AllowExternalTargets: true},
		dockerclient.Container{Name: "app", State: "running", Running: true, Health: dockerclient.HealthHealthy},
	)
	host, port, hits := backend(t, echoBackend)
	env.addRoute(t, "app.example.com", "app", host, port)

	req, err := http.NewRequest(http.MethodGet, env.server.URL+"/path?q=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "app.example.com"
	// The front proxy terminated TLS; nursery must not overwrite this with
	// "http" just because its own hop is plain HTTP.
	req.Header.Set("X-Forwarded-Proto", "https")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)

	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.StatusCode, body)
	}
	got := string(body)
	for _, want := range []string{
		"method=GET",
		"host=app.example.com",
		"uri=/path?q=1",
		"proto=https",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("backend response %q does not contain %q", got, want)
		}
	}
	if hits.Load() != 1 {
		t.Errorf("backend hits = %d, want 1", hits.Load())
	}
}

func TestGetShowsHoldingPageThenForwards(t *testing.T) {
	env := newTestEnv(t, Options{
		AllowExternalTargets: true,
		WaitTimeout:          time.Second,
		RefreshInterval:      time.Second,
	}, dockerclient.Container{Name: "app", State: "exited"})
	env.docker.OnStart = healthyOnStart

	host, port, _ := backend(t, echoBackend)
	env.addRoute(t, "app.example.com", "app", host, port)

	res, body := env.do(t, http.MethodGet, "app.example.com", "/", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("holding status = %d, want 200", res.StatusCode)
	}
	if got := res.Header.Get("X-Nursery-State"); got != "starting" {
		t.Errorf("X-Nursery-State = %q, want starting", got)
	}
	if got := res.Header.Get("Refresh"); got != "1" {
		t.Errorf("Refresh = %q, want 1", got)
	}
	if !strings.Contains(body, "Starting up") || !strings.Contains(body, "app.example.com") {
		t.Errorf("holding body = %q, want the wake page", body)
	}
	if !strings.Contains(body, `http-equiv="refresh" content="1"`) {
		t.Errorf("holding body does not contain a meta refresh: %q", body)
	}
	if strings.Contains(body, "%%") {
		t.Errorf("holding body contains an unexpanded format escape: %q", body)
	}
	if !strings.Contains(body, "height: 100%") {
		t.Errorf("holding body does not contain the rendered CSS: %q", body)
	}

	waitForState(t, env.manager, "app", manager.StateRunning)
	if got := env.docker.StartCount("app"); got != 1 {
		t.Errorf("Start called %d times, want 1", got)
	}

	res, body = env.do(t, http.MethodGet, "app.example.com", "/", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("forwarded status = %d, body = %s", res.StatusCode, body)
	}
	if !strings.Contains(body, "method=GET") {
		t.Errorf("body = %q, want the backend response", body)
	}
}

func TestHeadHoldingPageHasNoBody(t *testing.T) {
	env := newTestEnv(t, Options{AllowExternalTargets: true},
		dockerclient.Container{Name: "app", State: "exited"})
	env.docker.OnStart = healthyOnStart

	host, port, _ := backend(t, echoBackend)
	env.addRoute(t, "app.example.com", "app", host, port)

	res, body := env.do(t, http.MethodHead, "app.example.com", "/", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.StatusCode)
	}
	if body != "" {
		t.Errorf("HEAD body = %q, want empty", body)
	}
	if got := res.Header.Get("X-Nursery-State"); got != "starting" {
		t.Errorf("X-Nursery-State = %q, want starting", got)
	}
}

func TestPostWaitsForColdStart(t *testing.T) {
	env := newTestEnv(t, Options{AllowExternalTargets: true, WaitTimeout: time.Second},
		dockerclient.Container{Name: "app", State: "exited"})
	env.docker.OnStart = healthyOnStart

	host, port, _ := backend(t, echoBackend)
	env.addRoute(t, "app.example.com", "app", host, port)

	res, body := env.do(t, http.MethodPost, "app.example.com", "/submit", strings.NewReader("payload"))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.StatusCode, body)
	}
	for _, want := range []string{"method=POST", "uri=/submit", "body=payload"} {
		if !strings.Contains(body, want) {
			t.Errorf("body = %q, does not contain %q", body, want)
		}
	}
}

func TestPostReturns503WithRetryAfterOnTimeout(t *testing.T) {
	env := newTestEnv(t, Options{AllowExternalTargets: true, WaitTimeout: 30 * time.Millisecond},
		dockerclient.Container{Name: "app", State: "exited"})

	unblock := make(chan struct{})
	env.docker.StartHook = func(_ context.Context, name string) error {
		<-unblock
		c, _ := env.docker.Get(name)
		c.Running = true
		c.State = "running"
		c.Health = dockerclient.HealthHealthy
		env.docker.Set(c)
		return nil
	}

	host, port, _ := backend(t, echoBackend)
	env.addRoute(t, "app.example.com", "app", host, port)

	res, body := env.do(t, http.MethodPost, "app.example.com", "/submit", strings.NewReader("payload"))
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503, body = %s", res.StatusCode, body)
	}
	if got := res.Header.Get("Retry-After"); got != strconv.Itoa(RetryAfterSeconds) {
		t.Errorf("Retry-After = %q, want %d", got, RetryAfterSeconds)
	}
	if got := res.Header.Get("X-Nursery-State"); got != "starting" {
		t.Errorf("X-Nursery-State = %q, want starting", got)
	}

	// The waiter gave up, but the container must still finish starting so the
	// client's retry succeeds.
	close(unblock)
	waitForState(t, env.manager, "app", manager.StateRunning)

	res, body = env.do(t, http.MethodPost, "app.example.com", "/submit", strings.NewReader("payload"))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("retry status = %d, body = %s", res.StatusCode, body)
	}
}

func TestWebSocketUpgradeIsRelayed(t *testing.T) {
	// The backend speaks the smallest possible WebSocket-like upgrade: answer
	// 101, then echo one line. Nursery's job is to relay the hijacked
	// connection, not to understand the WebSocket framing itself.
	host, port, _ := backend(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "upgrade required", http.StatusBadRequest)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijacker", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		fmt.Fprint(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		if err := rw.Flush(); err != nil {
			return
		}
		line, err := rw.ReadString('\n')
		if err != nil {
			return
		}
		fmt.Fprintf(rw, "echo:%s", line)
		_ = rw.Flush()
	})

	env := newTestEnv(t, Options{AllowExternalTargets: true, WaitTimeout: time.Second},
		dockerclient.Container{Name: "app", State: "running", Running: true, Health: dockerclient.HealthHealthy},
	)
	env.addRoute(t, "app.example.com", "app", host, port)

	conn, err := net.Dial("tcp", env.server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))

	req := "GET /ws HTTP/1.1\r\nHost: app.example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatal(err)
	}

	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if !strings.Contains(status, "101") {
		t.Fatalf("status line = %q, want 101", status)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read headers: %v", err)
		}
		if line == "\r\n" {
			break
		}
	}

	if _, err := io.WriteString(conn, "hello\n"); err != nil {
		t.Fatal(err)
	}
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if line != "echo:hello\n" {
		t.Errorf("echo = %q, want %q", line, "echo:hello\n")
	}
}

func TestWebSocketUpgradeColdStartWaitsInsteadOfPage(t *testing.T) {
	env := newTestEnv(t, Options{AllowExternalTargets: true, WaitTimeout: 20 * time.Millisecond},
		dockerclient.Container{Name: "app", State: "exited"})
	unblock := make(chan struct{})
	env.docker.StartHook = func(_ context.Context, name string) error {
		<-unblock
		c, _ := env.docker.Get(name)
		c.Running = true
		c.State = "running"
		c.Health = dockerclient.HealthHealthy
		env.docker.Set(c)
		return nil
	}
	defer close(unblock)

	host, port, _ := backend(t, echoBackend)
	env.addRoute(t, "app.example.com", "app", host, port)

	conn, err := net.Dial("tcp", env.server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))

	req := "GET /ws HTTP/1.1\r\nHost: app.example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if !strings.Contains(status, "503") {
		t.Errorf("status line = %q, want 503 instead of a holding page", status)
	}
}

func TestUnknownAndDisabledHostsReturn404(t *testing.T) {
	env := newTestEnv(t, Options{AllowExternalTargets: true})

	res, _ := env.do(t, http.MethodGet, "missing.example.com", "/", nil)
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("unknown host status = %d, want 404", res.StatusCode)
	}

	host, port, hits := backend(t, echoBackend)
	env.addRoute(t, "app.example.com", "app", host, port)
	if err := env.store.Upsert(store.Route{
		Host:      "off.example.com",
		Container: "app",
		Target:    host,
		Port:      port,
		Enabled:   store.Bool(false),
	}); err != nil {
		t.Fatal(err)
	}

	res, _ = env.do(t, http.MethodGet, "off.example.com", "/", nil)
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("disabled host status = %d, want 404", res.StatusCode)
	}
	if hits.Load() != 0 {
		t.Errorf("backend hits = %d, want 0", hits.Load())
	}
}

func TestExternalTargetBlockedByDefault(t *testing.T) {
	env := newTestEnv(t, Options{},
		dockerclient.Container{Name: "app", State: "running", Running: true, Health: dockerclient.HealthHealthy},
	)
	host, port, hits := backend(t, echoBackend)
	env.addRoute(t, "app.example.com", "app", host, port)

	res, body := env.do(t, http.MethodGet, "app.example.com", "/", nil)
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403, body = %s", res.StatusCode, body)
	}
	if hits.Load() != 0 {
		t.Errorf("backend hits = %d, want 0", hits.Load())
	}
}

func TestTargetOnlyRouteIsAlwaysOn(t *testing.T) {
	env := newTestEnv(t, Options{AllowExternalTargets: true})
	host, port, hits := backend(t, echoBackend)
	env.addRoute(t, "external.example.com", "", host, port)

	res, body := env.do(t, http.MethodPost, "external.example.com", "/x", strings.NewReader("body"))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.StatusCode, body)
	}
	if !strings.Contains(body, "method=POST") {
		t.Errorf("body = %q, want the backend response", body)
	}
	if hits.Load() != 1 {
		t.Errorf("backend hits = %d, want 1", hits.Load())
	}
}

func TestUpstreamFailureReturns502AndMarksUnavailable(t *testing.T) {
	env := newTestEnv(t, Options{AllowExternalTargets: true},
		dockerclient.Container{Name: "app", State: "running", Running: true, Health: dockerclient.HealthHealthy},
	)

	// Reserve an address, then close it so connecting is refused.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	host, rawPort, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(rawPort)
	env.addRoute(t, "app.example.com", "app", host, port)

	res, body := env.do(t, http.MethodGet, "app.example.com", "/", nil)
	if res.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502, body = %s", res.StatusCode, body)
	}
	if got := env.manager.Status("app").State; got != manager.StateUnknown {
		t.Errorf("manager state = %q, want unknown after a transport failure", got)
	}
}

func TestIsPageRequest(t *testing.T) {
	cases := []struct {
		name    string
		method  string
		headers map[string]string
		want    bool
	}{
		{name: "GET", method: http.MethodGet, want: true},
		{name: "HEAD", method: http.MethodHead, want: true},
		{name: "POST", method: http.MethodPost, want: false},
		{name: "PUT", method: http.MethodPut, want: false},
		{name: "GET upgrade", method: http.MethodGet, headers: map[string]string{"Upgrade": "websocket"}, want: false},
		{name: "GET websocket key", method: http.MethodGet, headers: map[string]string{"Sec-WebSocket-Key": "abc"}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "http://example.com/", nil)
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			if got := isPageRequest(req); got != tc.want {
				t.Errorf("isPageRequest() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestNewRejectsInvalidOptions(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/nursery.yaml")
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := manager.New(fake.New(), manager.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(nil, mgr, Options{}); err == nil {
		t.Error("New(nil store) error = nil, want an error")
	}
	if _, err := New(st, nil, Options{}); err == nil {
		t.Error("New(nil manager) error = nil, want an error")
	}
	if _, err := New(st, mgr, Options{WaitTimeout: -time.Second}); err == nil {
		t.Error("New() with a negative wait timeout error = nil, want an error")
	}
}

func TestNewAppliesDefaults(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/nursery.yaml")
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := manager.New(fake.New(), manager.Options{})
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(st, mgr, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if p.opts.WaitTimeout != DefaultWaitTimeout {
		t.Errorf("WaitTimeout = %s, want %s", p.opts.WaitTimeout, DefaultWaitTimeout)
	}
	if p.opts.RefreshInterval != DefaultRefreshInterval {
		t.Errorf("RefreshInterval = %s, want %s", p.opts.RefreshInterval, DefaultRefreshInterval)
	}
	if p.transport == nil {
		t.Error("transport is nil after defaults")
	}
}
