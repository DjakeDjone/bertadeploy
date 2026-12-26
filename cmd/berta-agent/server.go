package main

import (
	"bufio"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log"
	"maps"
	"net/http"
	"net/netip"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"bertadeploy/internal/ci"
)

//go:embed ui.html
var uiHTML string

var (
	tmpl = template.Must(template.New("").Parse(uiHTML))
	tsV4 = netip.MustParsePrefix("100.64.0.0/10")
	tsV6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

func serve() error {
	if err := load(); err != nil {
		return err
	}
	go func() { // Caddy may still be starting after a reboot
		for i := 0; ; i++ {
			err := pushCaddy()
			if err == nil {
				return
			}
			if i == 30 {
				log.Print(err)
				return
			}
			time.Sleep(time.Second)
		}
	}()
	updateLitestream()
	go sampleStats()
	go watchApps()

	pub := http.NewServeMux()
	pub.HandleFunc("POST /api/deploy/{name}", func(w http.ResponseWriter, r *http.Request) { deployHandler(w, r, false) })
	go func() { log.Fatal(http.ListenAndServe(publicAddr, pub)) }()

	m := http.NewServeMux()
	m.HandleFunc("POST /api/deploy/{name}", func(w http.ResponseWriter, r *http.Request) { deployHandler(w, r, true) })
	m.HandleFunc("GET /api/info", api(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		apps := slices.Sorted(maps.Keys(st.Apps))
		mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"domain": cfg.Domain, "arch": runtime.GOARCH, "version": version, "apps": apps})
	}))
	m.HandleFunc("POST /api/apps/{name}/tokens", api(func(w http.ResponseWriter, r *http.Request) {
		tok, err := createToken(r.PathValue("name"))
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		fmt.Fprintln(w, tok)
	}))
	m.HandleFunc("GET /api/apps", api(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(appInfos())
	}))
	m.HandleFunc("POST /api/apps/{name}/rollback", api(withApp(func(w http.ResponseWriter, r *http.Request, a *App) {
		out := flusher{w, http.NewResponseController(w)}
		if msg := locked(a, func() error {
			if err := rollback(out, a, r.FormValue("release")); err != nil {
				return err
			}
			fmt.Fprintf(out, "SERVING %s\n", a.Current)
			return nil
		}); msg != "" {
			fmt.Fprintf(out, "ERROR: %s\n", msg)
		}
	})))
	m.HandleFunc("PATCH /api/apps/{name}/env", api(patchEnv))
	m.HandleFunc("GET /login", func(w http.ResponseWriter, r *http.Request) { render(w, "login", nil) })
	m.HandleFunc("POST /login", func(w http.ResponseWriter, r *http.Request) {
		if !eq(r.FormValue("token"), cfg.AdminToken) {
			time.Sleep(time.Second)
			render(w, "login", "wrong token")
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "token", Value: cfg.AdminToken, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: 90 * 86400})
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	m.HandleFunc("GET /{$}", ui(func(w http.ResponseWriter, r *http.Request) { indexPage(w, flash{}) }))
	m.HandleFunc("GET /apps/{name}", ui(func(w http.ResponseWriter, r *http.Request) { appPage(w, r, flash{}) }))
	m.HandleFunc("POST /apps/{name}/activate", ui(withApp(func(w http.ResponseWriter, r *http.Request, a *App) {
		appPage(w, r, result(locked(a, func() error { return activate(io.Discard, a, r.FormValue("release")) }), "Now serving "+r.FormValue("release")+"."))
	})))
	m.HandleFunc("POST /apps/{name}/env", ui(withApp(saveEnv)))
	m.HandleFunc("POST /apps/{name}/domains", ui(withApp(func(w http.ResponseWriter, r *http.Request, a *App) {
		appPage(w, r, result(locked(a, func() error { return addDomain(a, r.FormValue("host")) }), "Domain added."))
	})))
	m.HandleFunc("POST /apps/{name}/domains/remove", ui(withApp(func(w http.ResponseWriter, r *http.Request, a *App) {
		appPage(w, r, result(locked(a, func() error { return removeDomain(a, r.FormValue("host")) }), "Domain removed."))
	})))
	m.HandleFunc("POST /apps/{name}/tokens", ui(func(w http.ResponseWriter, r *http.Request) {
		tok, err := createToken(r.PathValue("name"))
		if err != nil {
			appPage(w, r, flash{Err: err.Error()})
			return
		}
		appPage(w, r, flash{Token: tok})
	}))
	m.HandleFunc("POST /apps/{name}/tokens/{id}/revoke", ui(withApp(func(w http.ResponseWriter, r *http.Request, a *App) {
		mu.Lock()
		a.Tokens = slices.DeleteFunc(a.Tokens, func(t Token) bool { return t.ID == r.PathValue("id") })
		err := saveState()
		mu.Unlock()
		if err != nil {
			appPage(w, r, flash{Err: err.Error()})
			return
		}
		appPage(w, r, flash{OK: "Token revoked."})
	})))
	m.HandleFunc("POST /apps/{name}/delete", ui(withApp(func(w http.ResponseWriter, r *http.Request, a *App) {
		if msg := locked(a, func() error { return remove(a) }); msg != "" {
			appPage(w, r, flash{Err: msg})
			return
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})))
	m.HandleFunc("GET /apps/{name}/logs", ui(logs))
	m.HandleFunc("POST /backup", ui(func(w http.ResponseWriter, r *http.Request) {
		if err := run("systemctl", "start", "--no-block", "berta-backup.service"); err != nil {
			indexPage(w, flash{Err: err.Error()})
			return
		}
		indexPage(w, flash{OK: "Backup started."})
	}))

	log.Printf("berta-agent %s listening on %s (admin) and %s (public deploys)", version, adminAddr, publicAddr)
	return http.ListenAndServe(adminAddr, trustedOnly(m))
}

func eq(a, b string) bool { return b != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// trustedOnly lets only loopback and Tailscale peers reach the admin listener.
func trustedOnly(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ap, err := netip.ParseAddrPort(r.RemoteAddr)
		ip := ap.Addr().Unmap()
		if err != nil || !(ip.IsLoopback() || tsV4.Contains(ip) || tsV6.Contains(ip)) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func isAdmin(r *http.Request) bool {
	if c, err := r.Cookie("token"); err == nil && eq(c.Value, cfg.AdminToken) {
		return true
	}
	return eq(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), cfg.AdminToken)
}

func api(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !isAdmin(r) {
			time.Sleep(time.Second)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h(w, r)
	}
}

func ui(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !isAdmin(r) {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		h(w, r)
	}
}

func withApp(h func(http.ResponseWriter, *http.Request, *App)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		a := st.Apps[r.PathValue("name")]
		mu.Unlock()
		if a == nil {
			http.NotFound(w, r)
			return
		}
		h(w, r, a)
	}
}

// locked runs f under the app's deploy lock and returns an error message for the page.
func locked(a *App, f func() error) string {
	l := appLock(a.Name)
	if !l.TryLock() {
		return "a deploy of this app is running, try again in a moment"
	}
	defer l.Unlock()
	if err := f(); err != nil {
		return err.Error()
	}
	return ""
}

// flash is what a page says about the form it answers.
type flash struct {
	Err, OK string
	Token   string // a new deploy token, shown once
	Env     string // the submitted variables, so a failed save doesn't lose them
}

func result(errMsg, ok string) flash {
	if errMsg != "" {
		return flash{Err: errMsg}
	}
	return flash{OK: ok}
}

func render(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := tmpl.ExecuteTemplate(w, name, data); err != nil {
		log.Print(err)
	}
}

// newApp returns the named app, creating it with a fresh port pair. Caller holds mu.
func newApp(name string) (*App, error) {
	if !nameRe.MatchString(name) {
		return nil, fmt.Errorf("invalid app name %q (lowercase letters, digits, dashes)", name)
	}
	if a := st.Apps[name]; a != nil {
		return a, nil
	}
	a := &App{Name: name, Health: "/", Ports: [2]int{st.NextPort, st.NextPort + 1}, Env: map[string]string{}}
	st.NextPort += 2
	st.Apps[name] = a
	return a, nil
}

func createToken(name string) (string, error) {
	mu.Lock()
	defer mu.Unlock()
	a, err := newApp(name)
	if err != nil {
		return "", err
	}
	tok := "dt_" + randHex(24)
	a.Tokens = append(a.Tokens, Token{ID: randHex(4), Hash: hash(tok), Created: time.Now()})
	return tok, saveState()
}

func hasAppToken(r *http.Request, name string) bool {
	h := hash(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	mu.Lock()
	defer mu.Unlock()
	if a := st.Apps[name]; a != nil {
		for _, t := range a.Tokens {
			if eq(h, t.Hash) {
				return true
			}
		}
	}
	return false
}

// deployHandler receives a .tar.gz release; the query carries the berta.toml settings.
func deployHandler(w http.ResponseWriter, r *http.Request, adminOK bool) {
	name := r.PathValue("name")
	if !(adminOK && isAdmin(r)) && !hasAppToken(r, name) {
		time.Sleep(time.Second) // slows down token guessing
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	l := appLock(name)
	if !l.TryLock() {
		http.Error(w, "another deploy of this app is running", http.StatusConflict)
		return
	}
	defer l.Unlock()

	a, prev, err := configure(name, r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// A failed deploy keeps serving the old release, so it must keep the old settings too.
	undo := func(rel string) {
		mu.Lock()
		serving := a.Current == rel
		domain := a.Domain
		a.Type, a.Domain, a.Health, a.DB, a.Aliases = prev.Type, prev.Domain, prev.Health, prev.DB, prev.Aliases
		saveState()
		mu.Unlock()
		if domain != prev.Domain && !slices.Contains(prev.Aliases, domain) {
			deleteDNS(domain)
		}
		// A release that never went live must not take one of the 5 places prune keeps.
		if rel != "" && !serving {
			removeRelease(a, rel)
		}
	}
	if err := ensureDNS(a.Domain); err != nil {
		undo("")
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// Read the whole body before writing: HTTP/1 can't do both at once.
	rel, err := unpack(http.MaxBytesReader(w, r.Body, 2<<30), a)
	if err != nil {
		undo("")
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	out := flusher{w, http.NewResponseController(w)}
	fmt.Fprintf(out, "uploaded release %s\n", rel)
	if note := []rune(r.URL.Query().Get("note")); len(note) > 0 {
		mu.Lock()
		if a.Notes == nil {
			a.Notes = map[string]string{}
		}
		a.Notes[rel] = string(note[:min(len(note), 100)])
		mu.Unlock()
	}
	if err := dumpBeforeDeploy(out, a, rel); err != nil {
		undo(rel)
		fmt.Fprintf(out, "ERROR: %v; old release keeps serving\n", err)
		return
	}
	if err := activate(out, a, rel); err != nil {
		undo(rel)
		fmt.Fprintf(out, "ERROR: %v\n", err)
		return
	}
	prune(a)
	updateLitestream()
	if prev.Domain != "" && prev.Domain != a.Domain {
		deleteDNS(prev.Domain)
	}
	fmt.Fprintf(out, "DEPLOYED https://%s\n", a.Domain)
}

type flusher struct {
	w  io.Writer
	rc *http.ResponseController
}

func (f flusher) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	f.rc.Flush()
	return n, err
}

// configure creates or updates an app from the deploy request's settings.
// It also returns the app's previous domain so its DNS record can be removed.
// configure saves the deploy's settings and returns the app and its settings from before.
func configure(name string, r *http.Request) (*App, App, error) {
	q := r.URL.Query()
	typ, domain, health, db := q.Get("type"), strings.ToLower(q.Get("domain")), q.Get("health"), q.Get("db")
	switch {
	case !slices.Contains([]string{"binary", "node", "static"}, typ):
		return nil, App{}, fmt.Errorf("type must be binary, node or static")
	case !domainRe.MatchString(domain):
		return nil, App{}, fmt.Errorf("invalid domain %q", domain)
	case !slices.Contains([]string{"", "postgres", "sqlite"}, db):
		return nil, App{}, fmt.Errorf("db must be postgres, sqlite or empty")
	case health == "":
		health = "/"
	case !strings.HasPrefix(health, "/"):
		return nil, App{}, fmt.Errorf("health must start with /")
	}
	mu.Lock()
	defer mu.Unlock()
	if n := owner(domain); n != "" && n != name {
		return nil, App{}, fmt.Errorf("domain %s belongs to app %s", domain, n)
	}
	a, err := newApp(name)
	if err != nil {
		return nil, App{}, err
	}
	if a.Type != "" && a.Type != typ && a.Current != "" {
		return nil, App{}, fmt.Errorf("app %s is type %s; delete it in the UI to change its type", name, a.Type)
	}
	prev := *a
	prev.Aliases = slices.Clone(a.Aliases)
	a.Type, a.Domain, a.Health, a.DB = typ, domain, health, db
	a.Aliases = slices.DeleteFunc(a.Aliases, func(h string) bool { return h == domain })
	return a, prev, saveState()
}

// addDomain attaches an extra domain to an app: DNS record first, then the Caddy route.
func addDomain(a *App, host string) error {
	host = strings.ToLower(strings.TrimSpace(host))
	if !domainRe.MatchString(host) {
		return fmt.Errorf("invalid domain %q", host)
	}
	mu.Lock()
	n := owner(host)
	mu.Unlock()
	if n != "" {
		return fmt.Errorf("domain %s belongs to app %s", host, n)
	}
	if err := ensureDNS(host); err != nil {
		return err
	}
	mu.Lock()
	a.Aliases = append(a.Aliases, host)
	err := saveState()
	mu.Unlock()
	if err != nil {
		return err
	}
	return pushCaddy()
}

func removeDomain(a *App, host string) error {
	mu.Lock()
	n := len(a.Aliases)
	a.Aliases = slices.DeleteFunc(a.Aliases, func(h string) bool { return h == host })
	removed := n != len(a.Aliases)
	err := saveState()
	mu.Unlock()
	if err != nil || !removed {
		return err
	}
	deleteDNS(host)
	return pushCaddy()
}

// envValue reads a value the way .env files write it: quotes around it are not part of it.
func envValue(s string) string {
	s = strings.TrimSpace(s)
	if len(s) < 2 || s[0] != s[len(s)-1] || (s[0] != '"' && s[0] != '\'') {
		return s
	}
	if u, err := strconv.Unquote(s); err == nil && s[0] == '"' {
		return u
	}
	return s[1 : len(s)-1]
}

// envText is the reverse: it quotes only values that envValue would otherwise change.
func envText(env map[string]string) string {
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(env)) {
		v := env[k]
		if envValue(v) != v || strings.ContainsAny(v, "\r\n") {
			v = strconv.Quote(v)
		}
		fmt.Fprintf(&b, "%s=%s\n", k, v)
	}
	return b.String()
}

func saveEnv(w http.ResponseWriter, r *http.Request, a *App) {
	env := map[string]string{}
	for _, line := range strings.Split(r.FormValue("env"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, _ := strings.Cut(line, "=")
		if k = strings.TrimSpace(k); !envKeyRe.MatchString(k) {
			appPage(w, r, flash{Err: "invalid variable name " + k, Env: r.FormValue("env")})
			return
		}
		env[k] = envValue(v)
	}
	f := result(locked(a, func() error { return setEnv(io.Discard, a, env) }), "Environment saved.")
	if f.Err != "" {
		f.Env = r.FormValue("env")
	}
	appPage(w, r, f)
}

// setEnv stores env and restarts the app with zero downtime to load it. Caller holds the app's lock.
func setEnv(w io.Writer, a *App, env map[string]string) error {
	mu.Lock()
	a.Env = env
	err := saveState()
	cur := a.Current
	mu.Unlock()
	if err != nil || cur == "" || a.Type == "static" {
		return err
	}
	return activate(w, a, cur)
}

// patchEnv changes the variables in the JSON body and keeps the others; null removes one.
// It creates the app if needed, so variables can be set before the first deploy.
func patchEnv(w http.ResponseWriter, r *http.Request) {
	var changes map[string]*string
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&changes); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	for k, v := range changes {
		if !envKeyRe.MatchString(k) || (v != nil && strings.ContainsRune(*v, 0)) {
			http.Error(w, "invalid variable "+k, http.StatusBadRequest)
			return
		}
	}
	mu.Lock()
	a, err := newApp(r.PathValue("name"))
	mu.Unlock()
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	out := flusher{w, http.NewResponseController(w)}
	msg := locked(a, func() error {
		mu.Lock()
		env := map[string]string{}
		maps.Copy(env, a.Env)
		mu.Unlock()
		for k, v := range changes {
			if v == nil {
				delete(env, k)
			} else {
				env[k] = *v
			}
		}
		return setEnv(out, a, env)
	})
	if msg != "" {
		fmt.Fprintf(out, "ERROR: %s\n", msg)
		return
	}
	fmt.Fprintf(out, "SAVED environment of %s\n", a.Name)
}

type releaseInfo struct {
	Name string `json:"name"`
	Note string `json:"note"`
}

type appInfo struct {
	Name     string        `json:"name"`
	Type     string        `json:"type"`
	Domain   string        `json:"domain"`
	DB       string        `json:"db"`
	Status   string        `json:"status"`
	Current  string        `json:"current"`
	Env      []string      `json:"env"` // names only: values stay on the server and in the web UI
	Releases []releaseInfo `json:"releases"`
}

func appInfos() []appInfo {
	mu.Lock()
	names := slices.Sorted(maps.Keys(st.Apps))
	mu.Unlock()
	out := []appInfo{}
	for _, n := range names {
		mu.Lock()
		a := st.Apps[n]
		if a == nil {
			mu.Unlock()
			continue
		}
		c, env, notes := *a, slices.Sorted(maps.Keys(a.Env)), maps.Clone(a.Notes)
		mu.Unlock()
		i := appInfo{Name: n, Type: c.Type, Domain: c.Domain, DB: c.DB, Status: status(&c), Current: c.Current, Env: env, Releases: []releaseInfo{}}
		for _, r := range releases(n) {
			i.Releases = append(i.Releases, releaseInfo{r, notes[r]})
		}
		out = append(out, i)
	}
	return out
}

func status(a *App) string {
	switch {
	case a.Current == "":
		return "not deployed"
	case a.Type == "static":
		return "active"
	}
	out, _ := exec.Command("systemctl", "is-active", unitName(a, a.Active)).Output()
	return strings.TrimSpace(string(out))
}

func lastBackups() map[string]time.Time {
	m := map[string]time.Time{}
	loadJSON(backupPath, &m)
	return m
}

type appView struct {
	App
	Status     string
	LastBackup time.Time
	EnvText    string
	Releases   []string
	Stats      appStats
	MemoryMB   float64
}

func view(a *App) appView {
	mu.Lock()
	v := appView{App: *a}
	v.Tokens = slices.Clone(a.Tokens)
	v.Aliases = slices.Clone(a.Aliases)
	v.Notes = maps.Clone(a.Notes)
	v.EnvText = envText(a.Env)
	mu.Unlock()
	v.Env = nil
	v.Status = status(&v.App)
	v.LastBackup = lastBackups()[a.Name]
	return v
}

func indexPage(w http.ResponseWriter, f flash) {
	mu.Lock()
	apps := slices.Collect(maps.Values(st.Apps))
	mu.Unlock()
	slices.SortFunc(apps, func(a, b *App) int { return strings.Compare(a.Name, b.Name) })
	stats, minutes := recentStats()
	var views []appView
	for _, a := range apps {
		v := view(a)
		v.Stats = stats[a.Name]
		v.MemoryMB = memoryMB(unitName(a, v.Active))
		views = append(views, v)
	}
	render(w, "index", map[string]any{"Flash": f, "Apps": views, "BackupsOn": backupsOn(), "Version": version, "Minutes": minutes, "System": system()})
}

func appPage(w http.ResponseWriter, r *http.Request, f flash) {
	mu.Lock()
	a := st.Apps[r.PathValue("name")]
	mu.Unlock()
	if a == nil {
		http.NotFound(w, r)
		return
	}
	v := view(a)
	v.Releases = releases(a.Name)
	render(w, "app", map[string]any{"A": v, "Flash": f, "BackupsOn": backupsOn(), "Domain": cfg.Domain, "CF": cfOn(), "Workflow": ci.GitHub(repo, false)})
}

// logs streams journald output as server-sent events. With ?last=N it sends N lines and ends.
func logs(w http.ResponseWriter, r *http.Request) {
	args := []string{"-u", "app-" + r.PathValue("name") + "@*", "--no-pager", "-o", "short-iso"}
	if n, err := strconv.Atoi(r.FormValue("last")); err == nil && n > 0 {
		args = append(args, "-n", strconv.Itoa(n))
	} else {
		args = append(args, "-f", "-n", "200")
	}
	cmd := exec.CommandContext(r.Context(), "journalctl", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		http.Error(w, "journalctl failed", 500)
		return
	}
	defer cmd.Wait()
	w.Header().Set("Content-Type", "text/event-stream")
	rc := http.NewResponseController(w)
	sc := bufio.NewScanner(stdout)
	for sc.Scan() {
		fmt.Fprintf(w, "data: %s\n\n", sc.Text())
		rc.Flush()
	}
}
