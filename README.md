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

The YAML route store, startup configuration, Docker client, container manager,
and admin UI are implemented and tested. The manager coordinates single-flight
wakes, waits for healthchecks (or a TCP probe) before declaring a container
ready, reference-counts active requests, and stops idle containers. The admin
page lists routes and containers and can create, edit, and delete routes, seed
starter routes, and start or stop containers by hand.

The data proxy and the background idle reaper are the next steps, along with
wiring everything into `cmd/nursery`, so the binary currently still serves the
original hello-world handler.

The route file format below is the contract those components build on.

## Quick start

```sh
docker compose up --build
```

The data listener is on `:8080` (point the front proxy at it) and the admin
listener is on `:8081`.

The container needs access to the Docker socket. On Linux, set `DOCKER_GID` to
the host's docker group id if it is not `999`:

```sh
DOCKER_GID="$(stat -c '%g' /var/run/docker.sock)" docker compose up --build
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

The file at `NURSERY_CONFIG` (default `nursery.yaml`, `/data/nursery.yaml` in
the compose example) is the source of truth for routing intent:

```yaml
version: 1

defaults:
  idle_timeout: 15m
  start_timeout: 60s

routes:
  - host: app.example.com
    container: app        # Docker name used for start/stop
    target: ""            # optional IP/hostname override; empty = container DNS
    port: 3000
    idle_timeout: 30m     # optional; falls back to defaults
    enabled: true
```

When the file does not exist, nursery can seed one route per discovered
container, using the literal container name as the host and the container's
single exposed port. The host is a placeholder until edited to the real public
domain: `app` will not match a request for `app.example.com`.

A route with `container` set is lifecycle-managed. A route with only `target`
is an always-on upstream that nursery will proxy to but never start or stop.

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
| `NURSERY_CONFIG` | `nursery.yaml` | Route YAML path |
| `DOCKER_HOST` | client default | Docker endpoint (usually the socket) |
| `NURSERY_ALLOW_EXTERNAL_TARGETS` | `false` | Permit targets outside Docker networks |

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
