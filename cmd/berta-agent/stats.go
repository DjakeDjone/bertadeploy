package main

import (
	"bufio"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const statsMinutes = 60

// usage is what one app used in one minute.
type usage struct {
	CPU          float64 // seconds
	Reqs, Errs   float64 // Errs: 5xx answers
	Wait, Waited float64 // seconds until the first byte, and the number of responses that covers
}

// samples holds one map (app -> usage) per minute, newest last. Guarded by mu.
// shortcut: in memory only, so an agent restart clears it; store it when history over days is wanted.
var samples []map[string]usage

func sampleStats() {
	prev := map[string]float64{}
	collect(prev) // baseline: the counters were running before the agent started
	for range time.Tick(time.Minute) {
		s := collect(prev)
		mu.Lock()
		samples = append(samples, s)
		if len(samples) > statsMinutes {
			samples = samples[1:]
		}
		mu.Unlock()
	}
}

// collect returns each app's usage since the last call; prev keeps the raw counters between calls.
func collect(prev map[string]float64) map[string]usage {
	out, byHost, units := map[string]usage{}, map[string]string{}, map[string]string{}
	mu.Lock()
	for n, a := range st.Apps {
		for _, h := range hosts(a) {
			byHost[h] = n
		}
		if a.Active != 0 {
			units[n] = unitName(a, a.Active)
		}
	}
	mu.Unlock()
	for n, unit := range units {
		var usec float64
		if _, err := fmt.Sscanf(cgroup(unit, "cpu.stat"), "usage_usec %g", &usec); err == nil {
			out[n] = usage{CPU: delta(prev, unit, usec) / 1e6}
		}
	}
	resp, err := caddyAdmin.Get("http://127.0.0.1:2019/metrics")
	if err != nil {
		log.Printf("caddy metrics: %v", err)
		return out
	}
	defer resp.Body.Close()
	addRequests(resp.Body, byHost, prev, out)
	return out
}

// Prometheus text format; labels are sorted by name.
var seriesRe = regexp.MustCompile(`^(caddy_http_(request|response)_duration_seconds_(sum|count)\{code="(\d+)".*,host="([^"]+)".*\}) (\S+)$`)

func addRequests(metrics io.Reader, byHost map[string]string, prev map[string]float64, out map[string]usage) {
	sc := bufio.NewScanner(metrics)
	for sc.Scan() {
		m := seriesRe.FindStringSubmatch(sc.Text())
		if m == nil || byHost[m[5]] == "" {
			continue
		}
		v, err := strconv.ParseFloat(m[6], 64)
		if err != nil {
			continue
		}
		d := delta(prev, m[1], v)
		u := out[byHost[m[5]]]
		switch m[2] + " " + m[3] {
		case "request count":
			u.Reqs += d
			if m[4][0] == '5' {
				u.Errs += d
			}
		case "response sum": // time to first byte, so streams and websockets don't distort it
			u.Wait += d
		case "response count":
			u.Waited += d
		}
		out[byHost[m[5]]] = u
	}
}

// delta returns how much a counter grew. Counters restart at 0 with the app, and Caddy's with every config load.
func delta(prev map[string]float64, key string, cur float64) float64 {
	d := cur - prev[key]
	prev[key] = cur
	if d < 0 {
		return cur
	}
	return d
}

type appStats struct {
	CPU        float64 // average, percent of one core
	Reqs, Errs float64
	Millis     float64 // average time to first byte
}

// recentStats sums the samples per app and returns how many minutes they cover.
func recentStats() (map[string]appStats, int) {
	mu.Lock()
	defer mu.Unlock()
	sum := map[string]usage{}
	for _, s := range samples {
		for n, u := range s {
			t := sum[n]
			sum[n] = usage{t.CPU + u.CPU, t.Reqs + u.Reqs, t.Errs + u.Errs, t.Wait + u.Wait, t.Waited + u.Waited}
		}
	}
	out := map[string]appStats{}
	for n, u := range sum {
		out[n] = appStats{CPU: 100 * u.CPU / float64(60*len(samples)), Reqs: u.Reqs, Errs: u.Errs, Millis: 1000 * u.Wait / max(u.Waited, 1)}
	}
	return out, len(samples)
}

// cgroup reads a cgroup file of a running unit, "" if it isn't running.
func cgroup(unit, file string) string {
	m, _ := filepath.Glob("/sys/fs/cgroup/system.slice/*/" + unit + ".service/" + file)
	if len(m) == 0 {
		return ""
	}
	return readFile(m[0])
}

// memoryMB adds up a unit's processes. Raspberry Pi OS boots with the memory cgroup off, so systemd can't tell.
func memoryMB(unit string) float64 {
	var sum float64
	for _, pid := range strings.Fields(cgroup(unit, "cgroup.procs")) {
		sum += kb(readFile("/proc/"+pid+"/smaps_rollup"), "Pss")
	}
	return sum / 1024
}

type systemStats struct{ Load, Memory, Disk, Temp string }

func system() systemStats {
	var s systemStats
	if f := strings.Fields(readFile("/proc/loadavg")); len(f) > 2 {
		s.Load = fmt.Sprintf("%s (%d cores)", strings.Join(f[:3], " "), runtime.NumCPU())
	}
	mem := readFile("/proc/meminfo")
	total := kb(mem, "MemTotal")
	s.Memory = fmt.Sprintf("%.1f of %.1f GB used", (total-kb(mem, "MemAvailable"))/(1<<20), total/(1<<20))
	var fs syscall.Statfs_t
	if syscall.Statfs(appsDir, &fs) == nil {
		gb := float64(fs.Bsize) / (1 << 30)
		s.Disk = fmt.Sprintf("%.0f of %.0f GB free", float64(fs.Bavail)*gb, float64(fs.Blocks)*gb)
	}
	if t, err := strconv.ParseFloat(strings.TrimSpace(readFile("/sys/class/thermal/thermal_zone0/temp")), 64); err == nil {
		s.Temp = fmt.Sprintf("%.0f °C", t/1000)
	}
	return s
}

func readFile(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

// kb finds "key:   123 kB" in a /proc file.
func kb(text, key string) (n float64) {
	_, rest, _ := strings.Cut(text, key+":")
	fmt.Sscan(rest, &n)
	return n
}
