// Package proxy is nursery's data path: it maps an incoming Host to a route,
// wakes the container that serves it, and forwards the request.
//
// The behavior differs by request type on purpose:
//
//   - GET and HEAD get an immediate holding page while a stopped container
//     boots, because a browser can render it and refresh itself.
//   - POST, PUT, PATCH, DELETE, and protocol upgrades wait inline for a bounded
//     time. A client sending a mutation has no page to look at, so the kindest
//     answer is to hold the request open and only fail if the start takes too
//     long.
//
// WebSockets are not special-cased beyond that wait: httputil.ReverseProxy
// natively hijacks and relays upgraded connections, and the manager's request
// reference count stays held for the life of the connection.
package proxy

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"time"

	"nursery/internal/manager"
	"nursery/internal/store"
)

// Defaults chosen to sit comfortably under a typical front proxy timeout:
// Nginx Proxy Manager's default proxy_read_timeout is 60 seconds, so a 30 second
// inline wait leaves room for the response to travel back.
const (
	DefaultWaitTimeout     = 30 * time.Second
	DefaultRefreshInterval = 2 * time.Second

	// RetryAfterSeconds tells a client how long to wait before retrying a
	// request that could not be served while the container was starting.
	RetryAfterSeconds = 5
)

// Options tunes the data path. Zero values select the defaults.
type Options struct {
	// AllowExternalTargets permits route target overrides (a literal IP or
	// hostname) to be dialed. Without it, only Docker's embedded DNS is used:
	// a target override is treated as an attempt to reach outside nursery's
	// networks and is refused.
	AllowExternalTargets bool

	// WaitTimeout bounds how long a non-GET request waits for a cold start
	// before receiving 503 Service Unavailable. The start itself keeps going
	// in the background, so a retry often finds the container ready.
	WaitTimeout time.Duration

	// RefreshInterval is how often the holding page reloads.
	RefreshInterval time.Duration

	// Transport is injectable for tests. The default is a clone of
	// http.DefaultTransport with timeouts suitable for container backends.
	Transport http.RoundTripper
}

// Proxy is the http.Handler for proxied traffic.
type Proxy struct {
	store     *store.Store
	manager   *manager.Manager
	opts      Options
	transport http.RoundTripper
}

// New builds a data-path handler.
func New(st *store.Store, mgr *manager.Manager, opts Options) (*Proxy, error) {
	if st == nil || mgr == nil {
		return nil, errors.New("proxy: store and manager are required")
	}
	if opts.WaitTimeout < 0 || opts.RefreshInterval < 0 {
		return nil, errors.New("proxy: timeouts must not be negative")
	}
	if opts.WaitTimeout == 0 {
		opts.WaitTimeout = DefaultWaitTimeout
	}
	if opts.RefreshInterval == 0 {
		opts.RefreshInterval = DefaultRefreshInterval
	}
	if opts.Transport == nil {
		opts.Transport = defaultTransport()
	}

	return &Proxy{
		store:     st,
		manager:   mgr,
		opts:      opts,
		transport: opts.Transport,
	}, nil
}

