// Package admin serves nursery's small web control panel.
//
// The page is intentionally plain: a static HTML shell plus a JSON API. There
// is no authentication yet, so every mutating endpoint is protected against
// drive-by browser requests by requiring JSON and checking the Origin header.
// That is not a substitute for authentication; it only stops a random website
// from issuing a form POST behind the operator's back.
package admin

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"nursery/internal/dockerclient"
	"nursery/internal/manager"
	"nursery/internal/store"
)

// indexHTML is embedded so the binary is self-contained. It is a shell: the
// page fetches /api/state on load and polls it for live container status.
//
//go:embed templates/index.html
var indexHTML string

// Options carries the few UI hints the admin page needs.
type Options struct {
	// AllowExternalTargets is shown as a warning: routes pointing outside
	// nursery's Docker networks only work when the proxy is configured to
	// permit them.
	AllowExternalTargets bool
}

// Admin wires the store and manager into an HTTP handler.
type Admin struct {
	store   *store.Store
	manager *manager.Manager
	docker  dockerclient.Client
	opts    Options
	mux     *http.ServeMux
}

// New builds the admin handler. The template is embedded and parsed at build
// time, so there is very little that can fail here; the error return leaves
// room for a future template function or asset loading step.
func New(st *store.Store, mgr *manager.Manager, docker dockerclient.Client, opts Options) (*Admin, error) {
	if st == nil || mgr == nil || docker == nil {
		return nil, errors.New("admin: store, manager, and docker client are required")
	}

	a := &Admin{
		store:   st,
		manager: mgr,
		docker:  docker,
		opts:    opts,
		mux:     http.NewServeMux(),
	}

	a.mux.HandleFunc("GET /{$}", a.handleIndex)
	a.mux.HandleFunc("GET /api/state", a.handleState)
	a.mux.HandleFunc("POST /api/routes", a.handleUpsertRoute)
	a.mux.HandleFunc("DELETE /api/routes", a.handleDeleteRoute)
	a.mux.HandleFunc("GET /api/config", a.handleGetConfig)
	a.mux.HandleFunc("PUT /api/config", a.handlePutConfig)
	a.mux.HandleFunc("POST /api/containers/start", a.handleStart)
	a.mux.HandleFunc("POST /api/containers/stop", a.handleStop)

	return a, nil
}

// Handler returns the guarded admin handler.
func (a *Admin) Handler() http.Handler { return a.guard(a.mux) }

// guard adds the headers every admin response should have and enforces the
// JSON/origin rules on mutations.
//
// No CSRF token is used because there is no session to bind it to. Requiring
// application/json makes a cross-site form POST impossible without a CORS
// preflight (which this server never approves), and the Origin check catches
// browsers that do send it.
func (a *Admin) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		// The page uses inline CSS and JS, so those two need unsafe-inline.
		// Everything else is locked down, including framing (clickjacking is a
		// real concern while the admin has no authentication).
		w.Header().Set("Content-Security-Policy",
			"default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; "+
				"connect-src 'self'; img-src 'self'; base-uri 'none'; form-action 'self'; "+
				"frame-ancestors 'none'")

		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if err := sameOrigin(r); err != nil {
				writeError(w, http.StatusForbidden, err.Error())
				return
			}
			if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
				return
			}
		}

		next.ServeHTTP(w, r)
	})
}

// sameOrigin compares the Origin header, when present, with the request's Host.
// curl and other non-browser clients omit Origin and are allowed through; they
// are not the threat this check is for.
func sameOrigin(r *http.Request) error {
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil {
			return fmt.Errorf("invalid Origin header: %w", err)
		}
		if !strings.EqualFold(u.Host, r.Host) {
			return errors.New("cross-origin admin request rejected")
		}
	}
	// Fetch Metadata is available in modern browsers and catches cases where
	// Origin is omitted. "none" is a direct navigation, which is fine.
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return errors.New("cross-site admin request rejected")
	}
	return nil
}

// handleIndex serves the embedded page shell.
func (a *Admin) handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if _, err := io.WriteString(w, indexHTML); err != nil {
		log.Printf("admin: write index: %v", err)
	}
}

