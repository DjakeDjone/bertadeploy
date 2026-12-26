# BertaDeploy

A small self-hosted deploy tool: `berta` (CLI on your laptop or in CI) and `berta-agent` (one binary on the server).
Apps run as systemd services behind Caddy. No Docker. See [PLAN.md](PLAN.md) for the design.

Footprint on a Raspberry Pi 4: agent ~10 MB, Caddy ~40 MB, Postgres ~30 MB (about 70 MB together, measured as PSS).

## Server

```bash
sudo berta-agent setup   # asks for the domain, a Cloudflare token, an optional backup bucket and alert URL; safe to re-run
```

It installs Caddy (official apt repo), Postgres, restic, Node if missing, and Litestream when backups are on.
Then it writes the systemd units and prints the admin URL and token.

Each app may use 512 MB of memory. Raspberry Pi kernels ignore that limit until you add ` cgroup_enable=memory` to the end
of the single line in `/boot/firmware/cmdline.txt` and reboot. Setup tells you if that is missing.

## Cloudflare

The server needs no open ports. A Cloudflare Tunnel (`cloudflared`) carries all traffic, Cloudflare terminates HTTPS,
and Caddy routes by hostname on `localhost:80`.

1. **Tunnel**: in Zero Trust → Networks → Tunnels, create a tunnel and install `cloudflared` on the server with the
   command shown there. Skip this if a tunnel is already running.
2. **API token**: My Profile → API Tokens → Create Token → Custom token with these permissions:
   - Zone → Zone → Read
   - Zone → DNS → Edit
   - Account → Cloudflare Tunnel → Edit

   Zone resources: "All zones", or the zones you want to use. Account resources: your account.
3. **SSL/TLS** for each zone: the encryption mode doesn't affect tunnel traffic, so **Full (strict)** is fine. Turn on **Always Use HTTPS**.
4. Run `sudo berta-agent setup` and paste the token. Setup reads the account and tunnel id from the running `cloudflared`,
   points the tunnel's catch-all rule at Caddy (other tunnel routes are kept and listed), and creates `deploy.<domain>`.

From then on every domain gets a proxied CNAME `<domain>` → `<tunnel-id>.cfargotunnel.com`, created automatically:
- the `domain` in `berta.toml`, on each deploy (and the old record is removed when it changes),
- extra domains added on the app page in the web UI (Domains → Add domain), removed again with Remove.

Any zone the token can access works, including apex domains (`example.com`). BertaDeploy never overwrites a DNS
record that points somewhere else, and only deletes records that point at its own tunnel.
Cloudflare's free certificate covers one level below the zone: `shop.example.com` works, `a.shop.example.com` doesn't.

Without a token, everything still works, but you add the DNS records yourself.

| Port | What | Who can reach it |
|---|---|---|
| `:80` | Caddy, all apps | the Cloudflare tunnel (and your LAN) |
| `:9000` | agent admin API and web UI | localhost and Tailscale peers only, admin token |
| `127.0.0.1:9001` | public deploy endpoint | Caddy routes `deploy.<domain>/api/deploy/*` here, per-app tokens only |
| `31000+` | app instances, two ports per app | localhost |

## Laptop

```bash
go install ./cmd/berta    # or the install.sh from a release
berta login http://<tailscale-ip>:9000 <admin-token>
cd my-project
berta init                # detects Go, Rust, Zig, Deno or Nuxt and writes berta.toml
berta                     # build, upload, health check, switch traffic
berta logs                # follow the app's live logs (--last 50: print 50 lines and exit)
berta status [app]        # all apps, or one app's releases with their git commits
berta rollback            # serve the previous release again, or name one: berta rollback 20261224-204712
berta env set KEY=value   # change variables and restart with zero downtime; works before the first deploy too
berta env set KEY         # same, but type the value hidden, or pipe it in: berta env set KEY < key.pem
```

`berta help` lists every command. In `berta init`, Tab or the arrow keys switch between choices and Enter picks.

Tab completion for commands, options and app names (set up once per shell):

```bash
berta completion fish > ~/.config/fish/completions/berta.fish
echo 'source <(berta completion bash)' >> ~/.bashrc
echo 'source <(berta completion zsh)' >> ~/.zshrc    # must come after compinit
```

`berta.toml`:

```toml
name     = "shop"
type     = "node"                 # binary | node | static
domain   = "shop.example.com"
build    = "bun run build"
artifact = ".output"              # a binary: the file; node: .output; static: the output folder
health   = "/health"
db       = "postgres"             # postgres | sqlite | leave out
```

