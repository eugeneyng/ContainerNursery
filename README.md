# Nursery

Nursery is a scale-to-zero reverse proxy for Docker containers. It sits behind
a front proxy (Nginx Proxy Manager in the intended deployment), watches traffic
for each configured host, starts the container that serves it, and stops it
again after it has been idle.

The design in one paragraph: routing is admin-managed. A YAML file records
which public host maps to which container name and port. Nursery dials the
container by name on a shared Docker network (or by an explicit IP if you
configure one), so it must be attached to every network its containers use.
Containers are stopped after an idle timeout, and the next request wakes them.

## Status

All planned components are implemented and wired into `cmd/nursery`: the YAML
route store, Docker client, container manager, data proxy, admin UI, and idle
reaper. The binary starts both listeners, seeds starter routes on a fresh
install, adopts containers that were already running, and stops containers that
have been idle beyond their route timeout.

The manager coordinates single-flight wakes, waits for healthchecks (or a TCP
probe) before declaring a container ready, and reference-counts active requests.
The data listener wakes containers on demand, serves a holding page for page
requests, waits briefly for mutations and WebSocket handshakes, and forwards
HTTP and upgraded connections. The admin page lists routes and containers and
can create, edit, and delete routes, seed starter routes, and start or stop
containers by hand.

The route file format below is the contract everything builds on.

## Quick start

```sh
docker compose up --build
```

The data listener is on `:8080` (point the front proxy at it) and the admin
listener is on `:8081`. Open `http://localhost:8081` for the admin page. On a
first run nursery creates placeholder routes named after the containers it can
see; edit each host to the real public domain before sending traffic.

Route data lives in `./data` on the host, bind-mounted at `/data` in the
container. The container runs as `${PUID:-1000}:${PGID:-1000}`, so files it
writes are owned by your user. If your uid or gid is not 1000, override them:

```sh
PUID="$(id -u)" PGID="$(id -g)" docker compose up --build
```

The container needs access to the Docker socket. Set `DOCKER_GID` to the host's
docker group id if it is not `999`:

```sh
DOCKER_GID="$(stat -c '%g' /var/run/docker.sock)" docker compose up --build
```

To start from a hand-written route file instead of automatic seeding, copy
`config.example.yaml` to `data/config.yaml` before the first start:

```sh
cp config.example.yaml data/config.yaml
```

Applications join the shared network:

```yaml
services:
  app:
    container_name: app          # explicit name: that is the routing key
    networks:
      - nursery

networks:
  nursery:
    external: true
```

`container_name` is required because Compose otherwise generates names like
`project-app-1`, and nursery routes by exact container name.

## Route configuration

The file at `NURSERY_CONFIG` (default `config.yaml`, `/data/config.yaml` in the
compose example) is the source of truth for routing intent. A starting point
lives in `config.example.yaml`:

```yaml
version: 1

defaults:
  idle_timeout: 15m
  start_timeout: 60s

routes:
  - host: app.example.com
    container: app        # Docker name used for start/stop
    target: ""            # optional IP/hostname override; needs NURSERY_ALLOW_EXTERNAL_TARGETS=true
    port: 3000
    idle_timeout: 30m     # optional; falls back to defaults
    enabled: true         # optional; omitted means true
```

`defaults.start_timeout` is read once at startup, so changing it requires a
restart. `defaults.idle_timeout` and per-route `idle_timeout` are re-read on
every reaper pass and take effect immediately.

When the file does not exist, nursery can seed one route per discovered
container, using the literal container name as the host and the container's
single exposed port. The host is a placeholder until edited to the real public
domain: `app` will not match a request for `app.example.com`.

A route with `container` set is lifecycle-managed. A route with only `target`
is an always-on upstream that nursery will proxy to but never start or stop.

## Data path

Requests arrive on `NURSERY_ADDR` with the public host in the `Host` header. The
route is looked up by that host; missing and disabled routes both return 404.
The front proxy must pass the original `Host` header through (Nginx Proxy
Manager does by default); if it rewrites `Host` to nursery's own address, no
route will match.

