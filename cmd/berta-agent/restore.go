package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

var relRe = regexp.MustCompile(`^\d{8}-\d{6}$`)

// restore brings back an app's database and files. What was there before is kept next to it.
//
//	restore                 on a new server: the apps, their env vars, domains and tokens
//	restore shop            the newest backup
//	restore shop 2026-12-20 the last backup up to that day
//	restore shop <release>  the database as it was just before that release was deployed
func restore(args []string) error {
	if len(args) > 2 {
		return fmt.Errorf("usage: berta-agent restore [app] [date|release]")
	}
	if os.Geteuid() != 0 {
		return fmt.Errorf("run as root: sudo berta-agent restore")
	}
	// Catching these keeps Ctrl-C or a lost SSH session from skipping the deferred restarts below.
	signal.Notify(make(chan os.Signal, 1), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGPIPE)
	// The agent holds the state in memory and could deploy into the data being replaced.
	if err := run("systemctl", "stop", "berta-agent"); err != nil {
		return err
	}
	defer run("systemctl", "start", "berta-agent")
	if err := load(); err != nil {
		return err
	}
	if len(args) == 0 {
		return restoreState()
	}
	a := st.Apps[args[0]]
	if a == nil || a.Type == "" {
		return fmt.Errorf("no app %q on this server (on a new server run berta-agent restore first)", args[0])
	}
	when := ""
	if len(args) == 2 {
		when = args[1]
	}
	return restoreApp(a, when)
}

// restoreState loads the old server's app list. Releases aren't backed up, so every app counts as not deployed.
func restoreState() error {
	if len(st.Apps) > 0 {
		return fmt.Errorf("this server already has apps; restore one with: berta-agent restore <app>")
	}
	if !backupsOn() {
		return fmt.Errorf("backups are not configured (run: sudo berta-agent setup)")
	}
	id, err := findSnapshot("berta-agent", time.Time{})
	if err != nil {
		return err
	}
	if id == "" {
		return fmt.Errorf("no backup of the agent's state in this bucket")
	}
	var buf bytes.Buffer
	c := restic("dump", id, statePath)
	c.Stdout = &buf
	if err := c.Run(); err != nil {
		return fmt.Errorf("restic: %w", err)
	}
	if err := json.Unmarshal(buf.Bytes(), &st); err != nil {
		return err
	}
	for _, a := range st.Apps {
		a.Active, a.Current, a.Notes, a.DBPass = 0, "", nil, "" // no password: provision creates the database user again
	}
	if err := saveState(); err != nil {
		return err
	}
	fmt.Println("Restored the settings of these apps. For each one, restore its data BEFORE deploying it again:")
	for _, n := range slices.Sorted(maps.Keys(st.Apps)) {
		fmt.Println("  sudo berta-agent restore", n)
	}
	return nil
}

// restoreApp prepares everything next to the live data first, so the app is only down for the switch.
func restoreApp(a *App, when string) error {
	stamp := time.Now().UTC().Format("20060102_150405")
	fromDump := relRe.MatchString(when)
	var until time.Time
	switch {
	case fromDump && a.DB != "postgres":
		return fmt.Errorf("only postgres apps have a dump per release")
	case !fromDump && !backupsOn():
		return fmt.Errorf("backups are not configured (run: sudo berta-agent setup)")
	case !fromDump && when != "":
		day, err := time.ParseInLocation("2006-01-02", when, time.Local)
		if err != nil {
			return fmt.Errorf("%q is neither a date like 2026-12-20 nor a release", when)
		}
		until = day.AddDate(0, 0, 1)
	}
	if err := os.MkdirAll(appDir(a.Name), 0o755); err != nil {
		return err
	}
	if err := provision(a); err != nil {
		return err
	}

	newDB := a.Name + "_restore"
	if a.DB == "postgres" {
		dump, err := fetchDump(a.Name, when, until)
		if err != nil {
			return err
		}
		defer dump.Close()
		defer psql(fmt.Sprintf(`DROP DATABASE IF EXISTS "%s"`, newDB)) // gone already if the switch worked
		if err := loadDump(a.Name, newDB, dump); err != nil {
			return err
		}
	}
	newData := ""
	if !fromDump {
		work := filepath.Join(appDir(a.Name), "restore-"+stamp)
		if err := os.Mkdir(work, 0o700); err != nil {
			return err
		}
		defer os.RemoveAll(work)
		var err error
		if newData, err = fetchData(a, work, until); err != nil {
			return err
		}
	}
	if a.DB != "postgres" && newData == "" {
		return fmt.Errorf("no backup of %s found", a.Name)
	}

	if a.Active != 0 {
		unit := unitName(a, a.Active)
		if err := run("systemctl", "stop", unit); err != nil {
			return err
		}
		defer func() {
			if err := run("systemctl", "start", unit); err != nil {
				fmt.Fprintln(os.Stderr, err)
			}
		}()
	}
	if a.DB == "postgres" {
		old := a.Name + "_before_" + stamp
		if err := psql(fmt.Sprintf(`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = '%[1]s' \g /dev/null
BEGIN;
ALTER DATABASE "%[1]s" RENAME TO "%[2]s";
ALTER DATABASE "%[3]s" RENAME TO "%[1]s";
COMMIT;`, a.Name, old, newDB)); err != nil {
			return err
		}
		fmt.Printf("database restored; the previous one is kept. To delete it:\n  sudo -u postgres dropdb %s\n", old)
	}
	if newData != "" {
		if a.DB == "sqlite" {
			run("systemctl", "stop", "litestream")
			defer updateLitestream()
		}
		data := filepath.Join(appDir(a.Name), "data")
		old := data + "-before-" + stamp
		if err := os.Rename(data, old); err != nil {
			return err
		}
		if err := os.Rename(newData, data); err != nil {
			os.Rename(old, data)
			return err
		}
		fmt.Printf("data folder restored; the previous one is kept. To delete it:\n  sudo rm -r %s\n", old)
	}
	if a.Active == 0 {
		fmt.Printf("%s has no running release: deploy it with berta\n", a.Name)
	}
	return nil
}