// routeView is the admin page's flat view of one route plus its runtime state.
type routeView struct {
	Host         string `json:"host"`
	Container    string `json:"container"`
	Target       string `json:"target"`
	Port         int    `json:"port"`
	IdleTimeout  string `json:"idle_timeout"`          // effective timeout
	IdleOverride string `json:"idle_timeout_override"` // empty when inherited
	Enabled      bool   `json:"enabled"`
	UpdatedAt    string `json:"updated_at,omitempty"`
	State        string `json:"state"`
	Active       int    `json:"active"`
	LastUsed     string `json:"last_used,omitempty"`
	LastError    string `json:"last_error,omitempty"`
	Blueprint    bool   `json:"blueprint,omitempty"`
}

// containerView is the admin page's view of a discovered Docker container.
type containerView struct {
	Name    string   `json:"name"`
	Image   string   `json:"image"`
	State   string   `json:"state"`
	Running bool     `json:"running"`
	Health  string   `json:"health"`
	Ports   []int    `json:"ports"`
	Hosts   []string `json:"hosts"`
}

// defaultsView renders durations as strings for the browser.
type defaultsView struct {
	IdleTimeout  string `json:"idle_timeout"`
	StartTimeout string `json:"start_timeout"`
}

// stateResponse is everything the page needs for one render.
type stateResponse struct {
	Defaults             defaultsView    `json:"defaults"`
	Routes               []routeView     `json:"routes"`
	Containers           []containerView `json:"containers"`
	DockerError          string          `json:"docker_error,omitempty"`
	AllowExternalTargets bool            `json:"allow_external_targets"`
	RecreateMissing      bool            `json:"recreate_missing"`
	BlueprintDir         string          `json:"blueprint_dir,omitempty"`
}

// handleState refreshes Docker state and returns the whole page model.
func (a *Admin) handleState(w http.ResponseWriter, r *http.Request) {
	// Pull external changes (containers started or stopped outside nursery)
	// into the manager before rendering. The same list is reused below, so
	// this poll costs one Docker call rather than two. A failure here is not
	// fatal: the route table is still useful and the error is shown in the page.
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	containers, listErr := a.docker.List(ctx)
	if listErr != nil {
		log.Printf("admin: list containers: %v", listErr)
	} else {
		a.manager.SyncFrom(containers)
	}

	resp := a.buildState(containers, listErr)
	writeJSON(w, http.StatusOK, resp)
}

// buildState merges the route file, the manager's runtime state, and Docker's
// container list into one response. Docker being unavailable is represented as
// an error string rather than a failed request so the operator can still edit
// routes.
func (a *Admin) buildState(containers []dockerclient.Container, listErr error) stateResponse {
	snapshot := a.store.Snapshot()

	resp := stateResponse{
		Defaults: defaultsView{
			IdleTimeout:  snapshot.Defaults.IdleTimeout.String(),
			StartTimeout: snapshot.Defaults.StartTimeout.String(),
		},
		Routes:               make([]routeView, 0, len(snapshot.Routes)),
		AllowExternalTargets: a.opts.AllowExternalTargets,
		RecreateMissing:      a.manager.RecreateEnabled(),
		BlueprintDir:         a.manager.BlueprintDir(),
	}

	hostsByContainer := make(map[string][]string)
	for _, route := range snapshot.Routes {
		if route.Container != "" {
			hostsByContainer[route.Container] = append(hostsByContainer[route.Container], route.Host)
		}

		// An unset per-route timeout is shown as an empty override (the page
		// renders it as "default"), not as the literal "0s".
		override := ""
		if route.IdleTimeout != 0 {
			override = route.IdleTimeout.String()
		}
		view := routeView{
			Host:         route.Host,
			Container:    route.Container,
			Target:       route.Target,
			Port:         route.Port,
			IdleTimeout:  route.IdleTimeout.Or(snapshot.Defaults.IdleTimeout).String(),
			IdleOverride: override,
			Enabled:      route.IsEnabled(),
			UpdatedAt:    formatTime(route.UpdatedAt),
		}
		if route.Container == "" {
			view.State = "external"
		} else {
			status := a.manager.Status(route.Container)
			view.State = string(status.State)
			view.Active = status.Active
			view.LastUsed = formatTime(status.LastUsed)
			view.LastError = status.LastError
			view.Blueprint = a.manager.HasBlueprint(route.Container)
		}
		resp.Routes = append(resp.Routes, view)
	}

	if listErr != nil {
		resp.DockerError = listErr.Error()
		return resp
	}
	resp.Containers = make([]containerView, 0, len(containers))
	for _, c := range containers {
		hosts := hostsByContainer[c.Name]
		if hosts == nil {
			hosts = []string{}
		}
		resp.Containers = append(resp.Containers, containerView{
			Name:    c.Name,
			Image:   c.Image,
			State:   c.State,
			Running: c.Running,
			Health:  string(c.Health),
			Ports:   c.Ports,
			Hosts:   hosts,
		})
	}
	return resp
}