// defaultTransport is a tuned clone of the standard transport.
//
// The default transport's per-host connection limit is only 2, which is easy
// for one busy application to exhaust. The response header timeout catches a
// backend that accepts the connection but never answers, without imposing a
// deadline on the response body (which would break streaming and WebSockets).
func defaultTransport() http.RoundTripper {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.MaxIdleConns = 100
	base.MaxIdleConnsPerHost = 32
	base.IdleConnTimeout = 90 * time.Second
	base.ResponseHeaderTimeout = 60 * time.Second
	base.DialContext = (&net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext
	return base
}

// ServeHTTP resolves the route, ensures the backend is ready, and forwards.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	route, ok := p.store.Route(r.Host)
	if !ok {
		p.plainError(w, r, http.StatusNotFound, "no route is configured for this host")
		return
	}
	if !route.IsEnabled() {
		// A disabled route is indistinguishable from a missing one to the
		// outside: saying "disabled" would leak the operator's intent.
		p.plainError(w, r, http.StatusNotFound, "no route is configured for this host")
		return
	}

	// An explicit target is an address outside Docker's name resolution. It is
	// refused unless the operator opted in, so a mistake or a compromised admin
	// page cannot turn nursery into a proxy into the host or the LAN.
	if route.Target != "" && !p.opts.AllowExternalTargets {
		log.Printf("proxy: host=%q blocked: target %q requires NURSERY_ALLOW_EXTERNAL_TARGETS", route.Host, route.Target)
		p.plainError(w, r, http.StatusForbidden, "this route uses an external target that is disabled")
		return
	}

	target := manager.Target{
		Container: route.Container,
		Address:   route.Target,
		Port:      route.Port,
	}
	if target.Port < 1 || target.Port > 65535 {
		log.Printf("proxy: host=%q has invalid port %d", route.Host, route.Port)
		p.plainError(w, r, http.StatusInternalServerError, "route is misconfigured")
		return
	}

	// A target-only route has no lifecycle; it is an always-on upstream.
	if target.Container == "" {
		p.forward(w, r, target)
		return
	}

	if isPageRequest(r) {
		release, ready, err := p.manager.TryAcquire(target)
		if err != nil {
			log.Printf("proxy: host=%q: %v", route.Host, err)
			p.plainError(w, r, http.StatusInternalServerError, "route is misconfigured")
			return
		}
		if ready {
			defer release()
			p.forward(w, r, target)
			return
		}

		// Not ready: start it in the background and show the holding page
		// immediately. WakeAsync deduplicates, so a page reloading every couple
		// of seconds does not launch a pile of starts.
		p.manager.WakeAsync(target)
		p.renderHolding(w, r, route)
		return
	}

	// Mutations and WebSocket handshakes wait inline. The manager starts the
	// container in its own goroutine and this context only bounds the wait, so
	// a timeout here does not abort the wake that later retries will use.
	ctx, cancel := context.WithTimeout(r.Context(), p.opts.WaitTimeout)
	defer cancel()
	release, err := p.manager.Acquire(ctx, target)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			// The client hung up; there is nobody to answer.
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			log.Printf("proxy: host=%q: %s still starting after %s", route.Host, route.Container, p.opts.WaitTimeout)
		} else {
			log.Printf("proxy: host=%q: wake %s failed: %v", route.Host, route.Container, err)
		}
		p.serviceUnavailable(w, r)
		return
	}
	defer release()
	p.forward(w, r, target)
}

// isPageRequest reports whether a request should receive the holding page
// instead of waiting for a cold start.
//
// A WebSocket handshake is a GET, but the client cannot render HTML and retry,
// so upgrades are treated like mutations and wait inline.
func isPageRequest(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if r.Header.Get("Upgrade") != "" || r.Header.Get("Sec-WebSocket-Key") != "" {
		return false
	}
	return true
}

