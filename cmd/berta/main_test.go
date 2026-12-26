package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseToml(t *testing.T) {
	m, err := parseToml(`
# comment
name     = "shop"
type     = 'node'            # inline comment
build    = "go build -ldflags=\"-s -w\" # not a comment"
health   = /health
`)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"name": "shop", "type": "node", "build": `go build -ldflags="-s -w" # not a comment`, "health": "/health"}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s = %q, want %q", k, m[k], v)
		}
	}
	if _, err := parseToml(`name = "open`); err == nil {
		t.Error("expected error for unclosed string")
	}
}

func TestPackSingleFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "mybin")
	os.WriteFile(p, []byte("bin"), 0o755)
	var buf bytes.Buffer
	if err := pack(&buf, p); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(buf.Bytes(), []byte{0x1f, 0x8b}) {
		t.Fatal("not gzip")
	}
}

func TestPackSymlinkedDirSkipsSecrets(t *testing.T) {
	d := t.TempDir()
	os.MkdirAll(filepath.Join(d, "build", ".git"), 0o755)
	os.WriteFile(filepath.Join(d, "build", "index.html"), []byte("hi"), 0o644)
	os.WriteFile(filepath.Join(d, "build", ".env"), []byte("SECRET=1"), 0o644)
	os.WriteFile(filepath.Join(d, "build", ".git", "config"), []byte("x"), 0o644)
	os.Symlink("build", filepath.Join(d, "dist"))
	var buf bytes.Buffer
	if err := pack(&buf, filepath.Join(d, "dist")); err != nil {
		t.Fatal(err)
	}
	gz, _ := gzip.NewReader(&buf)
	tr := tar.NewReader(gz)
	var names []string
	for h, err := tr.Next(); err == nil; h, err = tr.Next() {
		names = append(names, h.Name)
	}
	if strings.Join(names, ",") != "index.html" {
		t.Fatalf("got %v", names)
	}
}

func TestComplete(t *testing.T) {
	apps := func() []string { return []string{"blog", "shop"} }
	for in, want := range map[string]string{
		"init":         "--ci",
		"init --ci":    "github",
		"token":        "create",
		"token create": "blog shop",
		"logs":         "blog shop",
		"logs shop":    "",
		"env":          "list set unset",
		"rollback":     "blog shop",
	} {
		var got []string
		for _, c := range complete(strings.Fields(in), apps) {
			got = append(got, c.value)
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%q: got %v, want %q", in, got, want)
		}
	}
}

func TestChoosePiped(t *testing.T) {
	stdin := os.Stdin
	defer func() { os.Stdin = stdin }()
	os.Stdin, _ = os.Open(os.DevNull)
	for in, want := range map[string]string{"": "none", "\n": "none", "mysql\nsqlite\n": "sqlite"} {
		if got := choose(bufio.NewReader(strings.NewReader(in)), "Database?", "none", "postgres", "sqlite"); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestWriteTomlDetects(t *testing.T) {
	t.Setenv("BERTA_URL", "http://127.0.0.1:1") // unreachable: arch falls back to arm64
	t.Setenv("BERTA_TOKEN", "x")
	stdin := os.Stdin
	defer func() { os.Stdin = stdin }()
	os.Stdin, _ = os.Open(os.DevNull)
	for file, want := range map[string]string{
		"Cargo.toml": `build    = "cargo zigbuild --release --target aarch64-unknown-linux-musl"` + "\n" + `artifact = "target/aarch64-unknown-linux-musl/release/hello-api"`,
		"build.zig":  `build    = "zig build -Doptimize=ReleaseSafe -Dtarget=aarch64-linux-musl"` + "\n" + `artifact = "zig-out/bin/hello-api"`,
		"deno.json":  `build    = "deno compile -A --target aarch64-unknown-linux-gnu -o dist/app main.ts"`,
	} {
		t.Chdir(t.TempDir())
		os.WriteFile(file, []byte("[package]\nname = \"hello-api\"\n.name = \"hello-api\",\n"), 0o644)
		if err := writeToml(bufio.NewReader(strings.NewReader("\n\n\n"))); err != nil {
			t.Fatal(file, err)
		}
		if b, _ := os.ReadFile("berta.toml"); !strings.Contains(string(b), want) {
			t.Errorf("%s: berta.toml is\n%s\nwant it to contain\n%s", file, b, want)
		}
	}
}
