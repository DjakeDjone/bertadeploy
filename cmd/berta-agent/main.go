// berta-agent is the BertaDeploy server: it receives releases, switches traffic and serves the web UI.
package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	cfgPath    = "/etc/berta/config.json"
	statePath  = "/var/lib/berta/state.json"
	backupPath = "/var/lib/berta/backups.json"
	dumpsDir   = "/var/lib/berta/dumps" // <app>/<release>.dump: the database just before that release started
	appsDir    = "/srv/apps"
	adminAddr  = ":9000"          // admin token; only loopback and Tailscale peers
	publicAddr = "127.0.0.1:9001" // deploy tokens; Caddy proxies deploy.<domain>/api/deploy/* here
	firstPort  = 31000
)

var (
	version = "dev"
	repo    = "" // owner/name of the GitHub repo, set by GoReleaser
)

type Config struct {
	Domain         string `json:"domain"`
	AdminToken     string `json:"admin_token"`
	S3Endpoint     string `json:"s3_endpoint"`
	S3Bucket       string `json:"s3_bucket"`
	S3Key          string `json:"s3_key"`
	S3Secret       string `json:"s3_secret"`
	ResticPassword string `json:"restic_password"`
	CFToken        string `json:"cf_token"`   // Zone:Read, DNS:Edit, Account Cloudflare Tunnel:Edit
	CFAccount      string `json:"cf_account"` // detected from cloudflared's tunnel token
	CFTunnel       string `json:"cf_tunnel"`
	AlertURL       string `json:"alert_url"` // gets a plain-text POST, e.g. an ntfy topic
}

type Token struct {
	ID      string    `json:"id"`
	Hash    string    `json:"hash"`
	Created time.Time `json:"created"`
}

type App struct {
	Name    string            `json:"name"`
	Type    string            `json:"type"`    // binary | node | static
	Domain  string            `json:"domain"`  // from berta.toml
	Aliases []string          `json:"aliases"` // extra domains added in the web UI
	Health  string            `json:"health"`
	DB      string            `json:"db"` // postgres | sqlite | ""
	Ports   [2]int            `json:"ports"`
	Active  int               `json:"active"`  // port serving traffic, 0 = none
	Current string            `json:"current"` // release serving traffic
	Notes   map[string]string `json:"notes"`   // release -> git commit it was built from
	Env     map[string]string `json:"env"`
	DBPass  string            `json:"db_pass"`
	Tokens  []Token           `json:"tokens"`
}

type State struct {
	Apps     map[string]*App `json:"apps"`
	NextPort int             `json:"next_port"`
}

var (
	mu  sync.Mutex // guards st
	st  = State{Apps: map[string]*App{}, NextPort: firstPort}
	cfg Config
)

func main() {
	cmd := ""
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case "setup":
		err = setup(os.Args[2:])
	case "serve":
		err = serve()
	case "backup":
		if err = backup(); err != nil {
			if aerr := alert(fmt.Sprintf("Backup problem: %v", err)); aerr != nil {
				fmt.Fprintln(os.Stderr, aerr)
			}
		}
	case "restore":
		err = restore(os.Args[2:])
	case "upgrade":
		err = upgrade()
	case "version":
		fmt.Println(version)
	default:
		fmt.Println("usage: berta-agent setup | serve | backup | restore [app] [date|release] | upgrade | version")
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func load() error {
	if err := loadJSON(cfgPath, &cfg); err != nil {
		return fmt.Errorf("%w (run: sudo berta-agent setup)", err)
	}
	if err := loadJSON(statePath, &st); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func loadJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// saveJSON writes atomically so a crash never leaves a half-written file.
func saveJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	os.MkdirAll(filepath.Dir(path), 0o700)
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync() // a power cut on the Pi must not leave an empty file behind the rename
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// saveState must be called with mu held.
func saveState() error { return saveJSON(statePath, &st) }

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func hash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// run executes a command and returns its output in the error on failure.
func run(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func sh(script string) error { return run("sh", "-ec", script) }

// writeIfChanged reports whether the file content changed.
func writeIfChanged(path, content string, mode os.FileMode) (bool, error) {
	if old, err := os.ReadFile(path); err == nil && string(old) == content {
		return false, nil
	}
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		return true, err
	}
	return true, os.Chmod(path, mode) // WriteFile keeps an existing file's mode, e.g. a 0644 packaged litestream.yml
}

func upgrade() error {
	if repo == "" {
		return fmt.Errorf("this build has no release repo; rebuild and copy the binary by hand")
	}
	return sh(fmt.Sprintf("curl -fsSL https://github.com/%s/releases/latest/download/install.sh | BERTA_REPO=%s sh -s berta-agent && systemctl restart berta-agent", repo, repo))
}
