package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	nameRe   = regexp.MustCompile(`^[a-z][a-z0-9-]{0,29}$`)
	domainRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)
	envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	appLocks sync.Map   // name -> *sync.Mutex, one deploy at a time per app
	applyMu  sync.Mutex // snapshot and apply of Caddy/litestream config, so an older snapshot never lands last
)

// Caddy's admin API has no auth, so it moves to a socket in a root/caddy-only dir (setup adds
// RuntimeDirectory=caddy); on TCP every app user could rewrite the routes.
const caddySock = "/run/caddy/admin.sock"

var caddyAdmin = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
	DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		if c, err := d.DialContext(ctx, "unix", caddySock); err == nil {
			return c, nil
		}
		return d.DialContext(ctx, "tcp", "localhost:2019") // before the first push moves it to the socket
	},
}}

func appLock(name string) *sync.Mutex {
	m, _ := appLocks.LoadOrStore(name, &sync.Mutex{})
	return m.(*sync.Mutex)
}

func appDir(name string) string        { return filepath.Join(appsDir, name) }
func unitName(a *App, port int) string { return fmt.Sprintf("app-%s@%d", a.Name, port) }

// unpack extracts an upload into a new release dir and returns the release name.
func unpack(body io.Reader, a *App) (string, error) {
	rel := time.Now().UTC().Format("20060102-150405")
	dir := filepath.Join(appDir(a.Name), "releases", rel)
	if _, err := os.Lstat(dir); err == nil {
		// cleaning up below would delete a release that may be serving
		return "", fmt.Errorf("release %s already exists; try again", rel)
	}
	if err := untar(body, dir); err != nil {
		os.RemoveAll(dir)
		return "", fmt.Errorf("unpack: %w", err)
	}
	if a.Type == "binary" {
		os.Chmod(filepath.Join(dir, "app"), 0o755)
	}
	return rel, nil
}

func untar(r io.Reader, dir string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		return err
	}
	// os.Root refuses to write through symlinks that leave dir.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(h.Name)
		if name == "." {
			continue
		}
		if !filepath.IsLocal(name) {
			return fmt.Errorf("unsafe path %q", h.Name)
		}
		switch h.Typeflag {
		case tar.TypeDir:
			err = root.MkdirAll(name, 0o755)
		case tar.TypeReg:
			if err = root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
				return err
			}
			var f *os.File
			mode := os.FileMode(0o644)
			if h.Mode&0o111 != 0 {
				mode = 0o755
			}
			if f, err = root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode); err != nil {
				return err
			}
			_, err = io.Copy(f, tr)
			f.Close()
		case tar.TypeSymlink:
			if filepath.IsAbs(h.Linkname) || !filepath.IsLocal(filepath.Join(filepath.Dir(name), h.Linkname)) {
				return fmt.Errorf("unsafe symlink %q -> %q", h.Name, h.Linkname)
			}
			// The check above reads the path as text, so a symlinked parent would change where the target points.
			for p := filepath.Dir(name); p != "."; p = filepath.Dir(p) {
				if fi, err := root.Lstat(p); err == nil && fi.Mode()&os.ModeSymlink != 0 {
					return fmt.Errorf("unsafe symlink %q: parent %q is a symlink", h.Name, p)
				}
			}
			if err = root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
				return err
			}
			err = root.Symlink(h.Linkname, name)
		}
		if err != nil {
			return err
		}
	}
}

// provision creates the app's user, data dir, database, env file and unit. Safe to repeat.
func provision(a *App) error {
	user := "app-" + a.Name
	if exec.Command("id", user).Run() != nil {
		if err := run("useradd", "--system", "--no-create-home", "--shell", "/usr/sbin/nologin", user); err != nil {
			return err
		}
	}
	data := filepath.Join(appDir(a.Name), "data")
	os.MkdirAll(data, 0o700)
	if err := run("chown", user+":"+user, data); err != nil {
		return err
	}
	if a.DB == "postgres" && a.DBPass == "" {
		pass := randHex(16)
		err := psql(fmt.Sprintf(`DO $$ BEGIN
  IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '%[1]s') THEN CREATE ROLE "%[1]s" LOGIN; END IF;
END $$;
ALTER ROLE "%[1]s" PASSWORD '%[2]s';
SELECT 'CREATE DATABASE "%[1]s" OWNER "%[1]s"' WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = '%[1]s')\gexec
REVOKE CONNECT ON DATABASE "%[1]s" FROM PUBLIC;
`, a.Name, pass))
		if err != nil {
			return fmt.Errorf("create database: %w", err)
		}
		mu.Lock()
		a.DBPass = pass
		err = saveState()
		mu.Unlock()
		if err != nil {
			return err
		}
	}
	if err := writeEnv(a); err != nil {
		return err
	}
	if a.Type == "static" {
		return nil
	}
	changed, err := writeIfChanged("/etc/systemd/system/app-"+a.Name+"@.service", unitFile(a), 0o644)
	if err != nil {
		return err
	}
	if changed {
		return run("systemctl", "daemon-reload")
	}
	return nil
}