// routeRequest is the JSON body for creating or updating a route.
type routeRequest struct {
	Host         string `json:"host"`
	Container    string `json:"container"`
	Target       string `json:"target"`
	Port         int    `json:"port"`
	IdleTimeout  string `json:"idle_timeout"`
	Enabled      *bool  `json:"enabled"`
	OriginalHost string `json:"original_host"`
}

// handleUpsertRoute creates a route, updates it, or moves it to a new host.
func (a *Admin) handleUpsertRoute(w http.ResponseWriter, r *http.Request) {
	var req routeRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	log.Printf("admin: save route host=%q container=%q from %s", req.Host, req.Container, r.RemoteAddr)

	idle := time.Duration(0)
	if raw := strings.TrimSpace(req.IdleTimeout); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("idle_timeout %q: %v", raw, err))
			return
		}
		idle = parsed
	}

	newHost := store.NormalizeHost(req.Host)
	oldHost := store.NormalizeHost(req.OriginalHost)

	// Refuse to silently overwrite an unrelated route. Editing the same host
	// (original_host == host) is fine; moving to a host that is already taken
	// is not.
	if newHost != oldHost {
		if _, exists := a.store.Route(newHost); exists {
			writeError(w, http.StatusConflict, fmt.Sprintf("a route for %q already exists", newHost))
			return
		}
	}

	// When the caller omits "enabled", keep whatever the route already had
	// rather than silently re-enabling a route the operator had disabled.
	// (The bundled page always sends the checkbox, but the API is usable by
	// hand too.)
	enabled := req.Enabled
	lookupHost := oldHost
	if lookupHost == "" {
		lookupHost = newHost
	}
	if existing, ok := a.store.Route(lookupHost); ok && enabled == nil {
		enabled = existing.Enabled
	}

	route := store.Route{
		Host:        req.Host,
		Container:   strings.TrimSpace(req.Container),
		Target:      strings.TrimSpace(req.Target),
		Port:        req.Port,
		IdleTimeout: store.Duration(idle),
		Enabled:     enabled,
	}
	if err := a.store.Upsert(route); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if oldHost != "" && oldHost != newHost {
		if err := a.store.Delete(oldHost); err != nil && !errors.Is(err, store.ErrRouteNotFound) {
			// The new route is already saved. Report the partial failure rather
			// than pretending nothing happened; the operator can delete the old
			// host manually.
			log.Printf("admin: remove old route %q: %v", oldHost, err)
			writeError(w, http.StatusInternalServerError,
				fmt.Sprintf("route saved as %q, but the old route %q could not be removed: %v", newHost, oldHost, err))
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "host": newHost})
}

// deleteRequest is the JSON body for deleting a route.
type deleteRequest struct {
	Host string `json:"host"`
}

