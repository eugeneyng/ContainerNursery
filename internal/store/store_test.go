package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// openTemp creates a store backed by a fresh temporary directory.
func openTemp(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open(%q) error = %v", path, err)
	}
	return s, path
}

// fixedClock pins UpdatedAt so assertions can compare exact times.
func fixedClock(s *Store) time.Time {
	ts := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return ts }
	return ts
}

func TestOpenMissingFile(t *testing.T) {
	s, path := openTemp(t)

	if s.Path() != path {
		t.Errorf("Path() = %q, want %q", s.Path(), path)
	}
	if got := len(s.Snapshot().Routes); got != 0 {
		t.Errorf("routes = %d, want none", got)
	}
	got := s.Defaults()
	if got.IdleTimeout != DefaultIdleTimeout {
		t.Errorf("IdleTimeout = %s, want %s", got.IdleTimeout, DefaultIdleTimeout)
	}
	if got.StartTimeout != DefaultStartTimeout {
		t.Errorf("StartTimeout = %s, want %s", got.StartTimeout, DefaultStartTimeout)
	}
}

func TestOpenEmptyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	if got := len(s.Snapshot().Routes); got != 0 {
		t.Errorf("routes = %d, want none for an empty file", got)
	}
}

func TestDurationYAMLRoundTrip(t *testing.T) {
	f := newFile()
	f.Defaults.IdleTimeout = Duration(15 * time.Minute)
	f.Defaults.StartTimeout = Duration(95 * time.Second)

	data, err := marshal(f)
	if err != nil {
		t.Fatalf("marshal() error = %v", err)
	}
	if !strings.Contains(string(data), "idle_timeout: 15m") {
		t.Errorf("marshaled YAML is not human-readable:\n%s", data)
	}
	if !strings.Contains(string(data), "start_timeout: 1m35s") {
		t.Errorf("marshaled YAML lost the compound duration:\n%s", data)
	}

	var got File
	if err := yaml.Unmarshal(data, &got); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	got.applyDefaults()
	if got.Defaults.IdleTimeout != f.Defaults.IdleTimeout {
		t.Errorf("IdleTimeout round trip = %s, want %s", got.Defaults.IdleTimeout, f.Defaults.IdleTimeout)
	}
	if got.Defaults.StartTimeout != f.Defaults.StartTimeout {
		t.Errorf("StartTimeout round trip = %s, want %s", got.Defaults.StartTimeout, f.Defaults.StartTimeout)
	}
}