func writeEnv(a *App) error {
	mu.Lock()
	env := map[string]string{}
	for k, v := range a.Env {
		env[k] = v
	}
	switch a.DB {
	case "postgres":
		env["DATABASE_URL"] = fmt.Sprintf("postgres://%s:%s@127.0.0.1:5432/%s", a.Name, a.DBPass, a.Name)
	case "sqlite":
		env["DATABASE_PATH"] = filepath.Join(appDir(a.Name), "data", "app.db")
	}
	mu.Unlock()
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		v := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(env[k])
		fmt.Fprintf(&b, "%s=\"%s\"\n", k, v)
	}
	_, err := writeIfChanged(filepath.Join(appDir(a.Name), "env"), b.String(), 0o600)
	return err
}

func unitFile(a *App) string {
	dir := appDir(a.Name)
	exe := dir + "/run-%i/app"
	if a.Type == "node" {
		node, err := exec.LookPath("node")
		if err != nil {
			node = "/usr/bin/node"
		}
		exe = node + " " + dir + "/run-%i/server/index.mjs"
	}
	return fmt.Sprintf(`[Unit]
Description=%[1]s on port %%i
After=network.target postgresql.service

[Service]
User=app-%[1]s
Group=app-%[1]s
WorkingDirectory=%[2]s/run-%%i
ExecStart=%[3]s
Environment=PORT=%%i HOST=127.0.0.1 NODE_ENV=production
EnvironmentFile=%[2]s/env
Restart=on-failure
RestartSec=2
TimeoutStopSec=30
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
NoNewPrivileges=yes
ReadWritePaths=%[2]s/data
MemoryMax=512M
CPUQuota=200%%

[Install]
WantedBy=multi-user.target
`, a.Name, dir, exe)
}

// activate switches traffic to rel with zero downtime; used for deploy, rollback and restart.
func activate(w io.Writer, a *App, rel string) error {
	dir := appDir(a.Name)
	if !slices.Contains(releases(a.Name), rel) {
		return fmt.Errorf("release %s not found", rel)
	}
	if err := provision(a); err != nil {
		return err
	}
	if a.Type == "static" {
		if err := relink(filepath.Join(dir, "current"), rel); err != nil {
			return err
		}
		mu.Lock()
		a.Current = rel
		err := saveState()
		mu.Unlock()
		if err != nil {
			return err
		}
		return pushCaddy()
	}

	mu.Lock()
	old, oldRel := a.Active, a.Current
	mu.Unlock()
	port := a.Ports[0]
	if old == port {
		port = a.Ports[1]
	}
	unit := unitName(a, port)
	if err := relink(filepath.Join(dir, fmt.Sprintf("run-%d", port)), rel); err != nil {
		return err
	}
	fmt.Fprintf(w, "starting %s on port %d\n", rel, port)
	if err := run("systemctl", "restart", unit); err != nil {
		return err
	}
	if err := healthy(w, a, port, unit); err != nil {
		run("systemctl", "stop", unit)
		out, _ := exec.Command("journalctl", "-u", unit, "-n", "30", "--no-pager", "-o", "cat").Output()
		return fmt.Errorf("%v; old release keeps serving. Last log lines:\n%s", err, out)
	}

	mu.Lock()
	a.Active, a.Current = port, rel
	err := saveState()
	mu.Unlock()
	if err == nil {
		err = pushCaddy()
	}
	if err != nil {
		mu.Lock()
		a.Active, a.Current = old, oldRel
		saveState()
		mu.Unlock()
		run("systemctl", "stop", unit)
		return err
	}
	run("systemctl", "enable", unit)
	if old != 0 {
		// systemd sends SIGTERM and kills after TimeoutStopSec.
		run("systemctl", "disable", "--now", "--no-block", unitName(a, old))
	}
	return nil
}

// relink points link at releases/rel atomically.
func relink(link, rel string) error {
	tmp := link + ".tmp"
	os.Remove(tmp)
	if err := os.Symlink(filepath.Join("releases", rel), tmp); err != nil {
		return err
	}
	return os.Rename(tmp, link)
}

