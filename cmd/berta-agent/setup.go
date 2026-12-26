package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const pgConf = `# written by berta-agent setup: small footprint
listen_addresses = 'localhost'
max_connections = 40
shared_buffers = 32MB
work_mem = 4MB
maintenance_work_mem = 32MB
effective_cache_size = 256MB
max_wal_size = 256MB
`

const caddyDropIn = `[Service]
# config comes from the agent through the admin API; --resume reloads it after restarts
ExecStart=
ExecStart=/usr/bin/caddy run --environ --resume
ExecReload=
Environment=GOMEMLIMIT=100MiB
# the admin API socket lives here; 0700 keeps app users out
RuntimeDirectory=caddy
RuntimeDirectoryMode=0700
`

const agentUnit = `[Unit]
Description=BertaDeploy agent
After=network-online.target caddy.service postgresql.service
Wants=network-online.target

[Service]
ExecStart=/usr/local/bin/berta-agent serve
Restart=always
RestartSec=2
Environment=GOMEMLIMIT=64MiB

[Install]
WantedBy=multi-user.target
`

const backupUnit = `[Unit]
Description=BertaDeploy: back up databases

[Service]
Type=oneshot
ExecStart=/usr/local/bin/berta-agent backup
Nice=10
IOSchedulingClass=idle
`

const backupTimer = `[Unit]
Description=BertaDeploy: nightly backup

[Timer]
OnCalendar=*-*-* 03:00
RandomizedDelaySec=30m
Persistent=true

[Install]
WantedBy=timers.target
`

const packages = `export DEBIAN_FRONTEND=noninteractive
if [ ! -f /etc/apt/sources.list.d/caddy-stable.list ]; then
  curl -1sLf https://dl.cloudsmith.io/public/caddy/stable/gpg.key | gpg --dearmor --yes -o /usr/share/keyrings/caddy-stable-archive-keyring.gpg
  curl -1sLf https://dl.cloudsmith.io/public/caddy/stable/debian.deb.txt > /etc/apt/sources.list.d/caddy-stable.list
  apt-get update -q
fi
pkgs=""
for p in caddy postgresql restic; do dpkg -s $p >/dev/null 2>&1 || pkgs="$pkgs $p"; done
command -v node >/dev/null || pkgs="$pkgs nodejs"
if [ -n "$pkgs" ]; then apt-get update -q; apt-get install -y -q $pkgs; fi
`

const litestreamInstall = `command -v litestream >/dev/null && exit 0
f=$(mktemp)
curl -fsSL -o $f https://github.com/benbjohnson/litestream/releases/download/v0.3.13/litestream-v0.3.13-linux-$(dpkg --print-architecture).deb
dpkg -i $f
rm -f $f
`

