package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeCF serves the few Cloudflare endpoints BertaDeploy uses and records writes.
func fakeCF(t *testing.T, ingress string, existing map[string]dnsRecord) *[]string {
	var writes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var result any
		switch {
		case r.URL.Path == "/zones":
			result = []zone{{"z1", "example.com"}, {"z2", "other.org"}}
		case strings.HasSuffix(r.URL.Path, "/dns_records") && r.Method == "GET":
			rs := []dnsRecord{}
			if rec, ok := existing[r.URL.Query().Get("name")]; ok {
				rs = append(rs, rec)
			}
			result = rs
		case strings.HasSuffix(r.URL.Path, "/configurations") && r.Method == "GET":
			result = json.RawMessage(`{"config":{"ingress":` + ingress + `}}`)
		default:
			b, _ := io.ReadAll(r.Body)
			writes = append(writes, r.Method+" "+r.URL.Path+" "+string(b))
		}
		json.NewEncoder(w).Encode(map[string]any{"success": true, "result": result})
	}))
	t.Cleanup(srv.Close)
	cfAPI = srv.URL
	cfg = Config{CFToken: "t", CFAccount: "acc", CFTunnel: "tun"}
	return &writes
}

func TestEnsureDNS(t *testing.T) {
	writes := fakeCF(t, `[]`, map[string]dnsRecord{
		"taken.example.com": {Type: "A", Content: "1.2.3.4"},
		"ok.example.com":    {Type: "CNAME", Content: "tun.cfargotunnel.com"},
		"other.org":         {Type: "MX", Content: "fwd1.mail.example"},
	})
	if err := ensureDNS("shop.example.com"); err != nil {
		t.Fatal(err)
	}
	if err := ensureDNS("other.org"); err != nil { // apex next to an MX record
		t.Fatal(err)
	}
	if err := ensureDNS("ok.example.com"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"taken.example.com", "a.b.example.com", "shop.unknown.net"} {
		if err := ensureDNS(bad); err == nil {
			t.Errorf("%s: expected error", bad)
		}
	}
	if len(*writes) != 2 || !strings.Contains((*writes)[0], `"name":"shop.example.com"`) || !strings.Contains((*writes)[0], `"proxied":true`) {
		t.Fatalf("writes: %v", *writes)
	}
}

func TestEnsureIngressKeepsRoutes(t *testing.T) {
	writes := fakeCF(t, `[{"hostname":"api.example.com","service":"http://localhost:8080"},{"service":"http_status:404"}]`, nil)
	kept, err := ensureIngress()
	if err != nil || len(kept) != 1 {
		t.Fatal(kept, err)
	}
	want := `{"config":{"ingress":[{"hostname":"api.example.com","service":"http://localhost:8080"},{"service":"http://localhost:80"}]}}`
	if len(*writes) != 1 || !strings.HasSuffix((*writes)[0], want) {
		t.Fatalf("writes: %v", *writes)
	}
	// already correct: no write
	writes = fakeCF(t, `[{"service":"http://localhost:80"}]`, nil)
	if _, err := ensureIngress(); err != nil || len(*writes) != 0 {
		t.Fatal(err, *writes)
	}
}