func healthy(w io.Writer, a *App, port int, unit string) error {
	url := fmt.Sprintf("http://127.0.0.1:%d%s", port, a.Health)
	fmt.Fprintf(w, "health check %s\n", url)
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		// Restart=on-failure hides crashes from is-failed, so a restart counts as a crash too.
		n, _ := exec.Command("systemctl", "show", "-p", "NRestarts", "--value", unit).Output()
		if strings.TrimSpace(string(n)) != "0" || exec.Command("systemctl", "is-failed", "--quiet", unit).Run() == nil {
			return fmt.Errorf("%s crashed on start", unit)
		}
		if answers(url, 2*time.Second) {
			return nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	return fmt.Errorf("health check %s did not pass within 60s", url)
}

func releases(name string) []string {
	entries, _ := os.ReadDir(filepath.Join(appDir(name), "releases"))
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	sort.Sort(sort.Reverse(sort.StringSlice(out)))
	return out
}

// prune keeps the newest 5 releases and whatever is serving.
func prune(a *App) {
	mu.Lock()
	cur := a.Current
	mu.Unlock()
	for i, r := range releases(a.Name) {
		if i >= 5 && r != cur {
			removeRelease(a, r)
		}
	}
}

func removeRelease(a *App, rel string) {
	os.RemoveAll(filepath.Join(appDir(a.Name), "releases", rel))
	mu.Lock()
	delete(a.Notes, rel)
	saveState()
	mu.Unlock()
}

// rollback serves rel, or the release before the current one when rel is empty.
func rollback(w io.Writer, a *App, rel string) error {
	if rel == "" {
		mu.Lock()
		cur := a.Current
		mu.Unlock()
		for _, r := range releases(a.Name) { // newest first
			if r < cur {
				rel = r
				break
			}
		}
		if rel == "" {
			return fmt.Errorf("no older release to roll back to")
		}
	}
	return activate(w, a, rel)
}

// remove stops an app and deletes its releases. Its data dir and database stay.
func remove(a *App) error {
	if a.Type != "static" {
		for _, p := range a.Ports {
			run("systemctl", "disable", "--now", unitName(a, p))
		}
		os.Remove("/etc/systemd/system/app-" + a.Name + "@.service")
		run("systemctl", "daemon-reload")
	}
	for _, h := range hosts(a) {
		deleteDNS(h)
	}
	dir := appDir(a.Name)
	os.RemoveAll(filepath.Join(dir, "releases"))
	os.Remove(filepath.Join(dir, "current"))
	for _, p := range a.Ports {
		os.Remove(filepath.Join(dir, fmt.Sprintf("run-%d", p)))
	}
	mu.Lock()
	delete(st.Apps, a.Name)
	err := saveState()
	mu.Unlock()
	if err != nil {
		return err
	}
	updateLitestream()
	return pushCaddy()
}

// hosts lists every domain of an app. Caller holds mu or owns a.
func hosts(a *App) []string {
	if a.Domain == "" {
		return a.Aliases
	}
	return append([]string{a.Domain}, a.Aliases...)
}

// owner returns the app that serves host. Caller holds mu.
func owner(host string) string {
	if cfg.Domain != "" && host == "deploy."+cfg.Domain {
		return "berta-agent (deploy endpoint)"
	}
	for n, a := range st.Apps {
		if slices.Contains(hosts(a), host) {
			return n
		}
	}
	return ""
}

// pushCaddy rebuilds Caddy's whole config from state. Caddy keeps it across restarts (--resume).
func pushCaddy() error {
	type M = map[string]any
	route := func(match M, handle M) M { return M{"match": []M{match}, "handle": []M{handle}, "terminal": true} }
	proxy := func(addr string) M { return M{"handler": "reverse_proxy", "upstreams": []M{{"dial": addr}}} }
	routes := []M{}
	applyMu.Lock()
	defer applyMu.Unlock()
	mu.Lock()
	if cfg.Domain != "" {
		routes = append(routes, route(M{"host": []string{"deploy." + cfg.Domain}, "path": []string{"/api/deploy/*"}}, proxy(publicAddr)))
	}
	for _, n := range slices.Sorted(maps.Keys(st.Apps)) {
		a := st.Apps[n]
		host := M{"host": hosts(a)}
		switch {
		case a.Domain == "":
		case a.Type == "static" && a.Current != "":
			routes = append(routes, route(host, M{"handler": "file_server", "root": filepath.Join(appDir(n), "current")}))
		case a.Active != 0:
			routes = append(routes, route(host, proxy(fmt.Sprintf("127.0.0.1:%d", a.Active))))
		}
	}
	mu.Unlock()
	routes = append(routes, M{"handle": []M{{"handler": "static_response", "status_code": 404}}})
	conf := M{"apps": M{"http": M{
		"metrics": M{"per_host": true}, // read by sampleStats
		"servers": M{"main": M{
			"listen":          []string{":80"},
			"automatic_https": M{"disable": true}, // TLS ends at Cloudflare
			"routes":          routes,
		}},
	}}}
	if _, err := os.Stat(filepath.Dir(caddySock)); err == nil {
		conf["admin"] = M{"listen": "unix/" + caddySock, "origins": []string{"127.0.0.1:2019"}}
	}
	b, _ := json.Marshal(conf)
	resp, err := caddyAdmin.Post("http://127.0.0.1:2019/load", "application/json", bytes.NewReader(b))
	if err != nil {
		return fmt.Errorf("caddy: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		msg, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("caddy: %s: %s", resp.Status, msg)
	}
	return nil
}
