package main

import (
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

func backupsOn() bool { return cfg.S3Bucket != "" }

func resticEnv() []string {
	return append(os.Environ(),
		"RESTIC_REPOSITORY=s3:"+strings.TrimSuffix(cfg.S3Endpoint, "/")+"/"+cfg.S3Bucket+"/restic",
		"RESTIC_PASSWORD="+cfg.ResticPassword,
		"AWS_ACCESS_KEY_ID="+cfg.S3Key,
		"AWS_SECRET_ACCESS_KEY="+cfg.S3Secret,
	)
}

func restic(args ...string) *exec.Cmd {
	c := exec.Command("restic", args...)
	c.Env = resticEnv()
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	return c
}

func resticInit() error {
	if c := restic("cat", "config"); c.Run() == nil {
		return nil
	}
	return restic("init").Run()
}

// backup runs from the nightly timer: every postgres database and every data folder into restic, then prune.
func backup() error {
	if err := load(); err != nil {
		return err
	}
	if !backupsOn() {
		return fmt.Errorf("backups are not configured (run: sudo berta-agent setup)")
	}
	if err := resticInit(); err != nil {
		return fmt.Errorf("cannot open the backup bucket: %w", err)
	}
	done := map[string]time.Time{}
	loadJSON(backupPath, &done)
	var failed []string
	for _, name := range slices.Sorted(maps.Keys(st.Apps)) {
		if err := backupFiles(st.Apps[name]); err != nil {
			fmt.Fprintf(os.Stderr, "%s files: %v\n", name, err)
			failed = append(failed, name+" files")
		}
		if st.Apps[name].DB != "postgres" {
			continue
		}
		if err := backupDB(name); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", name, err)
			failed = append(failed, name)
			continue
		}
		done[name] = time.Now()
	}
	// The agent's own state (apps, env vars, DB passwords) so a lost server can be rebuilt.
	if err := restic("backup", "--tag", "berta-agent", "--exclude", dumpsDir, filepath.Dir(statePath), filepath.Dir(cfgPath)).Run(); err != nil {
		failed = append(failed, "agent state")
	}
	saveJSON(backupPath, done)
	// keep-last: "Back up now" after a mishap must not drop the same day's good backup
	if err := restic("forget", "--keep-last", "5", "--keep-daily", "7", "--keep-weekly", "4", "--keep-monthly", "6", "--prune").Run(); err != nil {
		return fmt.Errorf("cannot remove old backups: %w", err)
	}
	if len(failed) > 0 {
		return fmt.Errorf("backup failed for: %s", strings.Join(failed, ", "))
	}
	return nil
}

// backupDB dumps to a temp file first: piping straight into restic would save a truncated
// snapshot when pg_dump fails, and forget could then prune the last good ones.
func backupDB(name string) error {
	f, err := os.CreateTemp("", "berta-*.dump")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := pgDump(name, f); err != nil {
		return err
	}
	if _, err := f.Seek(0, 0); err != nil {
		return err
	}
	up := restic("backup", "--stdin", "--stdin-filename", name+".dump", "--tag", name)
	up.Stdin = f
	return up.Run()
}

func pgDump(name string, f *os.File) error {
	var msg strings.Builder
	dump := exec.Command("runuser", "-u", "postgres", "--", "pg_dump", "-Fc", name)
	dump.Stdout, dump.Stderr = f, &msg
	if err := dump.Run(); err != nil {
		return fmt.Errorf("pg_dump: %w: %s", err, strings.TrimSpace(msg.String()))
	}
	return nil
}

// dumpBeforeDeploy saves the database as it was before rel, because a rollback can't undo rel's migrations.
func dumpBeforeDeploy(w io.Writer, a *App, rel string) error {
	if a.DB != "postgres" || a.DBPass == "" { // no password yet means no database yet
		return nil
	}
	dir := filepath.Join(dumpsDir, a.Name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, rel+".dump"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	fmt.Fprintln(w, "saving a copy of the database")
	if err := pgDump(a.Name, f); err != nil {
		os.Remove(f.Name())
		return err
	}
	// Failed deploys count too: their migrations may have run. ReadDir sorts oldest first.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries[:max(0, len(entries)-10)] {
		os.Remove(filepath.Join(dir, e.Name()))
	}
	return nil
}

func filesTag(name string) string { return "files:" + name }

// sqliteFiles are the parts of an app's data folder that litestream backs up; a plain copy of them could be torn.
var sqliteFiles = []string{"app.db", "app.db-wal", "app.db-shm", ".app.db-litestream"}

func backupFiles(a *App) error {
	data := filepath.Join(appDir(a.Name), "data")
	if _, err := os.Stat(data); os.IsNotExist(err) {
		return nil // never deployed
	}
	args := []string{"backup", "--tag", filesTag(a.Name), data}
	if a.DB == "sqlite" {
		for _, f := range sqliteFiles {
			args = append(args, "--exclude", filepath.Join(data, f))
		}
	}
	return restic(args...).Run()
}

// updateLitestream replicates every sqlite app's database to the bucket continuously.
func updateLitestream() {
	if !backupsOn() {
		return
	}
	if _, err := exec.LookPath("litestream"); err != nil {
		return
	}
	applyMu.Lock() // a slower call must not write an older app list over a newer one
	defer applyMu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "access-key-id: %q\nsecret-access-key: %q\ndbs:\n", cfg.S3Key, cfg.S3Secret)
	n := 0
	mu.Lock()
	for _, name := range slices.Sorted(maps.Keys(st.Apps)) {
		if st.Apps[name].DB != "sqlite" {
			continue
		}
		n++
		fmt.Fprintf(&b, "  - path: %s\n    replicas:\n      - type: s3\n        bucket: %q\n        path: litestream/%s\n        endpoint: %q\n        force-path-style: true\n",
			filepath.Join(appDir(name), "data", "app.db"), cfg.S3Bucket, name, cfg.S3Endpoint)
	}
	mu.Unlock()
	changed, _ := writeIfChanged("/etc/litestream.yml", b.String(), 0o600)
	switch {
	case n == 0:
		run("systemctl", "disable", "--now", "litestream")
	case changed:
		run("systemctl", "enable", "litestream")
		run("systemctl", "restart", "litestream")
	default:
		run("systemctl", "enable", "--now", "litestream")
	}
}