func TestNormalizeHost(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"Example.COM", "example.com"},
		{"example.com.", "example.com"},
		{" example.com ", "example.com"},
		{"example.com:8080", "example.com"},
		{"App.Example.COM.:8080", "app.example.com"},
		{"app", "app"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := NormalizeHost(tc.in); got != tc.want {
			t.Errorf("NormalizeHost(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestUpsertWritesAndReloads(t *testing.T) {
	s, path := openTemp(t)
	ts := fixedClock(s)

	err := s.Upsert(Route{
		Host:      "App.Example.COM:8080",
		Container: "app",
		Port:      3000,
	})
	if err != nil {
		t.Fatalf("Upsert() error = %v", err)
	}

	got, ok := s.Route("app.example.com")
	if !ok {
		t.Fatal("Route() did not find the route just added")
	}
	if got.Host != "app.example.com" {
		t.Errorf("stored host = %q, want normalized %q", got.Host, "app.example.com")
	}
	if !got.IsEnabled() {
		t.Error("IsEnabled() = false, want true by default")
	}
	if !got.UpdatedAt.Equal(ts) {
		t.Errorf("UpdatedAt = %s, want %s", got.UpdatedAt, ts)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.Contains(text, "# Nursery route configuration.") {
		t.Error("written file is missing the explanatory header")
	}
	if !strings.Contains(text, "host: app.example.com") {
		t.Errorf("written file does not contain the normalized host:\n%s", text)
	}

	// A fresh Open must see the same table.
	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen error = %v", err)
	}
	reloaded, ok := reopened.Route("app.example.com")
	if !ok {
		t.Fatal("reopened store lost the route")
	}
	if reloaded.Port != 3000 || reloaded.Container != "app" {
		t.Errorf("reloaded route = %+v", reloaded)
	}
}

func TestUpsertReplacesAndBacksUp(t *testing.T) {
	s, path := openTemp(t)
	fixedClock(s)

	if err := s.Upsert(Route{Host: "app.example.com", Container: "app", Port: 3000}); err != nil {
		t.Fatal(err)
	}
	if err := s.Upsert(Route{Host: "app.example.com", Container: "app", Port: 3001}); err != nil {
		t.Fatal(err)
	}

	snapshot := s.Snapshot()
	if len(snapshot.Routes) != 1 {
		t.Fatalf("route count = %d, want 1", len(snapshot.Routes))
	}
	if snapshot.Routes[0].Port != 3001 {
		t.Errorf("port = %d, want the replacement 3001", snapshot.Routes[0].Port)
	}

	if _, err := os.Stat(path + ".bak"); err != nil {
		t.Errorf("backup file was not written: %v", err)
	}
}

func TestDelete(t *testing.T) {
	s, path := openTemp(t)
	fixedClock(s)

	if err := s.Upsert(Route{Host: "app.example.com", Container: "app", Port: 3000}); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete("APP.example.com:443"); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if err := s.Delete("app.example.com"); !errors.Is(err, ErrRouteNotFound) {
		t.Fatalf("second Delete() error = %v, want ErrRouteNotFound", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(reopened.Snapshot().Routes) != 0 {
		t.Errorf("reloaded routes = %+v, want none", reopened.Snapshot().Routes)
	}
}

func TestEnabledDefaultsToTrueAndHonoursFalse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := `version: 1
defaults:
  idle_timeout: 15m
  start_timeout: 60s
routes:
  - host: implicit.example.com
    container: implicit
    port: 3000
  - host: disabled.example.com
    container: disabled
    port: 3001
    enabled: false
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	implicit, _ := s.Route("implicit.example.com")
	if !implicit.IsEnabled() {
		t.Error("route with no enabled key should be enabled")
	}
	disabled, _ := s.Route("disabled.example.com")
	if disabled.IsEnabled() {
		t.Error("route with enabled: false should be disabled")
	}
}

func TestOpenRejectsUnknownField(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := `version: 1
defaults:
  idle_timeout: 15m
  start_timeout: 60s
  idle_timout: 10m
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := Open(path); err == nil {
		t.Fatal("Open() error = nil, want a typo to be reported")
	}
}

func TestOpenRejectsDuplicateHosts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := `version: 1
defaults:
  idle_timeout: 15m
  start_timeout: 60s
routes:
  - host: dup.example.com
    container: one
    port: 3000
  - host: DUP.example.com
    container: two
    port: 3001
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := Open(path); err == nil {
		t.Fatal("Open() error = nil, want duplicate hosts to be rejected")
	}
}

func TestOpenRejectsBadVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := `version: 99
defaults:
  idle_timeout: 15m
  start_timeout: 60s
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := Open(path); err == nil {
		t.Fatal("Open() error = nil, want an unsupported version to be rejected")
	}
}

func TestTargetOnlyRoute(t *testing.T) {
	s, _ := openTemp(t)
	fixedClock(s)

	if err := s.Upsert(Route{Host: "api.example.com", Target: "10.0.0.5", Port: 8080}); err != nil {
		t.Fatalf("Upsert() error = %v", err)
	}
	got, ok := s.Route("api.example.com")
	if !ok {
		t.Fatal("target-only route not found")
	}
	if got.Container != "" || got.Target != "10.0.0.5" {
		t.Errorf("route = %+v, want an external target with no container", got)
	}
}

func TestRouteValidate(t *testing.T) {
	cases := []struct {
		name  string
		route Route
		want  string
	}{
		{"missing host", Route{Container: "app", Port: 3000}, "host is required"},
		{"missing target and container", Route{Host: "app.example.com", Port: 3000}, "one of container or target"},
		{"bad port", Route{Host: "app.example.com", Container: "app", Port: 0}, "outside 1-65535"},
		{"url target", Route{Host: "app.example.com", Target: "http://10.0.0.5", Port: 80}, "not a URL"},
		{"negative idle", Route{Host: "app.example.com", Container: "app", Port: 80, IdleTimeout: -1}, "must not be negative"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.route.Validate()
			if err == nil {
				t.Fatal("Validate() error = nil, want an error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err, tc.want)
			}
		})
	}
}

func TestRouteIdleTimeoutInheritance(t *testing.T) {
	// Zero means "use the global default"; a set value wins.
	if got := Duration(0).Or(DefaultIdleTimeout); got != DefaultIdleTimeout {
		t.Errorf("zero duration Or default = %s, want %s", got, DefaultIdleTimeout)
	}
	if got := Duration(time.Minute).Or(DefaultIdleTimeout); got != Duration(time.Minute) {
		t.Errorf("set duration Or default = %s, want 1m", got)
	}
}

// TestExampleConfigParses keeps the shipped template honest: a typo in a field
// name or an invalid duration fails here rather than when someone copies it.
func TestExampleConfigParses(t *testing.T) {
	path := filepath.Join("..", "..", "config.example.yaml")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open(%q) error = %v", path, err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the example config was not found; check the test path: %v", err)
	}
	if got := len(s.Snapshot().Routes); got != 1 {
		t.Errorf("route count = %d, want 1", got)
	}
}

