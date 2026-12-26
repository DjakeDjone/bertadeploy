package main

import (
	"strings"
	"testing"
)

func TestAddRequests(t *testing.T) {
	byHost := map[string]string{"a.test": "a", "www.a.test": "a"}
	prev := map[string]float64{}
	add := func(metrics string) usage {
		out := map[string]usage{"a": {CPU: 1}}
		addRequests(strings.NewReader(metrics), byHost, prev, out)
		if len(out) != 1 {
			t.Fatalf("unknown host counted: %v", out)
		}
		return out["a"]
	}
	const first = `# TYPE caddy_http_request_duration_seconds histogram
caddy_http_request_duration_seconds_bucket{code="200",handler="reverse_proxy",host="a.test",method="GET",server="main",le="0.005"} 9
caddy_http_request_duration_seconds_sum{code="200",handler="reverse_proxy",host="a.test",method="GET",server="main"} 99
caddy_http_request_duration_seconds_count{code="200",handler="reverse_proxy",host="a.test",method="GET",server="main"} 10
caddy_http_request_duration_seconds_count{code="502",handler="reverse_proxy",host="www.a.test",method="GET",server="main"} 2
caddy_http_request_duration_seconds_count{code="404",handler="static_response",host="_other",method="GET",server="main"} 7
caddy_http_response_duration_seconds_sum{code="200",handler="reverse_proxy",host="a.test",method="GET",server="main"} 0.5
caddy_http_response_duration_seconds_count{code="200",handler="reverse_proxy",host="a.test",method="GET",server="main"} 10
`
	if got, want := add(first), (usage{1, 12, 2, 0.5, 10}); got != want {
		t.Errorf("first: got %v, want %v", got, want)
	}
	if got, want := add(first), (usage{CPU: 1}); got != want {
		t.Errorf("no new requests: got %v, want %v", got, want)
	}
	// a deploy reloads Caddy, which restarts its counters
	reset := `caddy_http_request_duration_seconds_count{code="200",handler="reverse_proxy",host="a.test",method="GET",server="main"} 3`
	if got, want := add(reset), (usage{CPU: 1, Reqs: 3}); got != want {
		t.Errorf("after reset: got %v, want %v", got, want)
	}
}
