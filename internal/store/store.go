// Package store loads, validates, and saves nursery's route configuration.
//
// The YAML file this package owns is the source of truth for *intent*: which
// public host is served by which container. It is not the source of truth for
// runtime state — whether a container exists, is running, or is healthy is
// always asked of Docker at request time. Keeping those apart means the file
// stays small, readable, and safe to edit by hand.
//
// Writes are atomic (write a temp file, then rename) and take a backup of the
// previous version first, so a crash or a bug in the admin page cannot leave a
// half-written route table behind.
package store

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// Version is the schema version written to new files and accepted on load.
// Bump it when the on-disk shape changes in a way old code cannot read, and add
// a migration in Open. Unknown versions are rejected rather than guessed at.
const Version = 1

// Default timeouts used when a file does not specify them.
//
// IdleTimeout is how long a container may sit unused before nursery stops it.
// StartTimeout is how long a cold start is allowed to take before the request
// gives up and the container is considered failed.
const (
	DefaultIdleTimeout  Duration = Duration(15 * time.Minute)
	DefaultStartTimeout Duration = Duration(60 * time.Second)
)

// ErrRouteNotFound is returned by Delete when no route matches the host.
var ErrRouteNotFound = errors.New("route not found")

// Duration is a time.Duration with a human-friendly YAML representation.
//
// yaml.v3 would otherwise encode a time.Duration as its integer nanosecond
// count (900000000000), which is unreadable in a hand-edited file. This type
// marshals as a Go duration string ("15m", "1h30m") and parses the same way.
type Duration time.Duration

// String renders the duration in the friendliest form that is still exact.
//
// time.Duration.String() spells 15 minutes as "15m0s", which is correct but
// needlessly noisy in a file people read. Whole hours, minutes, and seconds are
// printed as "1h", "15m", and "30s"; anything with a remainder falls back to
// the standard form ("1m35s", "1.5s").
func (d Duration) String() string {
	std := time.Duration(d)
	switch {
	case std == 0:
		return "0s"
	case std%time.Hour == 0:
		return fmt.Sprintf("%dh", int64(std/time.Hour))
	case std%time.Minute == 0 && std < time.Hour:
		return fmt.Sprintf("%dm", int64(std/time.Minute))
	case std%time.Second == 0 && std < time.Minute:
		return fmt.Sprintf("%ds", int64(std/time.Second))
	default:
		s := std.String()
		// time.Duration spells a duration with whole minutes as "1h30m0s".
		// Drop that redundant zero-seconds tail; fractional forms such as
		// "1m35s" or "1.5s" are left alone.
		if strings.HasSuffix(s, "m0s") {
			s = strings.TrimSuffix(s, "0s")
		}
		return s
	}
}

// MarshalYAML renders the duration as a string for the route file.
func (d Duration) MarshalYAML() (any, error) { return d.String(), nil }

// UnmarshalYAML accepts a duration string such as "15m".
//
// A null value (for example `idle_timeout:` with nothing after it) is treated
// as "not set" instead of an error, so a half-finished edit is still loadable.
func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	if node.Tag == "!!null" {
		*d = 0
		return nil
	}
	var raw string
	if err := node.Decode(&raw); err != nil {
		return err
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("parse duration %q: %w", raw, err)
	}
	*d = Duration(parsed)
	return nil
}

// IsZero exists so `omitempty` actually omits a zero Duration. Without it,
// yaml.v3 treats any struct as non-empty and writes `idle_timeout: 0s`.
func (d Duration) IsZero() bool { return d == 0 }

// Or returns d, or fallback when d is unset. Routes use zero to mean "inherit
// the global default", so this is the single place that rule is applied.
func (d Duration) Or(fallback Duration) Duration {
	if d == 0 {
		return fallback
	}
	return d
}

// Bool returns a pointer to b.
//
// Route.Enabled is a pointer so that "key omitted" can mean enabled (the
// friendly default) while an explicit `enabled: false` is still honoured.
func Bool(b bool) *bool { return &b }

// Defaults are the global timeouts that individual routes inherit.
type Defaults struct {
	IdleTimeout  Duration `yaml:"idle_timeout"`
	StartTimeout Duration `yaml:"start_timeout"`
}