// findSnapshot returns the newest snapshot with this tag before until (zero: any), "" if there is none.
func findSnapshot(tag string, until time.Time) (string, error) {
	var buf bytes.Buffer
	c := restic("snapshots", "--json", "--tag", tag)
	c.Stdout = &buf
	if err := c.Run(); err != nil {
		return "", fmt.Errorf("restic: %w", err)
	}
	return pickSnapshot(buf.Bytes(), until)
}

func pickSnapshot(list []byte, until time.Time) (string, error) {
	var snaps []struct {
		ID   string
		Time time.Time
	}
	if err := json.Unmarshal(list, &snaps); err != nil {
		return "", err
	}
	id, newest := "", time.Time{}
	for _, s := range snaps {
		if s.Time.After(newest) && (until.IsZero() || s.Time.Before(until)) {
			id, newest = s.ID, s.Time
		}
	}
	if id != "" {
		fmt.Println("using the backup from", newest.Local().Format("2006-01-02 15:04"))
	}
	return id, nil
}

// fetchDump opens the dump taken before release when, or downloads the nightly one.
func fetchDump(name, when string, until time.Time) (*os.File, error) {
	if relRe.MatchString(when) {
		f, err := os.Open(filepath.Join(dumpsDir, name, when+".dump"))
		if err != nil {
			return nil, fmt.Errorf("%w (see: sudo ls %s)", err, filepath.Join(dumpsDir, name))
		}
		return f, nil
	}
	id, err := findSnapshot(name, until)
	if err != nil {
		return nil, err
	}
	if id == "" {
		return nil, fmt.Errorf("no database backup of %s found", name)
	}
	f, err := os.CreateTemp("", "berta-*.dump")
	if err != nil {
		return nil, err
	}
	os.Remove(f.Name()) // the open file stays usable
	c := restic("dump", id, "/"+name+".dump")
	c.Stdout = f
	if err := c.Run(); err != nil {
		f.Close()
		return nil, fmt.Errorf("restic: %w", err)
	}
	_, err = f.Seek(0, io.SeekStart)
	return f, err
}

func loadDump(owner, db string, dump *os.File) error {
	if err := psql(fmt.Sprintf(`DROP DATABASE IF EXISTS "%[1]s";
CREATE DATABASE "%[1]s" OWNER "%[2]s";
REVOKE CONNECT ON DATABASE "%[1]s" FROM PUBLIC;`, db, owner)); err != nil {
		return err
	}
	c := exec.Command("runuser", "-u", "postgres", "--", "pg_restore", "--exit-on-error", "-d", db)
	c.Stdin = dump
	if out, err := c.CombinedOutput(); err != nil {
		return fmt.Errorf("pg_restore: %v: %s", err, bytes.TrimSpace(out))
	}
	return nil
}

// fetchData builds the app's restored data folder inside work and returns its path, "" if there is no backup.
func fetchData(a *App, work string, until time.Time) (string, error) {
	live := filepath.Join(appDir(a.Name), "data")
	data := filepath.Join(work, live) // restic recreates the full path below its target
	id, err := findSnapshot(filesTag(a.Name), until)
	if err != nil {
		return "", err
	}
	switch {
	case id != "":
		if err := restic("restore", id, "--target", work).Run(); err != nil {
			return "", fmt.Errorf("restic: %w", err)
		}
	case a.DB != "sqlite":
		return "", nil
	default: // the database is backed up continuously, the files not yet: keep the current files
		fmt.Println("no backup of the files in the data folder found: keeping the current ones")
		if err := os.MkdirAll(filepath.Dir(data), 0o700); err != nil {
			return "", err
		}
		if err := run("cp", "-a", live, data); err != nil {
			return "", err
		}
		for _, f := range sqliteFiles {
			os.RemoveAll(filepath.Join(data, f))
		}
	}
	if a.DB == "sqlite" {
		args := []string{"restore", "-config", "/etc/litestream.yml", "-o", filepath.Join(data, "app.db")}
		if !until.IsZero() && until.Before(time.Now()) {
			args = append(args, "-timestamp", until.UTC().Format(time.RFC3339))
		}
		updateLitestream() // writes the config if the agent hasn't yet
		if err := run("litestream", append(args, filepath.Join(live, "app.db"))...); err != nil {
			return "", err
		}
		for _, f := range []string{"app.db.tmp-wal", "app.db.tmp-shm"} { // litestream leaves these behind
			os.Remove(filepath.Join(data, f))
		}
	}
	user := "app-" + a.Name // its uid can differ on a new server
	return data, run("chown", "-R", user+":"+user, data)
}

// psql runs sql as the postgres superuser. App names are validated by nameRe, so quoting them is enough.
func psql(sql string) error {
	cmd := exec.Command("runuser", "-u", "postgres", "--", "psql", "-v", "ON_ERROR_STOP=1", "-q")
	cmd.Stdin = strings.NewReader(sql)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("psql: %v: %s", err, bytes.TrimSpace(out))
	}
	return nil
}