- **GET and HEAD** for a sleeping container return a small holding page
  immediately. The container wakes in the background and the page refreshes
  itself every couple of seconds until the real application answers.
- **POST, PUT, PATCH, DELETE, and WebSocket handshakes** wait inline (30 seconds
  by default). If the container is still not ready, nursery returns
  `503 Service Unavailable` with `Retry-After: 5`. The wake keeps running, so a
  retry usually succeeds.
- **WebSockets** are relayed natively by `httputil.ReverseProxy`; the request
  reference count stays held for the life of the connection, so the idle reaper
  cannot stop the container mid-session.
- **Forwarding headers:** the public `Host` header is preserved, and
  `X-Forwarded-For` / `X-Forwarded-Host` are set. An existing
  `X-Forwarded-Proto` from the front proxy is preserved so applications know the
  client used HTTPS even though nursery's own hop is HTTP.

Nursery trusts the front proxy. Do not expose the data listener directly to
clients that can forge `X-Forwarded-*` headers.

An explicit `target` is treated as an external address and is refused with 403
unless `NURSERY_ALLOW_EXTERNAL_TARGETS=true`. Without the override, nursery
dials the container name through Docker's embedded DNS, which keeps it from
becoming a general-purpose proxy into the host or the LAN.

## Lifecycle and reaping

- **Startup:** nursery pings Docker, seeds routes if the file is missing,
  adopts containers Docker reports as running, and only then starts the
  listeners.
- **Waking:** a start is shared by every concurrent request for that container.
  Readiness prefers the image's healthcheck; containers without one fall back
  to a TCP connection to `container:port`.
- **Reaping:** once a minute nursery syncs with Docker and stops any managed
  container whose effective idle timeout has passed. Active requests and a
  30-second minimum uptime are always respected. If several hosts point at one
  container with different timeouts, the longest timeout wins. Disabled routes
  are still reaped, so turning a route off does not leave its container running
  forever.
- **Deleting a route** removes it from the proxy but does not stop its
  container, and the reaper no longer knows about a container that has no
  remaining route. Use the admin page's stop button to stop it right away. If
  another route still points at the same container, normal idle reaping applies.
- **Shutdown:** `SIGINT`/`SIGTERM` drains both listeners for up to 10 seconds
  and waits for an in-progress reaper pass to finish. Hijacked WebSocket
  connections are closed by process exit.

## Admin UI

The admin listener serves one embedded page with:

- the route table, including live state and active request counts;
- add, edit, move, and delete route forms (writes go straight to the YAML file);
- a "create missing routes" button that seeds containers with exactly one
  exposed port;
- manual start and stop buttons for discovered containers.

The page polls `/api/state` every five seconds. The JSON API behind it is small:
`GET /api/state`, `POST /api/routes`, `DELETE /api/routes`, `POST /api/seed`,
and `POST /api/containers/start` / `POST /api/containers/stop`. Mutating routes
require a JSON content type and a same-origin `Origin`/`Sec-Fetch-Site` header;
that blocks drive-by browser requests, but it is **not** authentication.

## Environment

| Variable | Default | Purpose |
|---|---|---|
| `NURSERY_ADDR` | `0.0.0.0:8080` | Proxied data listener |
| `NURSERY_ADMIN_ADDR` | `0.0.0.0:8081` | Admin UI listener |
| `NURSERY_CONFIG` | `config.yaml` | Route YAML path (`/data/config.yaml` in the image) |
| `DOCKER_HOST` | client default | Docker endpoint, read directly by the Docker SDK (usually the local socket) |
| `NURSERY_ALLOW_EXTERNAL_TARGETS` | `false` | Permit explicit `target` overrides outside Docker DNS |

## Security

Two things are intentionally blunt right now:

- **The Docker socket is root-equivalent.** Anyone who can use it can control
  the host. A socket proxy that only exposes the container endpoints is the
  recommended hardening step.
- **The admin UI has no authentication** and binds to `0.0.0.0` by default.
  Publishing port 8081 makes it reachable by anyone who can reach the host.
  Do not expose it through the front proxy until authentication exists.

## Development

Go 1.27 or newer is required.

```sh
go test ./...
go vet ./...
go build ./cmd/nursery
```