// Route is one host-to-container mapping.
//
// Container is the Docker name used for start/stop lifecycle calls. Target is
// an optional override for where to dial: an IP or hostname. Leaving Target
// empty means "dial Container:Port", which Docker's embedded DNS resolves on
// any network the two containers share. Setting Target without Container is
// allowed and represents an always-on upstream nursery will never stop.
type Route struct {
	Host        string    `yaml:"host"`
	Container   string    `yaml:"container,omitempty"`
	Target      string    `yaml:"target,omitempty"`
	Port        int       `yaml:"port"`
	IdleTimeout Duration  `yaml:"idle_timeout,omitempty"`
	Enabled     *bool     `yaml:"enabled,omitempty"`
	UpdatedAt   time.Time `yaml:"updated_at,omitempty"`
}

// IsEnabled reports whether the route is active. An omitted `enabled:` key
// counts as enabled so a route added by hand works without extra boilerplate.
func (r Route) IsEnabled() bool { return r.Enabled == nil || *r.Enabled }

// Validate checks a single route and returns a message that names the offending
// value, because these errors are shown directly in the admin page.
func (r Route) Validate() error {
	if NormalizeHost(r.Host) == "" {
		return errors.New("host is required")
	}
	if strings.ContainsAny(r.Host, " \t\r\n/") {
		return fmt.Errorf("host %q contains whitespace or a slash", r.Host)
	}
	if r.Container == "" && r.Target == "" {
		return errors.New("one of container or target is required")
	}
	if r.Container != "" && strings.ContainsAny(r.Container, " \t\r\n/") {
		return fmt.Errorf("container %q contains whitespace or a slash", r.Container)
	}
	if strings.Contains(r.Target, "://") {
		return fmt.Errorf("target %q must be a host or IP, not a URL", r.Target)
	}
	if r.Port < 1 || r.Port > 65535 {
		return fmt.Errorf("port %d is outside 1-65535", r.Port)
	}
	if r.IdleTimeout < 0 {
		return fmt.Errorf("idle_timeout %s must not be negative", r.IdleTimeout)
	}
	return nil
}

// clone copies a route, including the Enabled pointer, so callers of the store
// cannot mutate shared state by writing through a returned route.
func (r Route) clone() Route {
	if r.Enabled != nil {
		v := *r.Enabled
		r.Enabled = &v
	}
	return r
}

// File is the on-disk document.
type File struct {
	Version  int      `yaml:"version"`
	Defaults Defaults `yaml:"defaults"`
	Routes   []Route  `yaml:"routes"`
}

// newFile returns an empty document with the current defaults applied.
func newFile() File {
	return File{
		Version: Version,
		Defaults: Defaults{
			IdleTimeout:  DefaultIdleTimeout,
			StartTimeout: DefaultStartTimeout,
		},
	}
}

// applyDefaults fills in anything the author omitted. It also normalises hosts
// in place, so every route the rest of the program sees is lowercase and has no
// port or trailing dot, regardless of how it was typed into the file.
func (f *File) applyDefaults() {
	if f.Version == 0 {
		f.Version = Version
	}
	if f.Defaults.IdleTimeout == 0 {
		f.Defaults.IdleTimeout = DefaultIdleTimeout
	}
	if f.Defaults.StartTimeout == 0 {
		f.Defaults.StartTimeout = DefaultStartTimeout
	}
	for i := range f.Routes {
		f.Routes[i].Host = NormalizeHost(f.Routes[i].Host)
	}
}

// Validate checks the whole document: schema version, defaults, every route,
// and host uniqueness. Duplicate hosts are rejected because silently picking
// one of two possible backends is exactly the kind of bug that is impossible to
// debug from a browser.
func (f *File) Validate() error {
	if f.Version != Version {
		return fmt.Errorf("unsupported config version %d (this build understands %d)", f.Version, Version)
	}
	if f.Defaults.IdleTimeout <= 0 {
		return errors.New("defaults.idle_timeout must be greater than zero")
	}
	if f.Defaults.StartTimeout <= 0 {
		return errors.New("defaults.start_timeout must be greater than zero")
	}

	seen := make(map[string]struct{}, len(f.Routes))
	for i, route := range f.Routes {
		if err := route.Validate(); err != nil {
			return fmt.Errorf("route %d (%s): %w", i+1, route.Host, err)
		}
		host := NormalizeHost(route.Host)
		if _, duplicate := seen[host]; duplicate {
			return fmt.Errorf("duplicate route for host %q", host)
		}
		seen[host] = struct{}{}
	}
	return nil
}

