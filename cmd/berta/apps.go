package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strings"
	"text/tabwriter"
)

type app struct {
	Name, Type, Domain, DB, Status, Current string
	Env                                     []string
	Releases                                []struct{ Name, Note string }
}

func (a app) note(rel string) string {
	for _, r := range a.Releases {
		if r.Name == rel {
			return r.Note
		}
	}
	return ""
}

func serverApps(c creds) ([]app, error) {
	resp, err := request(c, "GET", "/api/apps", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var apps []app
	return apps, json.NewDecoder(resp.Body).Decode(&apps)
}

func findApp(c creds, name string) (app, error) {
	apps, err := serverApps(c)
	if err != nil {
		return app{}, err
	}
	var names []string
	for _, a := range apps {
		if a.Name == name {
			return a, nil
		}
		names = append(names, a.Name)
	}
	return app{}, checkApp(name, names)
}

func statusCmd(args []string) error {
	if len(args) > 1 {
		return fmt.Errorf("usage: berta status [app]")
	}
	c, err := loadCreds()
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	defer w.Flush()
	if len(args) == 0 {
		apps, err := serverApps(c)
		if err != nil {
			return err
		}
		fmt.Fprintln(w, "APP\tSTATUS\tDOMAIN\tRELEASE\tCOMMIT")
		for _, a := range apps {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", a.Name, a.Status, a.Domain, a.Current, a.note(a.Current))
		}
		return nil
	}
	a, err := findApp(c, args[0])
	if err != nil {
		return err
	}
	fmt.Printf("%s (%s) is %s: https://%s\n\n", a.Name, a.Type, a.Status, a.Domain)
	fmt.Fprintln(w, "RELEASE\t\tCOMMIT")
	for _, r := range a.Releases {
		serving := ""
		if r.Name == a.Current {
			serving = "serving"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\n", r.Name, serving, r.Note)
	}
	return nil
}

var relRe = regexp.MustCompile(`^\d{8}-\d{6}$`)

func rollback(args []string) error {
	release := ""
	if n := len(args); n > 0 && relRe.MatchString(args[n-1]) { // app names start with a letter
		release, args = args[n-1], args[:n-1]
	}
	if len(args) > 1 {
		return fmt.Errorf("usage: berta rollback [app] [release]")
	}
	name, err := appArg(args)
	if err != nil {
		return err
	}
	c, err := loadCreds()
	if err != nil {
		return err
	}
	if _, err := findApp(c, name); err != nil {
		return err
	}
	return stream(c, "POST", "/api/apps/"+url.PathEscape(name)+"/rollback?release="+release, nil, "SERVING")
}

func envCmd(args []string) error {
	usage := fmt.Errorf("usage: berta env list|set|unset [--app name] [KEY=value | KEY ...]")
	if len(args) == 0 {
		return usage
	}
	fs := flag.NewFlagSet("env", flag.ExitOnError)
	name := fs.String("app", "", "app to change (default: the one in berta.toml)")
	fs.Parse(args[1:])
	keys := fs.Args()
	if (args[0] == "list") != (len(keys) == 0) {
		return usage
	}
	c, err := loadCreds()
	if err != nil {
		return err
	}
	if *name == "" {
		if *name, err = appArg(nil); err != nil {
			return err
		}
	} else if _, err := findApp(c, *name); err != nil { // a typo must not create an app
		return err
	}
	changes := map[string]*string{}
	switch args[0] {
	case "list":
		a, err := findApp(c, *name)
		for _, k := range a.Env {
			fmt.Println(k)
		}
		return err
	case "set":
		for _, kv := range keys {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				if v, err = readSecret(k); err != nil {
					return err
				}
			}
			changes[k] = &v
		}
	case "unset":
		for _, k := range keys {
			changes[k] = nil
		}
	default:
		return usage
	}
	b, _ := json.Marshal(changes)
	return stream(c, "PATCH", "/api/apps/"+url.PathEscape(*name)+"/env", bytes.NewReader(b), "SAVED")
}

// readSecret reads a value from a hidden prompt, or all of piped input, so it stays out of the shell history.
func readSecret(key string) (string, error) {
	var b []byte
	saved, err := stty("-g") // fails when stdin is not a terminal
	if err == nil {
		fmt.Printf("%s (hidden): ", key)
		quit := make(chan os.Signal, 1)
		signal.Notify(quit, os.Interrupt)
		defer signal.Stop(quit)
		go func() { // Ctrl-C must not leave the terminal without echo
			<-quit
			stty(saved)
			fmt.Println()
			os.Exit(130)
		}()
		stty("-echo")
		var line string
		line, err = bufio.NewReader(os.Stdin).ReadString('\n')
		stty(saved)
		fmt.Println()
		b = []byte(line)
	} else {
		b, err = io.ReadAll(os.Stdin)
	}
	v := strings.TrimRight(string(b), "\r\n")
	if err == nil && v == "" {
		err = fmt.Errorf("no value for %s (to set an empty one: %s=)", key, key)
	}
	return v, err
}

// stream sends a request, prints the server's progress and fails unless the last line starts with success.
func stream(c creds, method, path string, body io.Reader, success string) error {
	resp, err := request(c, method, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	last := ""
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		fmt.Println(sc.Text())
		if sc.Text() != "" {
			last = sc.Text()
		}
	}
	if !strings.HasPrefix(last, success) {
		return fmt.Errorf("failed, see above")
	}
	return nil
}

// gitNote describes the commit being deployed, "" outside a git repo.
func gitNote() string {
	out, err := exec.Command("git", "log", "-1", "--format=%h %s").Output()
	if err != nil {
		return ""
	}
	note := strings.TrimSpace(string(out))
	if dirty, _ := exec.Command("git", "status", "--porcelain").Output(); len(dirty) > 0 {
		hash, subject, _ := strings.Cut(note, " ")
		note = hash + " + uncommitted changes, " + subject
	}
	return note
}
