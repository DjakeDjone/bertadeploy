package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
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
