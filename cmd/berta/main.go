// berta is the BertaDeploy CLI for laptops and CI: build, pack, upload.
package main

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"bertadeploy/internal/ci"
)

var (
	version = "dev"
	repo    = "" // owner/name of the GitHub repo, set by GoReleaser
)

func main() {
	http.DefaultTransport.(*http.Transport).DialContext = (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	args := os.Args[1:]
	cmd := ""
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		args[0] = "help"
	}
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "", "deploy":
		err = deploy(args)
	case "login":
		err = login(args)
	case "init":
		err = initCmd(args)
	case "token":
		if len(args) == 0 || len(args) > 2 || args[0] != "create" {
			err = fmt.Errorf("usage: berta token create [app]")
			break
		}
		err = tokenCreate(args[1:])
	case "logs":
		err = logs(args)
	case "status":
		err = statusCmd(args)
	case "rollback":
		err = rollback(args)
	case "env":
		err = envCmd(args)
	case "completion":
		err = completion(args)
	case "__complete":
		printCompletions(args)
	case "version":
		fmt.Println(version)
	case "help":
		fmt.Println(usage())
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s\n", cmd, usage())
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

type creds struct {
	URL   string `json:"url"`
	Token string `json:"token"`
}

func credsPath() string {
	dir, _ := os.UserConfigDir()
	return filepath.Join(dir, "berta", "config.json")
}

// loadCreds prefers BERTA_URL/BERTA_TOKEN (CI) over the saved login.
func loadCreds() (creds, error) {
	c := creds{os.Getenv("BERTA_URL"), os.Getenv("BERTA_TOKEN")}
	if c.URL == "" {
		var saved creds
		if b, err := os.ReadFile(credsPath()); err == nil {
			json.Unmarshal(b, &saved)
		}
		c.URL = saved.URL
		if c.Token == "" {
			c.Token = saved.Token
		}
	}
	if c.URL == "" || c.Token == "" {
		return c, fmt.Errorf("not logged in: run berta login <url> <token>, or set BERTA_URL and BERTA_TOKEN")
	}
	c.URL = strings.TrimSuffix(c.URL, "/")
	return c, nil
}

func request(c creds, method, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequest(method, c.URL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			return nil, fmt.Errorf("cannot reach %s (is Tailscale connected?): %w", c.URL, op)
		}
		return nil, err
	}
	if resp.StatusCode != 200 {
		msg, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return nil, fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	return resp, nil
}

type info struct {
	Domain, Arch string
	Apps         []string
}

func serverInfo(c creds) (info, error) {
	var i info
	resp, err := request(c, "GET", "/api/info", nil)
	if err != nil {
		return i, err
	}
	defer resp.Body.Close()
	return i, json.NewDecoder(resp.Body).Decode(&i)
}

func login(args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: berta login <url> <admin-token>")
	}
	c := creds{strings.TrimSuffix(args[0], "/"), args[1]}
	i, err := serverInfo(c)
	if err != nil {
		return err
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	os.MkdirAll(filepath.Dir(credsPath()), 0o700)
	if err := os.WriteFile(credsPath(), b, 0o600); err != nil {
		return err
	}
	fmt.Printf("logged in (server %s, domain %s)\n", i.Arch, i.Domain)
	return nil
}

func logs(args []string) error {
	fs := flag.NewFlagSet("logs", flag.ExitOnError)
	last := fs.Int("last", 0, "print this many lines and exit instead of following")
	fs.Parse(args)
	app, err := appArg(fs.Args())
	if err != nil {
		return err
	}
	c, err := loadCreds()
	if err != nil {
		return err
	}
	i, err := serverInfo(c)
	if err != nil {
		return err
	}
	if err := checkApp(app, i.Apps); err != nil {
		return err
	}
	resp, err := request(c, "GET", fmt.Sprintf("/apps/%s/logs?last=%d", url.PathEscape(app), *last), nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if line, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
			fmt.Println(line)
		}
	}
	return sc.Err()
}