// setup installs and configures everything on the server. Safe to run again.
func setup(args []string) error {
	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	domain := fs.String("domain", "", "base domain, apps live on subdomains")
	endpoint := fs.String("s3-endpoint", "", "S3 endpoint for backups, e.g. https://<account>.r2.cloudflarestorage.com")
	bucket := fs.String("s3-bucket", "", "backup bucket")
	key := fs.String("s3-key", "", "backup access key id")
	secret := fs.String("s3-secret", "", "backup secret key")
	cfToken := fs.String("cf-token", "", "Cloudflare API token: Zone:Read, DNS:Edit and Account Cloudflare Tunnel:Edit")
	cfAccount := fs.String("cf-account", "", "Cloudflare account id (detected from cloudflared)")
	cfTunnel := fs.String("cf-tunnel", "", "Cloudflare tunnel id (detected from cloudflared)")
	alertURL := fs.String("alert-url", "", "URL that gets a plain-text POST when an app or a backup fails, e.g. https://ntfy.sh/<secret topic>")
	resticPass := fs.String("restic-password", "", "password of an old server's backups, to restore them here")
	fs.Parse(args)
	if os.Geteuid() != 0 {
		return fmt.Errorf("run as root: sudo berta-agent setup")
	}
	loadJSON(cfgPath, &cfg)

	fi, _ := os.Stdin.Stat()
	null, _ := os.Stat(os.DevNull)
	tty := fi != nil && fi.Mode()&os.ModeCharDevice != 0 && !os.SameFile(fi, null)
	in := bufio.NewReader(os.Stdin)
	ask := func(dst *string, flagVal, prompt string) {
		if flagVal == "-" {
			*dst = ""
			return
		}
		if flagVal != "" {
			*dst = flagVal
			return
		}
		if !tty {
			return
		}
		def := *dst
		if def != "" && strings.Contains(prompt, "secret") {
			def = "keep current"
		}
		fmt.Printf("%s [%s]: ", prompt, def)
		line, _ := in.ReadString('\n')
		switch line = strings.TrimSpace(line); line {
		case "":
		case "-":
			*dst = ""
		default:
			*dst = line
		}
	}
	ask(&cfg.Domain, *domain, "Domain for your apps, e.g. example.com")
	if tty {
		fmt.Println("Backups go to any S3 bucket (Cloudflare R2, Backblaze B2). Enter to keep, - to clear.")
	}
	ask(&cfg.S3Endpoint, *endpoint, "S3 endpoint URL")
	ask(&cfg.S3Bucket, *bucket, "Bucket")
	ask(&cfg.S3Key, *key, "Access key id")
	ask(&cfg.S3Secret, *secret, "Access key secret")
	if tty {
		fmt.Println("Cloudflare API token (Zone:Read + DNS:Edit, Account Cloudflare Tunnel:Edit) lets BertaDeploy manage DNS. - to disconnect.")
	}
	ask(&cfg.CFToken, *cfToken, "Cloudflare API token (secret)")
	if acct, tun := detectTunnel(); acct != "" {
		cfg.CFAccount, cfg.CFTunnel = acct, tun
	}
	if cfg.CFToken != "" && (cfg.CFAccount == "" || *cfAccount != "") {
		ask(&cfg.CFAccount, *cfAccount, "Cloudflare account id")
	}
	if cfg.CFToken != "" && (cfg.CFTunnel == "" || *cfTunnel != "") {
		ask(&cfg.CFTunnel, *cfTunnel, "Cloudflare tunnel id")
	}
	oldAlert := cfg.AlertURL
	if tty {
		fmt.Println("Alerts: a URL that gets a message when an app or a backup fails, e.g. https://ntfy.sh/<hard-to-guess-topic>. - to turn off.")
	}
	ask(&cfg.AlertURL, *alertURL, "Alert URL")
	if *resticPass != "" {
		cfg.ResticPassword = *resticPass
	}
	if cfg.AdminToken == "" {
		cfg.AdminToken = "at_" + randHex(24)
	}
	if cfg.ResticPassword == "" {
		cfg.ResticPassword = randHex(24)
	}
	if err := saveJSON(cfgPath, &cfg); err != nil {
		return err
	}

	step := func(msg string, err error) error {
		if err != nil {
			return fmt.Errorf("%s: %w", msg, err)
		}
		fmt.Println("ok  ", msg)
		return nil
	}
	if err := step("packages: caddy, postgresql, restic, nodejs", shOut(packages)); err != nil {
		return err
	}
	if backupsOn() {
		if err := step("litestream", shOut(litestreamInstall)); err != nil {
			return err
		}
	}

	confs, _ := filepath.Glob("/etc/postgresql/*/main/conf.d")
	for _, c := range confs {
		if changed, err := writeIfChanged(c+"/berta.conf", pgConf, 0o644); err != nil {
			return err
		} else if changed {
			run("systemctl", "restart", "postgresql")
		}
	}
	fmt.Println("ok   postgres tuned for low memory")

	if err := installSelf(); err != nil {
		return step("install /usr/local/bin/berta-agent", err)
	}
	caddyChanged, err := writeIfChanged("/etc/systemd/system/caddy.service.d/berta.conf", caddyDropIn, 0o644)
	if err != nil {
		return err
	}
	for path, content := range map[string]string{
		"/etc/systemd/system/berta-agent.service":  agentUnit,
		"/etc/systemd/system/berta-backup.service": backupUnit,
		"/etc/systemd/system/berta-backup.timer":   backupTimer,
	} {
		if _, err := writeIfChanged(path, content, 0o644); err != nil {
			return err
		}
	}
	os.MkdirAll(appsDir, 0o755)
	run("systemctl", "daemon-reload")
	run("systemctl", "enable", "caddy", "postgresql")
	if caddyChanged {
		run("systemctl", "restart", "caddy")
	}
	run("systemctl", "start", "caddy", "postgresql")
	if err := step("agent service", run("systemctl", "enable", "berta-agent")); err != nil {
		return err
	}
	if err := step("agent started", run("systemctl", "restart", "berta-agent")); err != nil {
		return err
	}
	if cfOn() {
		kept, err := ensureIngress()
		if err := step("Cloudflare tunnel: other hostnames go to Caddy", err); err != nil {
			return err
		}
		for _, k := range kept {
			fmt.Println("     kept tunnel route:", k)
		}
		if cfg.Domain != "" {
			if err := step("Cloudflare DNS: deploy."+cfg.Domain, ensureDNS("deploy."+cfg.Domain)); err != nil {
				return err
			}
		}
	} else {
		fmt.Println("--   Cloudflare not connected (DNS records must be added by hand)")
	}
	if backupsOn() {
		if err := step("backup repository (a bucket from an old server needs --restic-password)", resticInit()); err != nil {
			return err
		}
		step("nightly backup timer", run("systemctl", "enable", "--now", "berta-backup.timer"))
	} else {
		run("systemctl", "disable", "--now", "berta-backup.timer")
		fmt.Println("--   backups off (run setup again to add a bucket)")
	}

	if cfg.AlertURL == "" {
		fmt.Println("--   alerts off (run setup again to add an alert URL)")
	} else if cfg.AlertURL != oldAlert {
		if err := step("test alert sent", alert("alerts are on")); err != nil {
			return err
		}
	}
	if !memoryLimitsWork() {
		fmt.Println(`!!   this kernel ignores memory limits, so one leaking app can take the whole server down.
     On a Raspberry Pi, add " cgroup_enable=memory" to the end of the single line in /boot/firmware/cmdline.txt, then reboot.`)
	}

	host := "localhost"
	if out, err := exec.Command("tailscale", "ip", "-4").Output(); err == nil {
		host = strings.Fields(string(out) + " localhost")[0]
	}
	fmt.Printf(`
Done.
  Admin URL:    http://%[1]s:9000   (Tailscale or localhost only)
  Admin token:  %[2]s

On your laptop:
  berta login http://%[1]s:9000 %[2]s
`, host, cfg.AdminToken)
	if cfg.Domain != "" {
		fmt.Printf("\nCI deploys go to https://deploy.%s\n", cfg.Domain)
	}
	if backupsOn() {
		fmt.Printf("\nRestic password (keep it somewhere safe; restores need it): %s\n", cfg.ResticPassword)
	}
	return nil
}

func shOut(script string) error {
	c := exec.Command("sh", "-ec", script)
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	return c.Run()
}

func installSelf() error {
	const dst = "/usr/local/bin/berta-agent"
	exe, err := os.Executable()
	if err != nil || exe == dst {
		return err
	}
	src, err := os.Open(exe)
	if err != nil {
		return err
	}
	defer src.Close()
	tmp := dst + ".new"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, src); err != nil {
		f.Close()
		return err
	}
	f.Close()
	return os.Rename(tmp, dst) // rename works while the old binary is running
}
