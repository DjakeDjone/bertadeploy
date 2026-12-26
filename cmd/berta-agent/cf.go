package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"time"
)

// Cloudflare setup: the tunnel sends every hostname to Caddy on :80 (one catch-all ingress rule),
// so adding a domain only needs a proxied CNAME <host> -> <tunnel-id>.cfargotunnel.com.

var cfAPI = "https://api.cloudflare.com/client/v4"

var cfClient = http.Client{Timeout: 20 * time.Second}

func cfOn() bool { return cfg.CFToken != "" && cfg.CFAccount != "" && cfg.CFTunnel != "" }

func cf(method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, cfAPI+path, r)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.CFToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := cfClient.Do(req)
	if err != nil {
		return fmt.Errorf("cloudflare: %w", err)
	}
	defer resp.Body.Close()
	var env struct {
		Success bool
		Errors  []struct{ Message string }
		Result  json.RawMessage
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return fmt.Errorf("cloudflare: %s: %w", resp.Status, err)
	}
	if !env.Success {
		var msgs []string
		for _, e := range env.Errors {
			msgs = append(msgs, e.Message)
		}
		return fmt.Errorf("cloudflare: %s %s: %s", method, strings.SplitN(path, "?", 2)[0], strings.Join(msgs, "; "))
	}
	if out != nil {
		return json.Unmarshal(env.Result, out)
	}
	return nil
}

type zone struct{ ID, Name string }

func zones() ([]zone, error) {
	var zs []zone
	// shortcut: reads only the first 50 zones (Cloudflare's page max); page through result_info if a token ever sees more.
	return zs, cf("GET", "/zones?per_page=50", nil, &zs)
}

// zoneFor picks the zone a hostname belongs to and checks Cloudflare's free certificate covers it.
func zoneFor(host string) (zone, error) {
	zs, err := zones()
	if err != nil {
		return zone{}, err
	}
	var best zone
	var names []string
	for _, z := range zs {
		names = append(names, z.Name)
		if (host == z.Name || strings.HasSuffix(host, "."+z.Name)) && len(z.Name) > len(best.Name) {
			best = z
		}
	}
	if best.ID == "" {
		return best, fmt.Errorf("%s is not in a Cloudflare zone this token manages (%s)", host, strings.Join(names, ", "))
	}
	if sub := strings.TrimSuffix(host, "."+best.Name); host != best.Name && strings.Contains(sub, ".") {
		return best, fmt.Errorf("%s is two levels below %s; Cloudflare's free certificate only covers one (use %s.%s)",
			host, best.Name, strings.ReplaceAll(sub, ".", "-"), best.Name)
	}
	return best, nil
}

type dnsRecord struct {
	ID      string `json:"id,omitempty"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	Proxied bool   `json:"proxied"`
	Comment string `json:"comment,omitempty"`
}

func tunnelHost() string { return cfg.CFTunnel + ".cfargotunnel.com" }

func records(z zone, host string) ([]dnsRecord, error) {
	var rs []dnsRecord
	return rs, cf("GET", "/zones/"+z.ID+"/dns_records?name="+url.QueryEscape(host), nil, &rs)
}

// ensureDNS points host at the tunnel. It never overwrites a record that points elsewhere.
func ensureDNS(host string) error {
	if !cfOn() {
		return nil
	}
	z, err := zoneFor(host)
	if err != nil {
		return err
	}
	rs, err := records(z, host)
	if err != nil {
		return err
	}
	for _, r := range rs {
		if r.Type == "CNAME" && r.Content == tunnelHost() {
			return nil
		}
	}
	// Only web records conflict; MX/TXT (mail, verification) stay next to the CNAME.
	for _, r := range rs {
		if r.Type == "A" || r.Type == "AAAA" || r.Type == "CNAME" {
			return fmt.Errorf("%s already has a %s record (%s); delete it in Cloudflare first", host, r.Type, r.Content)
		}
	}
	return cf("POST", "/zones/"+z.ID+"/dns_records", dnsRecord{Type: "CNAME", Name: host, Content: tunnelHost(), Proxied: true, Comment: "BertaDeploy"}, nil)
}

// deleteDNS removes host's record, but only one BertaDeploy created that points at our tunnel.
func deleteDNS(host string) {
	if !cfOn() || host == "" {
		return
	}
	z, err := zoneFor(host)
	if err != nil {
		return
	}
	rs, _ := records(z, host)
	for _, r := range rs {
		if r.Type == "CNAME" && r.Content == tunnelHost() && r.Comment == "BertaDeploy" {
			if err := cf("DELETE", "/zones/"+z.ID+"/dns_records/"+r.ID, nil, nil); err != nil {
				log.Print(err)
			}
		}
	}
}

// ensureIngress makes the tunnel's catch-all rule send traffic to Caddy and keeps every other rule.
// It returns the kept hostname rules so setup can show them.
func ensureIngress() ([]string, error) {
	path := "/accounts/" + cfg.CFAccount + "/cfd_tunnel/" + cfg.CFTunnel + "/configurations"
	var res struct {
		Config map[string]any `json:"config"`
	}
	if err := cf("GET", path, nil, &res); err != nil {
		return nil, err
	}
	if res.Config == nil {
		res.Config = map[string]any{}
	}
	ingress, _ := res.Config["ingress"].([]any)
	var kept []string
	var rules []any
	for _, r := range ingress {
		m, _ := r.(map[string]any)
		if h, _ := m["hostname"].(string); h != "" {
			kept = append(kept, fmt.Sprintf("%s -> %v", h, m["service"]))
			rules = append(rules, r)
		}
	}
	catchAll := map[string]any{"service": "http://localhost:80"}
	if len(rules) == len(ingress)-1 {
		if last, _ := ingress[len(ingress)-1].(map[string]any); last["service"] == catchAll["service"] {
			return kept, nil
		}
	}
	res.Config["ingress"] = append(rules, catchAll)
	return kept, cf("PUT", path, map[string]any{"config": res.Config}, nil)
}

// detectTunnel reads the account and tunnel id from the token cloudflared runs with.
func detectTunnel() (account, tunnel string) {
	out, _ := exec.Command("systemctl", "show", "-p", "ExecStart", "--value", "cloudflared").Output()
	f := strings.Fields(string(out))
	for i := 0; i+1 < len(f); i++ {
		if f[i] != "--token" {
			continue
		}
		b, err := base64.StdEncoding.DecodeString(f[i+1])
		if err != nil {
			b, _ = base64.RawStdEncoding.DecodeString(f[i+1])
		}
		var t struct{ A, T string }
		json.Unmarshal(b, &t)
		return t.A, t.T
	}
	return "", ""
}