func tokenCreate(args []string) error {
	app, err := appArg(args)
	if err != nil {
		return err
	}
	c, err := loadCreds()
	if err != nil {
		return err
	}
	resp, err := request(c, "POST", "/api/apps/"+url.PathEscape(app)+"/tokens", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	tok, _ := io.ReadAll(resp.Body)
	i, err := serverInfo(c)
	if err != nil {
		return err
	}
	secrets := [][2]string{{"BERTA_URL", "https://deploy." + i.Domain}, {"BERTA_TOKEN", strings.TrimSpace(string(tok))}}
	if setSecrets(secrets) {
		fmt.Println("set BERTA_URL and BERTA_TOKEN in the GitHub repo; commit berta.toml and .github/workflows/deploy.yml, then push to deploy")
		return nil
	}
	fmt.Println("Add these two secrets to the GitHub repo (Settings > Secrets and variables > Actions):")
	for _, kv := range secrets {
		fmt.Printf("  %-12s %s\n", kv[0], kv[1])
	}
	return nil
}

// setSecrets stores the secrets in the current directory's GitHub repo with the gh CLI, if gh is installed and logged in.
func setSecrets(secrets [][2]string) bool {
	if exec.Command("gh", "auth", "status").Run() != nil {
		return false
	}
	for _, kv := range secrets {
		cmd := exec.Command("gh", "secret", "set", kv[0])
		cmd.Stdin, cmd.Stderr = strings.NewReader(kv[1]), os.Stderr // stdin keeps the token out of the process list
		if cmd.Run() != nil {
			return false
		}
	}
	return true
}

// parseToml reads the flat key = "value" subset of TOML that berta.toml uses.
// shortcut: no tables, arrays or multi-line strings; switch to a TOML library if berta.toml grows those.
func parseToml(s string) (map[string]string, error) {
	m := map[string]string{}
	for n, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("berta.toml line %d: expected key = value", n+1)
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch {
		case strings.HasPrefix(v, `"`):
			end := 1
			for end < len(v) && v[end] != '"' {
				if v[end] == '\\' {
					end++
				}
				end++
			}
			if end >= len(v) {
				return nil, fmt.Errorf("berta.toml line %d: unclosed string", n+1)
			}
			u, err := strconv.Unquote(v[:end+1])
			if err != nil {
				return nil, fmt.Errorf("berta.toml line %d: %v", n+1, err)
			}
			v = u
		case strings.HasPrefix(v, "'"):
			end := strings.Index(v[1:], "'")
			if end < 0 {
				return nil, fmt.Errorf("berta.toml line %d: unclosed string", n+1)
			}
			v = v[1 : end+1]
		default:
			v, _, _ = strings.Cut(v, "#")
			v = strings.TrimSpace(v)
		}
		m[k] = v
	}
	return m, nil
}

func readConfig() (map[string]string, error) {
	b, err := os.ReadFile("berta.toml")
	if err != nil {
		return nil, fmt.Errorf("%w (run berta init first)", err)
	}
	m, err := parseToml(string(b))
	if err != nil {
		return nil, err
	}
	for _, k := range []string{"name", "type", "domain", "artifact"} {
		if m[k] == "" {
			return nil, fmt.Errorf("berta.toml: %s is missing", k)
		}
	}
	return m, nil
}

func deploy(args []string) error {
	fs := flag.NewFlagSet("deploy", flag.ExitOnError)
	noBuild := fs.Bool("no-build", false, "skip the build command (CI already built)")
	fs.Parse(args)
	cfg, err := readConfig()
	if err != nil {
		return err
	}
	c, err := loadCreds()
	if err != nil {
		return err
	}
	note := gitNote() // before the build, which may touch tracked files
	if !*noBuild && cfg["build"] != "" {
		fmt.Println("$", cfg["build"])
		cmd := exec.Command("sh", "-c", cfg["build"])
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("build failed: %w", err)
		}
	}
	if _, err := os.Stat(cfg["artifact"]); err != nil {
		return fmt.Errorf("artifact: %w", err)
	}

	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(pack(pw, cfg["artifact"])) }()
	q := url.Values{"type": {cfg["type"]}, "domain": {cfg["domain"]}, "health": {cfg["health"]}, "db": {cfg["db"]}, "note": {note}}
	fmt.Printf("uploading %s to %s\n", cfg["artifact"], c.URL)
	return stream(c, "POST", "/api/deploy/"+url.PathEscape(cfg["name"])+"?"+q.Encode(), pr, "DEPLOYED")
}

// pack writes path as .tar.gz. A single file (a binary) is stored as "app".
func pack(w io.Writer, path string) error {
	// WalkDir doesn't follow a symlinked root and would pack nothing.
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	err = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// a static site is served as-is, so these would be public (e.g. artifact = ".")
		if p != path && (d.Name() == ".git" || strings.HasPrefix(d.Name(), ".env")) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		link := ""
		if info.Mode()&fs.ModeSymlink != 0 {
			if link, err = os.Readlink(p); err != nil {
				return err
			}
		}
		h, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(path, p)
		if rel == "." {
			if !info.Mode().IsRegular() {
				return nil
			}
			rel = "app"
		}
		h.Name, h.Uid, h.Gid, h.Uname, h.Gname = filepath.ToSlash(rel), 0, 0, "", ""
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	})
	if err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

