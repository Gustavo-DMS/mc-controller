# mc-controller

Self-service Minecraft servers on Kubernetes. Friends log in (through Authelia),
pick vanilla, Paper, Fabric, Forge, NeoForge or a Modrinth/CurseForge modpack,
and get `<name>.mc.gustavodms.com.br`. Servers sleep when nobody plays and wake
when someone joins.

Deployed by `Gaia-Esmaltes/infra`, `apps/minecraft` (mc-router, quota, RBAC,
Authelia rule).

## How it works

- **No database.** Each server is a StatefulSet + Service + PVC in one namespace,
  built from [itzg/minecraft-server](https://docker-minecraft-server.readthedocs.io).
  Owner, type, version and memory are annotations on them.
- **Sleep and wake** is [mc-router](https://github.com/itzg/mc-router)'s job: it
  routes by hostname, scales a StatefulSet 0 → 1 on login and back to 0 when idle.
  The controller only creates servers asleep, starts them once after creation,
  and offers Start/Stop buttons.
- **Users** come from Authelia's forward-auth headers (`Remote-User`,
  `Remote-Groups`). Members of `ADMIN_GROUP` see and manage every server; others
  see only their own and may own `MAX_SERVERS_PER_USER`.
- **Java**: "Auto" picks it from the Minecraft version (1.16 and older 8,
  1.17-1.20.4 17, 1.20.5-1.21.x 21, 26.x 25). For modpacks it asks Modrinth, or
  CurseForge with `CF_API_KEY`, which Minecraft version the pack is built for;
  if that fails it uses 21. Owners can switch Java on the server page.
- **server.properties**: owners add `name=value` lines (itzg's
  `CUSTOM_SERVER_PROPERTIES`). Ports, `server-ip` and RCON settings are refused:
  they'd cut the server off from mc-router or the console.
- **Settings changes** (mods, Java, properties) patch the pod template. A pod
  that isn't ready is deleted, since a rolling update waits on it forever.
- **Console**: live log over Server-Sent Events, and commands over RCON. Each
  server gets a random RCON password, stored in its StatefulSet's env; RCON is
  never exposed outside the cluster.
- **Maps** ([BlueMap](https://bluemap.bluecolored.de)), with `MAPS_CLAIM`:
  each server gets a CronJob `<name>-map`, owned by its StatefulSet, that runs
  `internal/servers/render.sh` in the BlueMap CLI image between 03:00 and
  06:00. It mounts the world read-only (so sleeping servers get mapped too),
  skips worlds with no changed region files, and writes the webapp and tiles
  to `<MAPS_DIR>/<name>/`. The controller serves that at `/map/<name>/` to any
  logged-in user, sending gzipped tiles with `Content-Encoding: gzip` and
  missing tiles as 204, like BlueMap's own web server. It updates every
  CronJob at startup, and owners can "Render now". BlueMap maps 1.13.2 and
  newer: older servers get no CronJob and a note instead. The version is the
  server's own or its modpack's (looked up at creation, or at startup for
  servers made before); when it's unknown, the render script reads the world's
  `DataVersion` and leaves a `.unsupported` marker the page shows.
- **UI**: Go templates + [htmx](https://htmx.org) (vendored), no build step.

```
main.go                     config, Kubernetes client, HTTP server
internal/config             environment variables
internal/servers            request validation, Java choice, object builders, Kubernetes operations
internal/modpacks           Minecraft version of a Modrinth/CurseForge modpack
internal/rcon               minimal RCON client
internal/web                handlers, auth, templates, static files (embedded)
```

## Configuration

| Variable | Default | |
|---|---|---|
| `ADDR` | `:8080` | listen address |
| `NAMESPACE` | the pod's namespace | where servers live |
| `SERVER_DOMAIN` | `mc.gustavodms.com.br` | servers are `<name>.<SERVER_DOMAIN>` |
| `ADMIN_GROUP` | `admins` | Authelia group with access to every server |
| `MAX_SERVERS_PER_USER` | `3` | for non-admins; sleeping servers count |
| `SLEEP_AFTER` | `15m` | shown to users only; set it to mc-router's `AUTO_SCALE_DOWN_AFTER` |
| `MAX_MEMORY_GIB` | `8` | heap per server; the pod gets 30% more (at least +1.5 GiB) for the JVM itself |
| `STORAGE_CLASS` / `STORAGE_SIZE` | `local-path` / `10Gi` | world volume |
| `QUOTA_NAME` | `minecraft` | ResourceQuota shown as the memory bar |
| `CF_SECRET` | `minecraft` | Secret with `CF_API_KEY`, for CurseForge modpacks |
| `CF_API_KEY` | | optional: lets "Auto" Java look up CurseForge modpacks |
| `MAPS_CLAIM` | | PVC for maps; empty = no maps |
| `MAPS_DIR` | `/maps` | where that PVC is mounted in the controller |
| `MAP_IMAGE` | `ghcr.io/bluemap-minecraft/bluemap:v5.31` | BlueMap CLI image for renders |
| `MAP_TIMEZONE` | | time zone of the nightly render schedule |
| `DEV_USER` | | **local only**: act as this admin when there's no `Remote-User` |

## Security notes

- The `Remote-User` header is trusted, so the pod must only be reachable
  through Traefik + Authelia (the infra repo adds a NetworkPolicy). Never set
  `DEV_USER` in the cluster.
- State-changing requests need the `HX-Request` header (CSRF), and the CSP
  allows only same-origin scripts and styles.
- RBAC (infra repo) is limited to the namespace and to StatefulSets, Services,
  PVCs, pods/logs (and deleting stuck pods), events and the quota. No Secrets:
  the CurseForge key comes in as an env var.
- The controller calls out to api.modrinth.com and api.curseforge.com, only
  when a modpack server is created or set to "Auto" Java.

## Develop

```bash
go test ./...
# Against a real cluster with your kubeconfig. Careful: it changes real servers.
DEV_USER=gustavo NAMESPACE=minecraft go run .
```

## Release

Push a tag `vX.Y.Z`; CI publishes `ghcr.io/gustavo-dms/mc-controller:X.Y.Z`.
