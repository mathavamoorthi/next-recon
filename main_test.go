package main

import (
	"net/url"
	"testing"
)

func TestDiscoverRouteHints(t *testing.T) {
	source := `
		e.replace("/dashboard/")
		<a href="/overview?tab=team">
		router.push('/scoring')
		e.replace("/token", "/devicecode")
	`

	got := discoverRouteHints(source)
	want := []string{"/dashboard", "/overview", "/scoring"}
	if len(got) != len(want) {
		t.Fatalf("discoverRouteHints() = %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("discoverRouteHints()[%d] = %q, want %q (all: %#v)", i, got[i], want[i], got)
		}
	}
}

func TestAnalyzeResolvesTemplateAPIPaths(t *testing.T) {
	base, err := url.Parse("https://warpspeed.aivar.app")
	if err != nil {
		t.Fatal(err)
	}
	bodies := map[string]string{
		"base.js":      `const API_BASE = "https://qmrrjn2v6g.execute-api.us-east-1.amazonaws.com";`,
		"dashboard.js": "fetch(`${API_BASE}/project-stats`); fetch(`${API_BASE}/scoring/adjustments?email=${C}`);",
	}
	findings := analyzeAll(bodies, base, false, newStreamer(false))

	want := map[string]bool{
		"https://qmrrjn2v6g.execute-api.us-east-1.amazonaws.com":                                false,
		"https://qmrrjn2v6g.execute-api.us-east-1.amazonaws.com/project-stats":                  false,
		"https://qmrrjn2v6g.execute-api.us-east-1.amazonaws.com/scoring/adjustments?email=${C}": false,
	}
	for _, f := range findings {
		if _, ok := want[f.Endpoint]; ok {
			want[f.Endpoint] = true
			if f.Kind != "api" {
				t.Errorf("finding %q kind = %q, want api", f.Endpoint, f.Kind)
			}
		}
	}
	for endpoint, seen := range want {
		if !seen {
			t.Errorf("missing endpoint %q; findings = %#v", endpoint, findings)
		}
	}
}

func TestAnalyzeKeepsTemplatePathWithoutKnownBase(t *testing.T) {
	base, err := url.Parse("https://example.test")
	if err != nil {
		t.Fatal(err)
	}
	findings := analyze("dashboard.js", "fetch(`${API_BASE}/project-stats`)", base, false, nil, newStreamer(false))
	for _, f := range findings {
		if f.Endpoint == "/project-stats" && f.Kind == "api" {
			return
		}
	}
	t.Fatalf("missing unresolved template endpoint; findings = %#v", findings)
}
