# Plan: a small deploy tool

**What it is:** a deploy CLI (`deploy`) on your laptop and one agent binary (`agent`) on the server, both written in Go.
Builds run on your laptop or in CI, and the server only receives finished output. Your apps don't use Docker.

## Supported app types

| Type | For | What gets uploaded | How it runs |
|---|---|---|---|
| `binary` | Go and Rust backends | one static binary | a systemd service |
| `node` | Nuxt with server-side rendering | the `.output/` folder (dependencies are already bundled inside) | a systemd service running `node .output/server/index.mjs` |
| `static` | Nuxt via `nuxt generate`, or any static site | the output folder | served directly by Caddy, no process |

## One config file per project: `deploy.toml`

```toml
name     = "shop"
type     = "node"                 # binary | node | static
domain   = "shop.example.com"
build    = "bun run build"        # runs locally or in CI
artifact = ".output"
health   = "/health"              # path checked before traffic switches
db       = "postgres"             # postgres | sqlite | leave out
```

## Setup

### Server: one command

```bash
curl -fsSL https://<your-release-url>/install.sh | sh    # downloads the agent binary
sudo agent setup
```

`agent setup` asks for four things: the domain, a Cloudflare token, the backup bucket and its keys, and whether to use Tailscale. Then it:

- installs Postgres, Node, restic and Litestream,
- installs Caddy with the Cloudflare plugin already built in, downloaded from Caddy's download service so nothing is compiled on the server,
- writes all config files and systemd units and starts everything,
- prints the agent's URL and an admin token.

You can safely run it again; it fixes whatever is missing. `agent upgrade` replaces the agent binary with the latest release.
At first this only supports Debian and Ubuntu.

### Dev machine: a single binary, three commands

```bash
curl -fsSL https://<your-release-url>/install.sh | sh    # or: go install
deploy login https://deploy.example.com <admin-token>    # once
deploy init     # in a project: detects the type, writes deploy.toml
deploy          # from then on
```

`deploy init` detects the type from the project files. A `go.mod` means `binary`. A `nuxt.config.*` means `node` or `static`, and it asks which. It suggests a subdomain and fills in the build command.

### CI: one generated workflow file

```bash
deploy init --ci github     # writes .github/workflows/deploy.yml
deploy token create shop    # token that can deploy only this app
```

The generated workflow builds the app, then runs `deploy --no-build` using two secrets, `DEPLOY_URL` and `DEPLOY_TOKEN`. You only need to add those two secrets in GitHub.
It runs on version tags (`v*`) or pushes to `main`; you pick which in `init`.
The deploy endpoint is public (see Security), so CI doesn't need to join your Tailscale network.

## Deploy flow (`deploy` command, zero downtime)

1. Run the `build` command locally, pack the artifact as a `.tar.gz` and upload it to the agent over HTTPS with a token.
2. The agent unpacks it to `/srv/apps/<name>/releases/<ts>/`. It keeps the last 5 releases.
3. **First deploy only:** it sets up the app's database and env vars (see Databases).
4. **`binary` and `node`:** the old release keeps serving. The agent starts the new one on the app's other port; each app alternates between two ports, say `:8001` and `:8002`.
   Each copy runs as an instance of one systemd template unit, `app@<name>-<port>`, with `PORT` set.
5. It runs the health check against the new port.
   - **If it fails:** it stops the new release. The old one keeps serving, so there's no downtime.
   - **If it passes:** it points Caddy's route at the new port, then sends the old process a stop signal (SIGTERM).
     The old process finishes its open requests, then exits. After a 30-second limit it is killed.
6. **`static`:** the agent creates the new `current` symlink under a temporary name and renames it over the old one. The rename is atomic.
7. **Rollback:** the same switch, pointed at an older release.

## Databases (native, no Docker)

- **`postgres`:** one Postgres on the server, installed from the distro's packages. For each app, the agent creates its own role and database,
  blocks it from connecting to other apps' databases (`REVOKE CONNECT ... FROM PUBLIC`), and sets `DATABASE_URL`.
- **`sqlite`:** the agent creates `/srv/apps/<name>/data/`, which survives deploys, and sets `DATABASE_PATH`.
- Deleting an app never drops its database. That takes a separate, deliberate step.

## Backups

- **Postgres:** a nightly systemd timer runs `pg_dump` for each database and uploads the dumps with `restic` to Cloudflare R2 or Backblaze B2, pruning old backups.
- **SQLite:** Litestream copies changes continuously to the same bucket.
- Test a restore once before trusting any of it.

## DNS and HTTPS (one-time setup, no per-app work)

- Add the Cloudflare record `*.example.com` → server IP, proxied, with SSL mode set to **Full (strict)**.
- Caddy with the `caddy-dns/cloudflare` plugin gets one wildcard certificate. Use an API token limited to **Zone → DNS → Edit** on that one domain.
- The agent adds and changes routes through Caddy's admin API.
- Cloudflare's free certificate covers only one subdomain level (`api.example.com`, not `api.staging.example.com`).

## Agent

- Stores state in a single SQLite file: apps, releases, ports, env vars and tokens.
- Serves the web UI as embedded HTML with htmx: app list and status, live logs from `journalctl`, env var editing, rollback,
  deploy token management, a "back up now" button and the date of each app's last backup.
- Restarting the agent doesn't affect traffic. Apps run under systemd and Caddy, not inside the agent.

## Security

- **Two kinds of token.**
  - The admin token (CLI and web UI) works only through Tailscale or Caddy auth.
  - Per-app deploy tokens work only on the public endpoint `deploy.example.com/api/deploy`. They can only upload releases for their app, are rate-limited and can be revoked in the UI.
- Each app runs as its own unprivileged user, with `ProtectSystem=strict`, `PrivateTmp=` and memory and CPU limits.
- Each app's env vars live in a `0600` file loaded by systemd.
- `install.sh` checks release checksums before installing.

## What every app must do

- Listen on `$PORT`.
- Serve the health check path.
- Shut down cleanly on SIGTERM. In Go that's `http.Server.Shutdown`; check Nuxt once.
- Keep migrations backward compatible: add first, rename or drop in a later deploy. Migrations run when the app starts.

## Releases of the tool itself

A GitHub release workflow builds the `agent` and `deploy` binaries for Linux and macOS (amd64 and arm64) using GoReleaser, and publishes `install.sh`.

## Milestones

1. `agent setup`, `deploy login` and `deploy init`; `binary` apps with the zero-downtime switch, Caddy routes, and `postgres`/`sqlite` setup.
2. `static` and `node` types, so Nuxt works; `deploy init --ci github` and per-app deploy tokens.
3. Backups: the systemd timer, restic and Litestream.
4. Web UI.
5. Optional: build Go apps on the server from a `git push`. Optional: an `image` type for off-the-shelf services run through Podman.

## Left out on purpose

- Docker for your apps.
- Multiple servers: a reboot or server failure is still downtime.
- Preview environments.
- Per-app DNS records (the wildcard record covers every subdomain).
- Separate Node versions per app.
- Building Nuxt on the server (it can use 1–2 GB of RAM).
- Distros other than Debian and Ubuntu.
- CI systems other than GitHub Actions (the CLI works in any CI; only the generated workflow file is GitHub-specific).

## Known risks

- Backups count only once a restore has been tested.
- An unsafe migration can still break the app during a deploy.
- During each deploy two copies of an app run, so it briefly needs about twice its usual memory.
