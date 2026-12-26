package main

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

type candidate struct{ value, help string }

// commands drives both the help text and tab completion.
var commands = []struct{ name, args, help string }{
	{"deploy", "[--no-build]", "build, upload and switch traffic (same as plain berta)"},
	{"init", "[--ci github]", "write berta.toml (--ci: also a GitHub workflow, a token and the repo secrets)"},
	{"status", "[app]", "list your apps, or one app's releases"},
	{"logs", "[--last N] [app]", "follow an app's live logs (--last: print N lines and exit)"},
	{"rollback", "[app] [release]", "serve the previous release again, or the one you name"},
	{"env", "list|set|unset [--app name] ...", "change environment variables: set KEY=value, or set KEY to type it hidden"},
	{"token", "create [app]", "create a token that can deploy only this app"},
	{"login", "<url> <admin-token>", "save the agent URL and token"},
	{"completion", "fish|bash|zsh", "print the tab completion script for your shell"},
	{"version", "", "print the version"},
	{"help", "", "show this help"},
}

func usage() string {
	var b strings.Builder
	b.WriteString("usage: berta [command]\n\n")
	for _, c := range commands {
		fmt.Fprintf(&b, "  %-38s %s\n", c.name+" "+c.args, c.help)
	}
	b.WriteString("\n[app] defaults to the name in berta.toml.")
	return b.String()
}

// complete returns what can follow the words already typed after "berta". The shell filters by prefix.
func complete(words []string, apps func() []string) []candidate {
	var out []candidate
	switch strings.Join(words, " ") {
	case "":
		for _, c := range commands {
			out = append(out, candidate{c.name, c.help})
		}
		out = append(out, candidate{"--no-build", "deploy without running the build command"})
	case "deploy":
		out = []candidate{{"--no-build", "skip the build command"}}
	case "init":
		out = []candidate{{"--ci", "also write a CI workflow"}}
	case "init --ci":
		out = []candidate{{"github", "GitHub Actions"}}
	case "token":
		out = []candidate{{"create", "create a deploy token"}}
	case "completion":
		out = []candidate{{"fish", ""}, {"bash", ""}, {"zsh", ""}}
	case "env":
		out = []candidate{{"list", "show the names"}, {"set", "KEY=value, or KEY to type or pipe the value"}, {"unset", "KEY"}}
	case "logs", "status", "rollback", "token create", "env list --app", "env set --app", "env unset --app":
		for _, a := range apps() {
			out = append(out, candidate{a, "app"})
		}
	}
	return out
}

func printCompletions(words []string) {
	http.DefaultClient.Timeout = time.Second // Tab must not hang when the server is unreachable
	for _, c := range complete(words, func() []string {
		c, err := loadCreds()
		if err != nil {
			return nil
		}
		i, _ := serverInfo(c)
		return i.Apps
	}) {
		fmt.Printf("%s\t%s\n", c.value, c.help)
	}
}

var completionScripts = map[string]string{
	"fish": `# install: berta completion fish > ~/.config/fish/completions/berta.fish
complete -c berta -f -a '(berta __complete (commandline -opc)[2..])'
`,
	"bash": `# install: add this line to ~/.bashrc:  source <(berta completion bash)
_berta() {
  local IFS=$'\n'
  COMPREPLY=($(compgen -W "$(berta __complete "${COMP_WORDS[@]:1:COMP_CWORD-1}" 2>/dev/null | cut -f1)" -- "${COMP_WORDS[COMP_CWORD]}"))
}
complete -F _berta berta
`,
	"zsh": `# install: add this line to ~/.zshrc, after compinit:  source <(berta completion zsh)
_berta() {
  local -a c
  c=("${(@f)$(berta __complete "${(@)words[2,CURRENT-1]}" 2>/dev/null | sed 's/:/\\:/g')}")
  c=("${c[@]/$'\t'/:}")  # BSD sed (macOS) has no \t
  [[ -n $c ]] && _describe berta c
}
compdef _berta berta
`,
}

func completion(args []string) error {
	if len(args) != 1 || completionScripts[args[0]] == "" {
		return fmt.Errorf("usage: berta completion fish|bash|zsh")
	}
	fmt.Print(completionScripts[args[0]])
	return nil
}

// appArg is the app named on the command line, or the one in berta.toml.
func appArg(args []string) (string, error) {
	if len(args) > 0 {
		return args[0], nil
	}
	cfg, err := readConfig()
	if err != nil {
		return "", fmt.Errorf("name an app, or run this in a project folder: %w", err)
	}
	return cfg["name"], nil
}

func checkApp(app string, apps []string) error {
	if slices.Contains(apps, app) {
		return nil
	}
	if len(apps) == 0 {
		return fmt.Errorf("no app %q on the server (nothing is deployed yet)", app)
	}
	return fmt.Errorf("no app %q on the server (apps: %s)", app, strings.Join(apps, ", "))
}