func TestRawReturnsDiskContents(t *testing.T) {
	s, path := openTemp(t)
	if err := s.Upsert(Route{Host: "app.example.com", Container: "app", Port: 3000}); err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Raw()
	if err != nil {
		t.Fatalf("Raw() error = %v", err)
	}
	if string(got) != string(want) {
		t.Error("Raw() did not return the current file contents")
	}
}

func TestRawMissingFileReturnsDefaultDocument(t *testing.T) {
	s, _ := openTemp(t)
	raw, err := s.Raw()
	if err != nil {
		t.Fatalf("Raw() error = %v", err)
	}
	if !strings.Contains(string(raw), "version: 1") {
		t.Errorf("Raw() for a missing file does not look like a document:\n%s", raw)
	}
}

func TestRawEmptyFileReturnsDefaultDocument(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := s.Raw()
	if err != nil {
		t.Fatalf("Raw() error = %v", err)
	}
	if !strings.Contains(string(raw), "version: 1") {
		t.Errorf("Raw() for an empty file does not look like a document:\n%s", raw)
	}
}

func TestReplacePreservesCommentsAndReloads(t *testing.T) {
	s, path := openTemp(t)
	body := `# keep this comment
version: 1
defaults:
  idle_timeout: 10m
  start_timeout: 30s
routes:
  - host: app.example.com
    container: app
    port: 3000
`
	if err := s.Replace([]byte(body)); err != nil {
		t.Fatalf("Replace() error = %v", err)
	}
	if got, ok := s.Route("app.example.com"); !ok || got.Port != 3000 {
		t.Fatalf("Route() = %+v, %t, want the replaced route", got, ok)
	}
	disk, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(disk) != body {
		t.Errorf("Replace() rewrote the file instead of preserving the input:\n%s", disk)
	}
}

func TestReplaceRejectsInvalidInputAndKeepsState(t *testing.T) {
	s, path := openTemp(t)
	if err := s.Upsert(Route{Host: "app.example.com", Container: "app", Port: 3000}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	err = s.Replace([]byte("version: 1\nroutes:\n  - host: bad.example.com\n    port: 3000\n"))
	if err == nil {
		t.Fatal("Replace() error = nil, want validation to reject a route without a backend")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Error("Replace() wrote an invalid document to disk")
	}
	if _, ok := s.Route("app.example.com"); !ok {
		t.Error("Replace() dropped the previous in-memory route after a failed edit")
	}
}
