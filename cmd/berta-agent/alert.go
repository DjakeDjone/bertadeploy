package main

import (
	"fmt"
	"log"
	"net/http"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// alert posts msg as plain text to the configured URL; ntfy shows the body as a notification.
func alert(msg string) error {
	if cfg.AlertURL == "" {
		return nil
	}
	client := http.Client{Timeout: 10 * time.Second}
	resp, err := client.Post(cfg.AlertURL, "text/plain; charset=utf-8", strings.NewReader("BertaDeploy: "+msg))
	if err != nil {
		return fmt.Errorf("alert: %w", err)
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("alert: %s", resp.Status)
	}
	return nil
}

type target struct{ name, unit, url string }

func watchTargets() []target {
	mu.Lock()
	defer mu.Unlock()
	var ts []target
	sqlite := false
	for n, a := range st.Apps {
		sqlite = sqlite || a.DB == "sqlite"
		if a.Active != 0 {
			ts = append(ts, target{n, unitName(a, a.Active), fmt.Sprintf("http://127.0.0.1:%d%s", a.Active, a.Health)})
		}
	}
	if sqlite && backupsOn() {
		ts = append(ts, target{"SQLite backup (litestream)", "litestream", ""})
	}
	return ts
}

// watchApps checks every app once a minute and alerts when one breaks and when it is back.
func watchApps() {
	if cfg.AlertURL == "" {
		return
	}
	restarts, down := map[string]int{}, map[string]bool{}
	for range time.Tick(time.Minute) {
		for _, t := range watchTargets() {
			msg := problem(t, restarts)
			if msg != "" && !down[t.name] {
				time.Sleep(10 * time.Second) // one slow answer is not an outage, a crash is reported either way
				if again := problem(t, restarts); msg != crashed {
					msg = again
				}
				if !slices.Contains(watchTargets(), t) {
					continue // a deploy replaced it meanwhile
				}
			}
			report(down, t.name, msg)
		}
	}
}

const crashed = "crashed and was restarted"

// problem says what is wrong with t, "" if nothing. restarts holds each unit's restart count from the last call.
func problem(t target, restarts map[string]int) string {
	out, _ := exec.Command("systemctl", "show", "-p", "ActiveState", "-p", "NRestarts", t.unit).Output()
	props := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		k, v, _ := strings.Cut(line, "=")
		props[k] = v
	}
	n, _ := strconv.Atoi(props["NRestarts"])
	last, seen := restarts[t.unit]
	restarts[t.unit] = n
	switch {
	case seen && n > last:
		return crashed
	case props["ActiveState"] != "active":
		return "is not running (" + props["ActiveState"] + ")"
	case t.url != "" && !answers(t.url, 5*time.Second):
		return "does not pass its health check"
	}
	return ""
}

// report alerts only on changes. A failed alert changes nothing, so the next check tries again.
func report(down map[string]bool, name, msg string) {
	if down[name] == (msg != "") {
		return
	}
	text := name + " " + msg
	if msg == "" {
		text = name + " is running again"
	}
	if err := alert(text); err != nil {
		log.Print(err)
		return
	}
	down[name] = msg != ""
}

func answers(url string, timeout time.Duration) bool {
	client := http.Client{Timeout: timeout}
	resp, err := client.Get(url)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode < 400
}

func memoryLimitsWork() bool {
	return slices.Contains(strings.Fields(readFile(filepath.Join("/sys/fs/cgroup", "cgroup.controllers"))), "memory")
}