// clone deep-copies the document so a snapshot cannot be changed from outside.
func (f File) clone() File {
	out := f
	out.Routes = make([]Route, len(f.Routes))
	for i, route := range f.Routes {
		out.Routes[i] = route.clone()
	}
	return out
}

// sortRoutes orders routes by host so saving a file after an edit produces a
// stable, easy-to-diff result instead of shuffling entries around.
func (f *File) sortRoutes() {
	sort.SliceStable(f.Routes, func(i, j int) bool {
		return NormalizeHost(f.Routes[i].Host) < NormalizeHost(f.Routes[j].Host)
	})
}

// NormalizeHost turns a Host header or a user-typed host into the canonical
// form used for map lookups: lowercase, no trailing dot, no port.
//
// net.SplitHostPort is only attempted when there is a port to remove; a bare
// "example.com" fails to split, which is fine and expected.
func NormalizeHost(host string) string {
	h := strings.TrimSpace(host)
	// Strip the port before the trailing dot: "example.com.:8080" only reveals
	// its trailing dot after the port is gone.
	if hostOnly, _, err := net.SplitHostPort(h); err == nil {
		h = hostOnly
	}
	h = strings.TrimSuffix(h, ".")
	return strings.ToLower(h)
}

// Store is a concurrency-safe view of the route file.
type Store struct {
	path string

	// now is a field rather than a direct call to time.Now so tests can pin
	// UpdatedAt and get deterministic files. Production uses time.Now.
	now func() time.Time

	mu   sync.RWMutex
	file File
}

// Open loads the route file at path.
//
// A missing or empty file is not an error: it produces an in-memory document
// with defaults and no routes. The file is created on the first save, so a
// fresh install stays file-less until the operator adds a route. A malformed
// file *is* an error; nursery refuses to start rather than silently discarding
// the user's routing table.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("config path is empty")
	}

	s := &Store{path: path, now: time.Now, file: newFile()}

	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	f, err := parseFile(data)
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", path, err)
	}
	s.file = f
	return s, nil
}

// parseFile decodes and validates one YAML document. An empty document is
// treated like a missing file, so the first save writes a complete document.
func parseFile(data []byte) (File, error) {
	var f File
	dec := yaml.NewDecoder(bytes.NewReader(data))
	// KnownFields turns a typo such as "idle_timout" into an error instead of
	// silently ignoring it and using the default. That matters most for a file
	// people are expected to edit.
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		if errors.Is(err, io.EOF) {
			return newFile(), nil
		}
		return File{}, err
	}

	f.applyDefaults()
	if err := f.Validate(); err != nil {
		return File{}, err
	}
	return f, nil
}

// Path returns the file location, for logs and the admin page.
func (s *Store) Path() string { return s.path }

// Snapshot returns a deep copy of the current document.
func (s *Store) Snapshot() File {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.file.clone()
}

// Defaults returns the current global timeouts.
func (s *Store) Defaults() Defaults {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.file.Defaults
}

// Route looks up a route by host. The host is normalised before comparison, so
// callers can pass a raw r.Host that still contains a port.
func (s *Store) Route(host string) (Route, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	want := NormalizeHost(host)
	for _, route := range s.file.Routes {
		if NormalizeHost(route.Host) == want {
			return route.clone(), true
		}
	}
	return Route{}, false
}

// Upsert adds a route or replaces the route with the same host.
func (s *Store) Upsert(route Route) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	next := s.file.clone()
	route.Host = NormalizeHost(route.Host)
	route.UpdatedAt = s.now().UTC().Truncate(time.Second)

	replaced := false
	for i := range next.Routes {
		if NormalizeHost(next.Routes[i].Host) == route.Host {
			next.Routes[i] = route
			replaced = true
			break
		}
	}
	if !replaced {
		next.Routes = append(next.Routes, route)
	}

	return s.saveLocked(next)
}

// Delete removes the route for host. Deleting a host that is not present
// returns ErrRouteNotFound so the admin page can show a useful message.
func (s *Store) Delete(host string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	want := NormalizeHost(host)
	next := s.file.clone()
	kept := next.Routes[:0]
	found := false
	for _, route := range next.Routes {
		if NormalizeHost(route.Host) == want {
			found = true
			continue
		}
		kept = append(kept, route)
	}
	if !found {
		return ErrRouteNotFound
	}
	next.Routes = kept
	return s.saveLocked(next)
}

