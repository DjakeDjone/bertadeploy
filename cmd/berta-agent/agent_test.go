package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type entry struct{ name, link, body string }

func tgz(entries ...entry) *bytes.Buffer {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.body)), Typeflag: tar.TypeReg}
		if e.link != "" {
			h.Typeflag, h.Linkname, h.Size = tar.TypeSymlink, e.link, 0
		}
		tw.WriteHeader(h)
		tw.Write([]byte(e.body))
	}
	tw.Close()
	gz.Close()
	return &buf
}

func TestUntar(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rel")
	err := untar(tgz(entry{name: "server/index.mjs", body: "ok"}, entry{name: "node_modules/a", link: "../server"}), dir)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "node_modules/a/index.mjs")); string(b) != "ok" {
		t.Fatalf("got %q", b)
	}
}

func TestUntarRejectsEscapes(t *testing.T) {
	for _, e := range []entry{
		{name: "../evil", body: "x"},
		{name: "/etc/evil", body: "x"},
		{name: "a", link: "/etc"},
		{name: "a", link: "../../etc"},
	} {
		if err := untar(tgz(e), filepath.Join(t.TempDir(), "rel")); err == nil {
			t.Errorf("%+v: expected error", e)
		}
	}
	// a symlink placed through a symlinked parent must not point outside (l/l/l is the root itself)
	dir0 := filepath.Join(t.TempDir(), "rel")
	if err := untar(tgz(entry{name: "l", link: "."}, entry{name: "l/l/l/x", link: "../../.."}), dir0); err == nil {
		t.Error("expected error for symlink through a symlinked parent")
	}
	// a symlink to "." chained through itself must not let a later write escape
	dir := filepath.Join(t.TempDir(), "rel")
	err := untar(tgz(entry{name: "l", link: "."}, entry{name: "l/l/x", link: "../.."}, entry{name: "l/l/x/pwned", body: "x"}), dir)
	if err == nil {
		t.Error("expected error for chained symlink escape")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(filepath.Dir(dir)), "pwned")); err == nil {
		t.Error("file written outside release dir")
	}
}

func TestEnvTextRoundTrip(t *testing.T) {
	for in, want := range map[string]string{
		`"abc"`: "abc", `'a b'`: "a b", ` x `: "x", `"a\nb"`: "a\nb", `"C:\d"`: `C:\d`, `a"b"`: `a"b"`, `"`: `"`, ``: ``,
	} {
		if got := envValue(in); got != want {
			t.Errorf("envValue(%s) = %q, want %q", in, got, want)
		}
	}
	for _, v := range []string{"plain", `"quoted"`, "'x'", " spaces ", "-----BEGIN\nü\r\n-----END", `back\slash`, "", `"`} {
		_, line, _ := strings.Cut(strings.TrimSuffix(envText(map[string]string{"K": v}), "\n"), "=")
		if got := envValue(line); got != v || strings.Contains(line, "\n") {
			t.Errorf("%q came back as %q", v, got)
		}
	}
}

func TestPickSnapshot(t *testing.T) {
	list := []byte(`[{"id":"b","time":"2026-12-21T03:10:00Z"},{"id":"c","time":"2026-12-22T03:10:00Z"},{"id":"a","time":"2026-12-20T03:10:00Z"}]`)
	day := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	for want, until := range map[string]time.Time{"c": {}, "b": day, "": day.AddDate(0, 0, -5)} {
		if got, err := pickSnapshot(list, until); got != want || err != nil {
			t.Errorf("until %v: got %q, %v, want %q", until, got, err, want)
		}
	}
}

func TestReportAlertsOnChangesOnly(t *testing.T) {
	var got []string
	status := 500
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status == 200 {
			b, _ := io.ReadAll(r.Body)
			got = append(got, string(b))
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	cfg.AlertURL = srv.URL
	defer func() { cfg.AlertURL = "" }()
	down := map[string]bool{}
	report(down, "shop", "broke") // the alert fails, so the next check must send it
	status = 200
	for _, msg := range []string{"", "broke", "broke", "", ""} {
		report(down, "shop", msg)
	}
	if want := "BertaDeploy: shop broke|BertaDeploy: shop is running again"; strings.Join(got, "|") != want {
		t.Errorf("got %q", got)
	}
}

func TestPagesRender(t *testing.T) {
	old := st
	defer func() { st = old }()
	const rel = "20261224-204712"
	st = State{Apps: map[string]*App{
		"shop": {Name: "shop", Type: "node", Domain: "shop.test", Aliases: []string{"www.shop.test"}, DB: "postgres", Active: 31000, Current: rel,
			Notes: map[string]string{rel: "fix <cart>"}, Env: map[string]string{"KEY": "stored"}, Tokens: []Token{{ID: "ab12"}}},
		"new": {Name: "new"}, // has a token or variables, but was never deployed
	}}
	page := func(name string, f flash) string {
		w := httptest.NewRecorder()
		if name == "" {
			indexPage(w, f)
		} else {
			r := httptest.NewRequest("GET", "/apps/"+name, nil)
			r.SetPathValue("name", name)
			appPage(w, r, f)
		}
		return w.Body.String()
	}
	for _, c := range []struct {
		app  string
		f    flash
		want string
	}{
		{"", flash{OK: "Backup started."}, "Backup started."},
		{"", flash{}, "fix &lt;cart&gt;"},
		{"new", flash{}, "not deployed"},
		{"shop", flash{}, "KEY=stored"},
		{"shop", flash{Err: "nope", Env: "KEY=typed"}, "KEY=typed"},
		{"shop", flash{Token: "dt_x"}, "dt_x"},
	} {
		// render only logs template errors, which cut the page off before its end
		if got := page(c.app, c.f); !strings.Contains(got, c.want) || !strings.HasSuffix(got, "</html>") {
			t.Errorf("app %q, %+v: page lacks %q or is cut off:\n%s", c.app, c.f, c.want, got)
		}
	}
}