func prompt(in *bufio.Reader, q, def string) string {
	fmt.Printf("%s [%s]: ", q, def)
	line, _ := in.ReadString('\n')
	if line = strings.TrimSpace(line); line != "" {
		return line
	}
	return def
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// submatch returns re's first capture group in file, or def.
func submatch(file, re, def string) string {
	b, _ := os.ReadFile(file)
	if m := regexp.MustCompile(re).FindSubmatch(b); m != nil {
		return string(m[1])
	}
	return def
}

func initCmd(args []string) error {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	ci := fs.String("ci", "", "also write a CI workflow (github)")
	fs.Parse(args)
	if *ci != "" && *ci != "github" {
		return fmt.Errorf("only --ci github is supported")
	}
	in := bufio.NewReader(os.Stdin)
	if !exists("berta.toml") {
		if err := writeToml(in); err != nil {
			return err
		}
	} else if *ci == "" {
		return fmt.Errorf("berta.toml already exists")
	}
	if *ci == "github" {
		return writeWorkflow(in)
	}
	return nil
}

func packageManager() string {
	switch {
	case exists("bun.lock"), exists("bun.lockb"):
		return "bun"
	case exists("pnpm-lock.yaml"):
		return "pnpm"
	case exists("yarn.lock"):
		return "yarn"
	}
	return "npm"
}

func writeToml(in *bufio.Reader) error {
	i := info{Arch: "arm64"}
	if c, err := loadCreds(); err == nil {
		if si, err := serverInfo(c); err == nil {
			i = si
		}
	}
	wd, _ := os.Getwd()
	name := strings.Trim(regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(strings.ToLower(filepath.Base(wd)), "-"), "-")
	if name == "" || name[0] < 'a' {
		name = "app" + name
	}
	var typ, build, artifact, health string
	nuxt, _ := filepath.Glob("nuxt.config.*")
	cpu := map[string]string{"arm64": "aarch64", "amd64": "x86_64"}[i.Arch]
	if cpu == "" {
		cpu = i.Arch // shortcut: other CPUs get Go's name, which Rust/Zig/Deno may reject; fix the target in berta.toml
	}
	switch {
	case exists("go.mod"):
		typ, health = "binary", "/health"
		build = fmt.Sprintf("CGO_ENABLED=0 GOOS=linux GOARCH=%s go build -trimpath -ldflags=-s -o dist/app .", i.Arch)
		artifact = "dist/app"
	case exists("Cargo.toml"):
		// zigbuild links static musl binaries, C dependencies (ring, openssl-src) included
		target := cpu + "-unknown-linux-musl"
		typ, health = "binary", "/health"
		build = "cargo zigbuild --release --target " + target
		artifact = "target/" + target + "/release/" + submatch("Cargo.toml", `(?m)^name\s*=\s*"([^"]+)"`, name)
	case exists("build.zig"):
		typ, health = "binary", "/health"
		build = "zig build -Doptimize=ReleaseSafe -Dtarget=" + cpu + "-linux-musl"
		artifact = "zig-out/bin/" + submatch("build.zig", `\.name\s*=\s*"([^"]+)"`, name)
	case len(nuxt) > 0:
		pm := packageManager()
		if choose(in, "Nuxt: node (server-side rendering) or static (nuxt generate)?", "node", "static") == "static" {
			typ, build, artifact = "static", pm+" run generate", ".output/public"
		} else {
			typ, build, artifact = "node", pm+" run build", ".output"
		}
		health = "/"
	case exists("deno.json"), exists("deno.jsonc"):
		typ, health = "binary", "/health"
		build = "deno compile -A --target " + cpu + "-unknown-linux-gnu -o dist/app main.ts"
		artifact = "dist/app"
	default:
		return fmt.Errorf("no go.mod, Cargo.toml, build.zig, deno.json or nuxt.config.* here; write berta.toml by hand (see README)")
	}
	name = prompt(in, "App name", name)
	domain := name + ".example.com"
	if i.Domain != "" {
		domain = name + "." + i.Domain
	}
	domain = prompt(in, "Domain", domain)
	db := ""
	if typ != "static" {
		if db = choose(in, "Database?", "none", "postgres", "sqlite"); db == "none" {
			db = ""
		}
	}
	var b strings.Builder
	for _, kv := range [][2]string{{"name", name}, {"type", typ}, {"domain", domain}, {"build", build}, {"artifact", artifact}, {"health", health}, {"db", db}} {
		if kv[1] != "" {
			fmt.Fprintf(&b, "%-8s = %s\n", kv[0], strconv.Quote(kv[1]))
		}
	}
	if err := os.WriteFile("berta.toml", []byte(b.String()), 0o644); err != nil {
		return err
	}
	fmt.Print("wrote berta.toml:\n\n" + b.String() + "\nRun: berta\n")
	return nil
}

func writeWorkflow(in *bufio.Reader) error {
	cfg, err := readConfig()
	if err != nil {
		return err
	}
	tags := choose(in, "Deploy on pushes to main or on version tags (v*)?", "main", "tags") == "tags"
	os.MkdirAll(".github/workflows", 0o755)
	if err := os.WriteFile(".github/workflows/deploy.yml", []byte(ci.GitHub(repo, tags)), 0o644); err != nil {
		return err
	}
	fmt.Println("wrote .github/workflows/deploy.yml")
	if _, err := loadCreds(); err != nil {
		fmt.Printf("Next: berta login, then berta token create %s\n", cfg["name"])
		return nil
	}
	return tokenCreate([]string{cfg["name"]})
}
