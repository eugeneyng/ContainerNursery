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
reaper. The binary starts both listeners, adopts containers that were already
running, and stops containers that have been idle beyond their route timeout.

The manager coordinates single-flight wakes, waits for healthchecks (or a TCP
probe) before declaring a container ready, and reference-counts active requests.
The data listener wakes containers on demand, serves a holding page for page
requests, waits briefly for mutations and WebSocket handshakes, and forwards
HTTP and upgraded connections. The admin page lists routes and containers and
can create, edit, and delete routes, prefill a route from a discovered
container, edit the YAML file directly, and start or stop containers by hand.
Missing-container recreation is available as an opt-in safety net for
`docker prune`; see [Surviving Docker prune](#surviving-docker-prune).

The route file format below is the contract everything builds on.

## Quick start

```sh
docker compose pull
docker compose up -d
```

The data listener is on `:8080` (point the front proxy at it) and the admin
listener is on `127.0.0.1:8081` in the bundled compose file. Open
`http://localhost:8081` for the admin page. A fresh install starts with an empty
route table; add routes by hand (or edit `data/config.yaml`).

The compose file runs the published image. To build it yourself instead:

```sh
docker build -t ghcr.io/eugeneyng/containernursery:latest .
```

Route data lives in `./data` on the host, bind-mounted at `/data` in the
container. The container runs as `${PUID:-1000}:${PGID:-1000}`, so files it
writes are owned by your user. If your uid or gid is not 1000, override them:

```sh
PUID="$(id -u)" PGID="$(id -g)" docker compose up -d
```

Docker access goes through a socket proxy rather than a mounted socket, so
there is no `DOCKER_GID` to configure. The compose file expects an existing
proxy and requires `NURSERY_DOCKER_HOST`:

```sh
# .env
NURSERY_DOCKER_HOST=tcp://your-proxy:2375
```

The proxy must be on the same Docker network as nursery. It needs the
`CONTAINERS` section plus `POST`: `POST` opens the non-GET method gate and
`CONTAINERS` permits list, inspect, start, and stop. With Tecnativa's proxy that
combination also permits container create and remove; the `ALLOW_START` /
`ALLOW_STOP` flags are redundant there. A stricter proxy may gate start and stop
separately, in which case add those allowances too. If missing-container
recreation is enabled, add the `NETWORKS` section as well so recreated
containers can be reattached to their networks. Without `POST`, mutations return
403 even though the section flags are set.

To use the bundled proxy instead, uncomment the `docker-socket-proxy` service
in `compose.yaml` and set `NURSERY_DOCKER_HOST=tcp://docker-socket-proxy:2375`.

To start from a hand-written route file, copy `config.example.yaml` to
`data/config.yaml` before the first start:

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

## Container image

Images are published to both registries:

- `ghcr.io/eugeneyng/containernursery`
- `squeegene/containernursery` (Docker Hub)

Tags:

- `latest` — the most recent `main` or `v*` tag build
- `main` — the newest commit on `main`
- `1.2.3`, `1.2` — from a `v1.2.3` git tag
- `sha-<commit>` — immutable per-commit tag

Images support `linux/amd64` and `linux/arm64`. The compose file uses GHCR by
default; set `NURSERY_IMAGE=squeegene/containernursery:latest` in `.env` to use
Docker Hub.

A private GHCR package needs `docker login ghcr.io` with a GitHub token that has
`read:packages`; a private Docker Hub repository needs the usual Docker Hub
login. Public images need no authentication.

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

Nursery never guesses routes. A fresh install starts empty; add each route in
the admin page (or write the file yourself). The admin page's per-container
**Add route** button prefills the container and its single exposed port, but you
still supply the public host.

A route with `container` set is lifecycle-managed. A route with only `target`
is an always-on upstream that nursery will proxy to but never start or stop.

## Multi-container stacks

Nursery manages exactly one container per route. Docker's `start` does not
honor Compose `depends_on` (that only orders `docker compose up`), so nursery
cannot wake a whole stack from a single route.

Route only the container that serves HTTP, and keep its dependencies running:

```yaml
routes:
  - host: app.example.com
    container: app-web
    port: 8000
```

```yaml
services:
  app-web:
    container_name: app-web
  app-broker:
    container_name: app-broker
    restart: unless-stopped
  app-db:
    container_name: app-db
    restart: unless-stopped
```

- Add a route only for the HTTP entrypoint. It is the only container the idle
  reaper starts and stops.
- Do not add dependencies to the route table, and do not press **Add route**
  for them; the reaper never stops containers that have no route.
- Dependencies must be up before the entrypoint can pass readiness. Use
  `restart: unless-stopped` so they survive reboots and crashes.
- Only the entrypoint scales to zero; dependencies keep their memory
  allocation. Full-stack scale-to-zero (start in order, stop together) is not
  implemented.

## Surviving Docker prune

Nursery deliberately stops idle containers, and `docker container prune` (or
`docker system prune`) deletes exactly that kind of container. Once Docker has
removed it, `docker start` has nothing to start.

Enable recreation when that tradeoff is acceptable:

```yaml
# compose.yaml
environment:
  NURSERY_RECREATE_MISSING: "true"
  # optional; default is blueprints/ beside config.yaml (/data/blueprints)
  NURSERY_BLUEPRINTS: /data/blueprints
```

Enabled is opt-in and must be set before the prune you want protection from:
nursery can only capture a container while Docker still has it. With it enabled,
nursery snapshots each routed container at startup and on every reaper pass, and
saves the snapshot under `NURSERY_BLUEPRINTS`. When a wake finds that the
container no longer exists, nursery recreates it with the same image,
environment, mounts, port bindings, labels, restart policy, and network
attachments, then starts it and waits for readiness as usual.

This is recovery, not deployment:

- The last capture is all nursery knows. If the Compose service changed after
  that capture, the recreated container uses the old snapshot.
- Recreate does not pull images or create networks. `docker system prune -a`
  can remove the image, and network pruning can remove an app-only network; in
  either case, redeploy with `docker compose up -d`.
- Named and bind mounts are preserved. Anonymous volumes declared by the image
  are recreated empty, and `docker system prune --volumes` deletes them
  outright; use named volumes for data that must survive.
- Blueprints include the container's environment, which can contain secrets.
  They are written `0600` in a `0700` directory and should be protected like the
  route file.
- If the container had `--rm` / `AutoRemove`, the snapshot clears it; otherwise
  nursery could never keep a stopped container around.
- Only containers referenced by routes are captured and recreated. Dependencies
  in a multi-container stack keep their normal restart policies.
- A route is a promise that its container should exist. Removing a service on
  purpose means deleting (or disabling) its route; otherwise the next request
  recreates it from the saved blueprint.

For most hosts the safer prune remains targeted:

```sh
docker image prune          # dangling images
docker builder prune        # build cache
```

`docker container prune` only touches stopped containers, which recreation can
recover. `docker system prune` also removes unused networks and build cache;
`-a` removes tagged images too, so a later recreate may fail until the app is
redeployed and pulled again.

A label filter can also protect sleeping containers if the services are created
with a label:

```yaml
services:
  app:
    labels:
      nursery.managed: "true"
```

```sh
docker container prune --filter "label!=nursery.managed=true"
```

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

- **Startup:** nursery pings Docker, adopts containers Docker reports as
  running, and only then starts the listeners.
- **Dependencies:** a multi-container stack's dependencies are not started
  automatically; see [Multi-container stacks](#multi-container-stacks).
- **Waking:** a start is shared by every concurrent request for that container.
  Readiness prefers the image's healthcheck; containers without one fall back
  to a TCP connection to `container:port`. If the container has been removed and
  [recreation](#surviving-docker-prune) is enabled, nursery restores it from its
  last saved blueprint before starting it.
- **Reaping:** once a minute nursery syncs with Docker, refreshes blueprints,
  and stops any managed container whose effective idle timeout has passed.
  Active requests and a 30-second minimum uptime are always respected. If
  several hosts point at one container with different timeouts, the longest
  timeout wins. Disabled routes are still reaped, so turning a route off does
  not leave its container running forever.
- **Missing containers:** a container Docker no longer lists is shown as
  `missing`, not `stopped`, because there is nothing to start. The route's error
  explains whether a blueprint exists and what to do next.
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
- an **Add route** button on every discovered container that prefills the form
  with the container name and its single exposed port;
- a **blueprint** chip on routes that have a saved snapshot, plus a notice when
  missing-container recreation is enabled;
- a raw YAML editor that reads and writes the configuration file directly,
  preserving comments;
- manual start and stop buttons for discovered containers.

The page polls `/api/state` every five seconds. The JSON API behind it is small:
`GET /api/state`, `POST /api/routes`, `DELETE /api/routes`, `GET /api/config`,
`PUT /api/config`, and `POST /api/containers/start` / `POST /api/containers/stop`.
Mutating requests require a JSON content type and a same-origin
`Origin`/`Sec-Fetch-Site` header; that blocks drive-by browser requests, but it
is **not** authentication.

`PUT /api/config` validates the whole document before writing it, but an
invalid edit leaves both the file and the running route table untouched. A raw
save preserves comments and ordering; a later route-form save re-marshals the
file and drops comments. Because the editor reads from disk, it shows hand edits
that the running process has not reloaded yet.

## Environment

| Variable | Default | Purpose |
|---|---|---|
| `NURSERY_ADDR` | `0.0.0.0:8080` | Proxied data listener |
| `NURSERY_ADMIN_ADDR` | `0.0.0.0:8081` | Admin UI listener |
| `NURSERY_CONFIG` | `config.yaml` | Route YAML path (`/data/config.yaml` in the image) |
| `DOCKER_HOST` | client default | Docker endpoint, read directly by the Docker SDK (the compose file points it at the socket proxy) |
| `NURSERY_ALLOW_EXTERNAL_TARGETS` | `false` | Permit explicit `target` overrides outside Docker DNS |
| `NURSERY_RECREATE_MISSING` | `false` | Recreate containers removed by Docker from saved blueprints |
| `NURSERY_BLUEPRINTS` | `blueprints` beside `NURSERY_CONFIG` | Directory for saved container blueprints |

The bundled compose file also reads `NURSERY_IMAGE` (defaults to the GHCR image)
and `NURSERY_DOCKER_HOST` (required; the socket proxy endpoint).

## Security

A few things are intentionally blunt right now:

- **The Docker socket is root-equivalent.** Anyone who can use it can control
  the host. Run a socket proxy that only exposes the container endpoints nursery
  needs; nursery itself never needs the socket. The base requirement is
  `CONTAINERS` + `POST` (list, inspect, start, stop). Recreating removed
  containers additionally needs `NETWORKS` + `POST` so a new container can be
  attached to its networks, and it reuses `containers/create`. Tecnativa's proxy
  grants the whole `CONTAINERS` section once those flags are on, which is wider
  than start/stop; use a stricter proxy if that is not acceptable. The compose
  file includes an example proxy service, commented out for hosts that already
  run one.
- **Blueprints can contain secrets.** A snapshot includes the container's
  environment, so the blueprint directory and files are created `0700` / `0600`.
  Treat that directory like the route file.
- **The admin UI has no authentication** and the binary binds it to `0.0.0.0`
  by default. The bundled compose file publishes it on `127.0.0.1` only,
  because the raw YAML editor and container controls are equivalent to host
  access. Do not expose port 8081 through the front proxy until authentication
  exists.

## Inspiration

Nursery is inspired by
[ItsEcholot/ContainerNursery](https://github.com/ItsEcholot/ContainerNursery),
a Node.js reverse proxy that sleeps idle Docker containers and wakes them on
demand. This project reimplements that idea in Go, with a YAML route file and
an admin API instead of the original configuration model.

## Development

Go 1.27 or newer is required.

```sh
go test ./...
go vet ./...
go build ./cmd/nursery
```