// Raw returns the bytes currently stored on disk. A missing file yields a
// rendered default document so the admin editor opens with something valid
// instead of an empty box.
func (s *Store) Raw() ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return marshal(newFile())
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", s.path, err)
	}
	if len(data) == 0 {
		// An empty file is valid (it means "defaults, no routes"), but showing
		// an empty editor is less useful than showing the document it parses to.
		return marshal(newFile())
	}
	return data, nil
}

// Replace validates raw YAML and, if it is valid, writes it verbatim and swaps
// the in-memory document. Writing the caller's bytes rather than re-marshaling
// preserves comments and formatting from a hand edit.
//
// The on-disk write and the in-memory swap happen only after validation, so an
// invalid edit leaves both the file and the running route table untouched.
func (s *Store) Replace(raw []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	next, err := parseFile(raw)
	if err != nil {
		return err
	}
	if err := writeBytes(s.path, raw); err != nil {
		return err
	}
	s.file = next
	return nil
}

// saveLocked validates, writes, and only then swaps the in-memory document.
// Callers must hold s.mu for writing.
//
// Writing before swapping means a failed disk write leaves the running process
// serving the old, known-good table rather than a change that was not saved.
func (s *Store) saveLocked(next File) error {
	next.Version = Version
	next.sortRoutes()
	if err := next.Validate(); err != nil {
		return err
	}
	if err := writeFile(s.path, next); err != nil {
		return err
	}
	s.file = next
	return nil
}

// fileHeader is prepended to every save.
//
// yaml.v3 drops comments when it marshals, so a hand-written comment would
// disappear on the first admin save. This generated header is the compromise:
// the file always explains itself, even though it cannot preserve arbitrary
// notes.
const fileHeader = `# Nursery route configuration.
#
# This file records which public host is served by which container. The admin
# route form rewrites it on save (dropping comments below this header); the raw
# editor writes the file as-is and preserves them.
#
# Top-level fields:
#   version:  schema version (currently 1)
#   defaults: global timeouts inherited by routes
#   routes:   one host-to-container mapping per entry
#
# default fields:
#   idle_timeout:  how long a container may sit idle before nursery stops it
#   start_timeout: how long a cold start may take (read at startup)
#
# route fields:
#   host:         Host header clients send (the public domain)
#   container:    Docker container name used for start/stop lifecycle
#   target:       optional IP or hostname to dial instead of the container name
#                 (requires NURSERY_ALLOW_EXTERNAL_TARGETS=true)
#   port:         container port to connect to
#   idle_timeout: optional override for defaults.idle_timeout
#   enabled:      whether the route serves traffic (omitted means true; a
#                 disabled route is still stopped after its idle timeout)
#
`

// writeFile marshals a document and replaces path atomically.
func writeFile(path string, f File) error {
	data, err := marshal(f)
	if err != nil {
		return fmt.Errorf("marshal %s: %w", path, err)
	}
	return writeBytes(path, data)
}

// writeBytes replaces path atomically with data. The previous file is copied
// to path+".bak" first, and the new contents are written to a temporary file
// that is synced and then renamed, so a crash cannot leave a half-written file.
func writeBytes(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create config directory %s: %w", dir, err)
	}

	// Keep the previous good file around. Backups are best-effort: a read
	// failure here should not stop a save that is otherwise fine.
	if old, readErr := os.ReadFile(path); readErr == nil && len(old) > 0 {
		_ = os.WriteFile(path+".bak", old, 0o644)
	}

	tmp, err := os.CreateTemp(dir, ".nursery-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	// If anything below fails, remove the partial file. After a successful
	// rename this is a no-op because tmpName no longer exists.
	defer os.Remove(tmpName)

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write %s: %w", tmpName, err)
	}
	// Sync before rename: otherwise a power loss can leave a renamed but empty
	// file, which is worse than the old file surviving.
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", tmpName, err)
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return fmt.Errorf("chmod %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return nil
}

// marshal renders a document as YAML with the explanatory header.
func marshal(f File) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	// Two spaces matches the rest of the repository and keeps nested routes
	// compact enough to read on one screen.
	enc.SetIndent(2)
	if err := enc.Encode(f); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return append([]byte(fileHeader), buf.Bytes()...), nil
}