// forward proxies one request to the resolved target.
func (p *Proxy) forward(w http.ResponseWriter, r *http.Request, target manager.Target) {
	upstream := &url.URL{Scheme: "http", Host: target.DialAddress()}

	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(upstream)

			// Keep the public Host header. Applications build absolute URLs,
			// enforce trusted hosts, and route virtual hosts based on it, and
			// the front proxy has already set it to the domain the client used.
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()

			// Nginx Proxy Manager terminated TLS and told nursery the original
			// scheme. SetXForwarded derives it from this hop (plain HTTP), which
			// would make frameworks think the request was insecure. Preserve
			// the front proxy's value, which nursery trusts because it is meant
			// to run behind one.
			if proto := pr.In.Header.Get("X-Forwarded-Proto"); proto != "" {
				pr.Out.Header.Set("X-Forwarded-Proto", proto)
			}
		},
		Transport: p.transport,
		// Flush every write. This keeps server-sent events and streamed
		// responses moving instead of sitting in a buffer. WebSocket traffic
		// takes a separate hijacked path where this setting is irrelevant.
		FlushInterval: -1,
		ErrorHandler: func(rw http.ResponseWriter, req *http.Request, err error) {
			log.Printf("proxy: %s host=%q path=%q -> %s: %v", req.Method, req.Host, req.URL.RequestURI(), upstream.Host, err)
			if target.Container != "" {
				// The manager's cached "running" is now wrong: the backend
				// refused or dropped the connection. The next request should
				// try to wake it instead of trusting that stale state.
				p.manager.MarkUnavailable(target.Container, err.Error())
			}
			http.Error(rw, "bad gateway: the backend did not respond", http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(w, r)
}

// holdingPage is a tiny self-contained page. It refreshes with a meta tag so it
// works without JavaScript, and the styling is inline to keep it a single
// response with no extra requests.
const holdingPage = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta http-equiv="refresh" content="%s">
<title>Starting…</title>
<style>
  html, body { height: 100%%; margin: 0; }
  body {
    display: grid; place-items: center;
    background: #f4f6f8; color: #1c2530;
    font: 16px/1.5 system-ui, -apple-system, "Segoe UI", Roboto, sans-serif;
  }
  .card { max-width: 34rem; padding: 2rem; text-align: center; }
  h1 { margin: 0 0 .5rem; font-size: 1.5rem; }
  p { margin: .4rem 0; color: #5b6773; }
  .host { color: #1c2530; font-weight: 600; overflow-wrap: anywhere; }
  .spinner {
    width: 2rem; height: 2rem; margin: 0 auto 1.2rem;
    border: 3px solid #d7dee6; border-top-color: #2f6fed; border-radius: 50%%;
    animation: spin 1s linear infinite;
  }
  @keyframes spin { to { transform: rotate(360deg); } }
  @media (prefers-color-scheme: dark) {
    body { background: #12161c; color: #e8edf3; }
    p { color: #98a4b2; }
    .host { color: #e8edf3; }
    .spinner { border-color: #2b3440; border-top-color: #6f9bff; }
  }
</style>
</head>
<body>
  <main class="card">
    <div class="spinner" aria-hidden="true"></div>
    <h1>Starting up</h1>
    <p><span class="host">%s</span> is asleep and is being woken.</p>
    <p>This page refreshes automatically.</p>
  </main>
</body>
</html>
`

// renderHolding serves the page shown while a container starts.
//
// It returns 200 rather than 503 because this is a real page for a browser to
// display; the page refreshes itself. Requests that cannot use a page (mutations
// and upgrades) get serviceUnavailable instead.
func (p *Proxy) renderHolding(w http.ResponseWriter, r *http.Request, route store.Route) {
	seconds := int(p.opts.RefreshInterval / time.Second)
	if seconds < 1 {
		seconds = 1
	}

	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Refresh", strconv.Itoa(seconds))
	h.Set("X-Nursery-State", "starting")
	h.Set("X-Robots-Tag", "noindex, nofollow")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy",
		"default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'")
	w.WriteHeader(http.StatusOK)

	if r.Method == http.MethodHead {
		return
	}
	// html.EscapeString keeps a malformed Host header from injecting markup.
	fmt.Fprintf(w, holdingPage, strconv.Itoa(seconds), html.EscapeString(route.Host))
}

// serviceUnavailable answers a request that waited for a cold start and lost.
// Retry-After is the important part: it tells a client (or a front proxy) when
// trying again is worthwhile, while the wake continues in the background.
func (p *Proxy) serviceUnavailable(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Retry-After", strconv.Itoa(RetryAfterSeconds))
	h.Set("X-Nursery-State", "starting")
	w.WriteHeader(http.StatusServiceUnavailable)
	if r.Method == http.MethodHead {
		return
	}
	fmt.Fprint(w, "This service is starting. Please retry shortly.\n")
}

// plainError writes a small, non-cacheable error response.
func (p *Proxy) plainError(w http.ResponseWriter, r *http.Request, status int, message string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}
	fmt.Fprintln(w, message)
}

// Compile-time check that the data path is usable as a handler.
var _ http.Handler = (*Proxy)(nil)