`berta init` detects Go (`go.mod`), Rust (`Cargo.toml`), Zig (`build.zig`), Deno (`deno.json`, entry `main.ts`) and Nuxt.
Go, Rust, Zig and Deno become a `binary` app, cross-compiled for the server's CPU (`berta init` asks the agent for it).
Rust builds with [cargo-zigbuild](https://github.com/rust-cross/cargo-zigbuild), so you need `zig`, `cargo-zigbuild` and
`rustup target add aarch64-unknown-linux-musl` (or `x86_64-…`) on your machine. Any other language works as a `binary` app
if it builds one static Linux executable that listens on `$PORT`.

## CI

```bash
berta init --ci github            # writes .github/workflows/deploy.yml, creates a deploy token, sets the repo secrets
git add berta.toml .github && git commit -m "deploy with berta" && git push
```

If the [`gh` CLI](https://cli.github.com) is logged in, `berta init --ci github` sets the `BERTA_URL` and `BERTA_TOKEN`
secrets itself. Otherwise it prints them for you to add under Settings → Secrets and variables → Actions.
`berta token create [app]` makes a new token the same way.

Without the CLI: the app page in the web UI has a **GitHub Actions** section with the workflow file to copy, plus
**Create token** for the secret.

The workflow is the same for every project: it sets up Go, Rust, Zig, Deno, Bun, pnpm, Yarn or npm based on the files in the repo,
then runs `berta`, which builds with the `build` command from `berta.toml`. It runs on pushes to `main`
(or `v*` tags if you pick that) and can be started by hand from the repo's Actions tab.

## Web UI

Open the admin URL: app status, domains, releases with their git commit and rollback, env vars (saving restarts the app with zero downtime),
live logs, deploy tokens, delete (keeps the data folder and database), and "Back up now".

The start page also shows system load, memory, disk and temperature, and for each app its memory, CPU, requests, response time
and server errors over the last hour. It refreshes itself every 30 seconds. The numbers live in the agent's memory, so they start over when it restarts.
Request numbers come from Caddy, which must be 2.9 or newer (setup installs a current one unless Caddy is already there).

## Backups and restore

With a bucket set up, the server backs up every night: each Postgres database, each app's data folder and the agent's own
settings. SQLite databases (`DATABASE_PATH`) are copied continuously instead. Keep the restic password that setup prints
somewhere other than the server: without it the backups can't be read.

```bash
sudo berta-agent restore shop                    # the newest backup
sudo berta-agent restore shop 2026-12-20         # the last backup up to that day (SQLite: only about a day back)
sudo berta-agent restore shop 20261224-204712    # Postgres: as it was just before that release was deployed
```

The last form needs no bucket: before each deploy of a Postgres app the agent saves a copy of the database in
`/var/lib/berta/dumps/<app>` and keeps the last 10. Use it when a migration went wrong, since a rollback doesn't undo those.

A restore replaces the app's database and data folder, and the app is down only while they are switched. What was there before
is kept, and the command prints how to delete it. The agent is stopped meanwhile, so don't start one during a deploy.

On a new server: run setup with the same bucket and `--restic-password <old password>`, then `sudo berta-agent restore` to bring
back the apps with their variables, domains and deploy tokens. Restore each app's data, and only then deploy it again.

## Alerts

Give setup an alert URL and the agent posts a plain-text message when an app stops, crashes or fails its health check, when it
runs again, and when a backup fails. With [ntfy](https://ntfy.sh), pick a hard-to-guess topic and subscribe to it in the phone app.
The server can't report its own outage, so also let an external uptime service request one of your apps.

## Releasing BertaDeploy

Push a `v*` tag. GoReleaser publishes the binaries, `checksums.txt` and `install.sh`.
After that `berta-agent upgrade` updates the server.

## Where this differs from PLAN.md

- The server sits behind a Cloudflare Tunnel, so Caddy serves plain HTTP on :80. No Cloudflare DNS plugin or wildcard certificate needed.
- DNS records are per domain (created through the API), not one wildcard record, so domains from any zone work.
- Each app gets its own template unit, `app-<name>@<port>.service`, instead of one shared `app@<name>-<port>`: systemd cannot split one instance name into user, path and port.
- Agent state is a JSON file (`/var/lib/berta/state.json`, written atomically), not SQLite. It is tiny, and this avoids a database driver.
- The web UI is plain HTML forms plus a few lines of JS for live logs and refreshing the start page. It doesn't use htmx.
- Setup doesn't ask about Tailscale: the admin port always accepts Tailscale and localhost (for example through `ssh -L 9000:localhost:9000`).
