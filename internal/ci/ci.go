// Package ci renders the GitHub Actions deploy workflow shared by the CLI and the web UI.
package ci

import "fmt"

// GitHub returns a deploy.yml that works for any berta project: each toolchain step runs only
// when its marker file exists, and `berta` runs the build from berta.toml.
func GitHub(repo string, tags bool) string {
	if repo == "" {
		repo = "OWNER/bertadeploy" // shortcut: dev builds don't know the release repo; edit both mentions in the file
	}
	trigger := "  push:\n    branches: [main]"
	if tags {
		trigger = "  push:\n    tags: ['v*']"
	}
	return fmt.Sprintf(`name: deploy
on:
%s
  workflow_dispatch:
jobs:
  deploy:
    runs-on: ubuntu-latest
    concurrency: deploy
    steps:
      - uses: actions/checkout@v4
      - if: hashFiles('go.mod') != ''
        uses: actions/setup-go@v5
        with:
          go-version-file: go.mod
      - if: hashFiles('Cargo.toml', 'build.zig') != ''
        uses: mlugg/setup-zig@v2
      - if: hashFiles('Cargo.toml') != ''
        uses: taiki-e/install-action@v2
        with:
          tool: cargo-zigbuild
      - if: hashFiles('Cargo.toml') != ''
        run: rustup target add aarch64-unknown-linux-musl x86_64-unknown-linux-musl
      - if: hashFiles('deno.json', 'deno.jsonc') != ''
        uses: denoland/setup-deno@v2
      - if: hashFiles('bun.lock', 'bun.lockb') != ''
        uses: oven-sh/setup-bun@v2
      - if: hashFiles('package.json') != ''
        uses: actions/setup-node@v4
        with:
          node-version: 22
      # pnpm/action-setup fails when package.json has no packageManager field
      - if: hashFiles('pnpm-lock.yaml') != ''
        run: npm install -g pnpm
      - if: hashFiles('bun.lock', 'bun.lockb') != ''
        run: bun install --frozen-lockfile
      - if: hashFiles('pnpm-lock.yaml') != ''
        run: pnpm install --frozen-lockfile
      - if: hashFiles('yarn.lock') != ''
        run: yarn install --frozen-lockfile
      - if: hashFiles('package-lock.json') != ''
        run: npm ci
      - run: curl -fsSL https://github.com/%s/releases/latest/download/install.sh | BERTA_REPO=%s BIN_DIR=$HOME/.local/bin sh -s berta
      - run: $HOME/.local/bin/berta
        env:
          BERTA_URL: ${{ secrets.BERTA_URL }}
          BERTA_TOKEN: ${{ secrets.BERTA_TOKEN }}
`, trigger, repo, repo)
}