func (a *Admin) handleDeleteRoute(w http.ResponseWriter, r *http.Request) {
	var req deleteRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	log.Printf("admin: delete route host=%q from %s", req.Host, r.RemoteAddr)

	if err := a.store.Delete(req.Host); err != nil {
		if errors.Is(err, store.ErrRouteNotFound) {
			writeError(w, http.StatusNotFound, fmt.Sprintf("no route for %q", store.NormalizeHost(req.Host)))
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// configResponse is the raw YAML editor's view of the route file.
type configResponse struct {
	Path string `json:"path"`
	YAML string `json:"yaml"`
}

// configRequest is the raw YAML editor's save body.
type configRequest struct {
	YAML string `json:"yaml"`
}

// handleGetConfig returns the file as it exists on disk (or a default document
// when the file has never been written), so the editor shows the real text and
// comments rather than a re-marshaled copy.
func (a *Admin) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	raw, err := a.store.Raw()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, configResponse{Path: a.store.Path(), YAML: string(raw)})
}

// handlePutConfig validates and replaces the whole route file. The store writes
// the request bytes verbatim, preserving comments and ordering.
func (a *Admin) handlePutConfig(w http.ResponseWriter, r *http.Request) {
	var req configRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	log.Printf("admin: replace config %s from %s", a.store.Path(), r.RemoteAddr)

	if err := a.store.Replace([]byte(req.YAML)); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// containerRequest is the shared body for the start and stop endpoints.
type containerRequest struct {
	Container string `json:"container"`
	Force     bool   `json:"force"`
}

// actionResponse is the runtime state returned after a manual start or stop.
type actionResponse struct {
	Container string `json:"container"`
	State     string `json:"state"`
	Active    int    `json:"active"`
}

func (a *Admin) handleStart(w http.ResponseWriter, r *http.Request) {
	var req containerRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	name := strings.TrimSpace(req.Container)
	if name == "" {
		writeError(w, http.StatusBadRequest, "container is required")
		return
	}
	log.Printf("admin: start container=%q from %s", name, r.RemoteAddr)

	target, err := a.targetFor(r.Context(), name)
	if err != nil {
		writeError(w, errorStatus(err), err.Error())
		return
	}

	// Starting is allowed to take a while (readiness polling). Cap it here as
	// well as in the manager so a paused browser cannot leave a handler around
	// forever. The manager detaches its own start work from this context.
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	if err := a.manager.Wake(ctx, target); err != nil {
		writeError(w, errorStatus(err), err.Error())
		return
	}

	status := a.manager.Status(target.Container)
	writeJSON(w, http.StatusOK, actionResponse{
		Container: target.Container,
		State:     string(status.State),
		Active:    status.Active,
	})
}

func (a *Admin) handleStop(w http.ResponseWriter, r *http.Request) {
	var req containerRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	name := strings.TrimSpace(req.Container)
	if name == "" {
		writeError(w, http.StatusBadRequest, "container is required")
		return
	}
	log.Printf("admin: stop container=%q force=%t from %s", name, req.Force, r.RemoteAddr)

	if err := a.manager.Stop(r.Context(), name, req.Force); err != nil {
		writeError(w, errorStatus(err), err.Error())
		return
	}

	status := a.manager.Status(name)
	writeJSON(w, http.StatusOK, actionResponse{
		Container: name,
		State:     string(status.State),
		Active:    status.Active,
	})
}

// targetFor resolves a container name to the address and port the manager
// should use for readiness. A configured route wins because it can carry an
// address override and the operator's chosen port. Otherwise the first exposed
// TCP port is used, which is enough for the common one-port app.
func (a *Admin) targetFor(ctx context.Context, container string) (manager.Target, error) {
	for _, route := range a.store.Snapshot().Routes {
		if route.Container == container && route.Port > 0 {
			return manager.Target{
				Container: route.Container,
				Address:   route.Target,
				Port:      route.Port,
			}, nil
		}
	}

	info, err := a.docker.Inspect(ctx, container)
	if err != nil {
		return manager.Target{}, err
	}
	if len(info.Ports) == 0 {
		return manager.Target{}, fmt.Errorf("container %q exposes no TCP port; create a route with an explicit port first", container)
	}
	return manager.Target{Container: info.Name, Port: info.Ports[0]}, nil
}

// errorStatus maps an internal error to the closest HTTP status.
func errorStatus(err error) int {
	switch {
	case errors.Is(err, dockerclient.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, manager.ErrBusy):
		return http.StatusConflict
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout
	default:
		return http.StatusBadGateway
	}
}

// decodeJSON reads one JSON value with a size limit and rejects unknown fields.
// Unknown fields are a hint that the UI and this handler have drifted apart.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	// Make sure there is only one value in the body.
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("invalid JSON body: trailing data")
	}
	return nil
}

// writeJSON writes a JSON response. Encoding errors can only happen after the
// status line is sent, so they are logged rather than re-reported.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("admin: encode response: %v", err)
	}
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// formatTime renders a timestamp for the browser, or an empty string for the
// zero value so the JSON does not carry year-1 dates.
func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
