package kubeapi

import (
	"net/http"
	"net/url"
	"path"
	"strings"
	"testing"
)

const (
	oneServer     = "https://api.example"
	severalServer = "https://api.example/clusters/{cluster}"
)

func mustNew(t testing.TB, cfg Config) *API {
	t.Helper()
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// What each configuration makes of a request: the examples of docs/clusters.md.
func TestReadsAPath(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg                  Config
		raw                  string
		cluster, server, res string
	}{
		"one cluster": {Config{Server: oneServer}, "/k8s/api/v1/pods", "", oneServer, "/api/v1/pods"},
		"one cluster, at a path of its host": {Config{Server: oneServer + "/clusters/a"}, "/k8s/api/v1/pods",
			"", oneServer + "/clusters/a", "/api/v1/pods"},
		"at a path of your own": {Config{Path: "/data", Server: oneServer}, "/data/api/v1/pods", "", oneServer, "/api/v1/pods"},
		"at a deeper path":      {Config{Path: "/my/data", Server: oneServer}, "/my/data/version", "", oneServer, "/version"},
		"several": {Config{Server: severalServer}, "/k8s/clusters/team-a/api/v1/pods",
			"team-a", "https://api.example/clusters/team-a", "/api/v1/pods"},
		"several, a name with dots": {Config{Server: severalServer}, "/k8s/clusters/a.b-1/apis",
			"a.b-1", "https://api.example/clusters/a.b-1", "/apis"},
		"several, at a path of your own": {Config{Path: "/workspaces/{cluster}/data", Server: severalServer, NamePattern: "team-[a-z0-9-]+"},
			"/workspaces/team-a/data/api/v1/pods", "team-a", "https://api.example/clusters/team-a", "/api/v1/pods"},
		"the name in the middle of the server's path": {Config{Server: "https://api.example/c/{cluster}/proxy"}, "/k8s/clusters/x/api",
			"x", "https://api.example/c/x/proxy", "/api"},
		"the longest name": {Config{Server: severalServer}, "/k8s/clusters/" + strings.Repeat("a", 253) + "/api",
			strings.Repeat("a", 253), "https://api.example/clusters/" + strings.Repeat("a", 253), "/api"},
	} {
		t.Run(name, func(t *testing.T) {
			a := mustNew(t, tc.cfg)
			c, rest, refused := a.Read(tc.raw)
			if refused != nil {
				t.Fatalf("Read(%q) refused: %v", tc.raw, refused)
			}
			if c.Name != tc.cluster || c.Server.String() != tc.server || rest != tc.res {
				t.Errorf("Read(%q) = %q at %q, %q; want %q at %q, %q", tc.raw, c.Name, c.Server.String(), rest, tc.cluster, tc.server, tc.res)
			}
		})
	}
}

// What is not a path of the API, or names no cluster that is served, is krm-foyer's 404,
// and what is not canonical its 400.
func TestRefusesAPath(t *testing.T) {
	several := Config{Server: severalServer}
	own := Config{Path: "/workspaces/{cluster}/data", Server: severalServer, NamePattern: "team-[a-z0-9-]+"}
	for _, tc := range []struct {
		cfg    Config
		raw    string
		status int
	}{
		{several, "/k8s/api/v1/pods", 404}, // the path with one cluster
		{several, "/k8s", 404},
		{several, "/k8s/clusters", 404},
		{several, "/k8s/clusters/team-a", 404},
		{several, "/k8s/clusters/team-a/", 400},
		{several, "/k8s/clusters//api", 400}, // an empty name
		{several, "/k8s/clusters/*/api", 404},
		{several, "/k8s/clusters/root:team-a/api", 404},
		{several, "/k8s/clusters/Team-A/api", 404},
		{several, "/k8s/clusters/-a/api", 404},
		{several, "/k8s/clusters/a-/api", 404},
		{several, "/k8s/clusters/.a/api", 404},
		{several, "/k8s/clusters/a_b/api", 404},
		{several, "/k8s/clusters/" + strings.Repeat("a", 254) + "/api", 404},
		{several, "/k8s/clusters/../api", 400},
		{several, "/k8s/clusters/./api", 400},
		{several, "/k8s/clusters/%2E%2E/api", 400},
		{several, "/k8s/clusters/%2e%2e/api", 400},
		{several, "/k8s/clusters/%252E%252E/api", 400},
		{several, "/k8s/clusters/team-a%2F../api", 400},
		{several, "/k8s/clusters/team-a%2Fapi/v1", 400},
		{several, "/k8s/clusters/team-a%5C../api", 400},
		{several, "/k8s/clusters/team-a;/api", 404},
		{several, "/k8s/clusters/..;/api", 400},
		{several, "/k8s/clusters/team-a/../team-b/api", 400},
		{several, "/k8s/clusters/../clusters/team-a/api", 400},
		{several, "/k8s/clusters/team%2Da/api", 400}, // an encoding that is not needed
		{several, "/k8s/clusters/team%20a/api", 404},
		{several, "/k8s/clusters/{cluster}/api", 400}, // the template itself
		{several, "/k8s/Clusters/team-a/api", 404},
		{several, "/%6B8s/clusters/team-a/api", 404},
		{several, "/k8s/%63lusters/team-a/api", 404},
		{own, "/workspaces/root/data/api", 404}, // not in the pattern
		{own, "/workspaces/xteam-a/data/api", 404},
		{own, "/workspaces/team-a.b/data/api", 404},
		{own, "/workspaces/team-a/api", 404},
		{own, "/workspaces/team-a/other/api", 404},
		{own, "/workspaces/team-a/%64ata/api", 400},
		{own, "/k8s/clusters/team-a/api", 404},
		{own, "/k8s/api", 404},
		{Config{Path: "/data", Server: oneServer}, "/k8s/api", 404},
		{Config{Path: "/data", Server: oneServer}, "/database/api", 404},
		{Config{Path: "/data", Server: oneServer}, "/data", 404},
	} {
		c, rest, refused := mustNew(t, tc.cfg).Read(tc.raw)
		if refused == nil || refused.Status != tc.status {
			t.Errorf("Read(%q) = %q, %q, %v; want a %d", tc.raw, c.Server.String(), rest, refused, tc.status)
		}
		if refused != nil && c != (Cluster{}) {
			t.Errorf("Read(%q) refused and names %v", tc.raw, c)
		}
	}
}

// A name outside a path, a stream's target or whoami's cluster, is held to the same rule.
func TestNamedOutsideAPath(t *testing.T) {
	a := mustNew(t, Config{Server: severalServer, NamePattern: "team-.*"})
	if c, ok := a.Named("team-a"); !ok || c.Name != "team-a" || c.Server.String() != "https://api.example/clusters/team-a" {
		t.Errorf("Named(team-a) = %v, %v", c, ok)
	}
	for _, name := range []string{
		"", "..", "*", "root", "team-*", "team-a/..", "team-a/../b", "team-:b", "team-%2E", "team-A", "team-a\n", "\nteam-a", "team-a ",
		"team-" + strings.Repeat("a", 249), "team-é", "{cluster}",
	} {
		if c, ok := a.Named(name); ok {
			t.Errorf("Named(%q) = %q", name, c.Server.String())
		}
	}
	one := mustNew(t, Config{Server: oneServer})
	if c, ok := one.Named(""); !ok || c.Name != "" || c.Server.String() != oneServer {
		t.Errorf("one cluster: %v, %v", c, ok)
	}
	if _, ok := one.Named("team-a"); ok {
		t.Error("a deployment with one cluster accepted a name")
	}
}

// What a query names: exactly one cluster with several, and none with one.
func TestFromQuery(t *testing.T) {
	several, one := mustNew(t, Config{Server: severalServer}), mustNew(t, Config{Server: oneServer})
	for _, tc := range []struct {
		api    *API
		query  string
		status int // 0 when it is accepted
	}{
		{several, "cluster=team-a", 0},
		{several, "", 400},
		{several, "cluster=", 400},
		{several, "cluster=team-a&cluster=team-b", 400},
		{several, "cluster=team-a&cluster=team-a", 400},
		{several, "Cluster=team-a", 400},
		{several, "cluster=..", 404},
		{several, "cluster=*", 404},
		{several, "cluster=root:team-a", 404},
		{several, "cluster=team-a%2F..", 404},
		{several, "cluster=%252E%252E", 404},
		{one, "", 0},
		{one, "cluster=team-a", 400},
		{one, "cluster=", 400},
	} {
		q, err := url.ParseQuery(tc.query)
		if err != nil {
			t.Fatal(err)
		}
		c, refused := tc.api.FromQuery(q)
		switch {
		case tc.status == 0 && refused != nil:
			t.Errorf("%q refused: %v", tc.query, refused)
		case tc.status != 0 && (refused == nil || refused.Status != tc.status):
			t.Errorf("%q = %v, %v; want a %d", tc.query, c, refused, tc.status)
		}
	}
}

func TestNewRefuses(t *testing.T) {
	for name, cfg := range map[string]Config{
		"no server":                       {},
		"plain http":                      {Server: "http://api.example"},
		"a server with a query":           {Server: "https://api.example?x={cluster}"},
		"a path with no slash":            {Path: "data", Server: oneServer},
		"the root":                        {Path: "/", Server: oneServer},
		"a trailing slash":                {Path: "/data/", Server: oneServer},
		"an empty segment":                {Path: "/a//b", Server: oneServer},
		"a dot segment":                   {Path: "/a/../b", Server: oneServer},
		"an encoded path":                 {Path: "/a%20b", Server: oneServer},
		"a path that needs encoding":      {Path: "/a b", Server: oneServer},
		"a path with a query":             {Path: "/a?b", Server: oneServer},
		"another placeholder":             {Path: "/a/{name}", Server: oneServer},
		"auth":                            {Path: "/auth", Server: oneServer},
		"under auth":                      {Path: "/auth/k8s", Server: oneServer},
		"stream":                          {Path: "/stream", Server: oneServer},
		"_foyer":                          {Path: "/_foyer/k8s", Server: oneServer},
		"healthz":                         {Path: "/healthz", Server: oneServer},
		"readyz":                          {Path: "/readyz", Server: oneServer},
		"cluster in the path alone":       {Path: "/k8s/{cluster}", Server: oneServer},
		"cluster in the server alone":     {Path: "/k8s", Server: severalServer},
		"cluster first":                   {Path: "/{cluster}/k8s", Server: severalServer},
		"cluster as part of a segment":    {Path: "/k8s/c-{cluster}", Server: severalServer},
		"cluster twice":                   {Path: "/k8s/{cluster}/{cluster}", Server: severalServer},
		"cluster in the host":             {Server: "https://{cluster}.example/clusters"},
		"cluster in the host and path":    {Server: "https://{cluster}.example/clusters/{cluster}"},
		"cluster in the port":             {Server: "https://api.example:{cluster}/"},
		"cluster as the user":             {Server: "https://{cluster}@api.example/clusters/{cluster}"},
		"cluster in the server twice":     {Server: "https://api.example/{cluster}/{cluster}"},
		"part of a segment in the server": {Server: "https://api.example/clusters/c-{cluster}"},
		"cluster in the server's query":   {Server: "https://api.example/clusters/{cluster}?a={cluster}"},
		"cluster encoded in the server":   {Server: "https://api.example/clusters/%7Bcluster%7D"},
		"a trailing slash of the server":  {Server: "https://api.example/clusters/{cluster}/"},
		"a pattern with one cluster":      {Server: oneServer, NamePattern: ".*"},
		"a pattern that does not parse":   {Server: severalServer, NamePattern: "team-("},
		"a pattern that closes a group":   {Server: severalServer, NamePattern: "a)|(b"},
	} {
		if a, err := New(cfg); err == nil {
			t.Errorf("%s: New(%+v) = %q", name, cfg, a.Path())
		}
	}
}

// The pattern must match the whole name, whatever is in it, and can only narrow.
func TestThePatternMatchesTheWholeName(t *testing.T) {
	for pattern, names := range map[string]map[string]bool{
		"team-a|b":     {"team-a": true, "b": true, "team-ab": false, "xb": false, "team-a-b": false},
		"^team-a$|b.*": {"team-a": true, "b1": true, "ab": false},
		"(?m)a$":       {"a": true, "ba": false},
		".*":           {"anything": true, "..": false, "A": false, "a/b": false, "a:b": false},
		"(?i)TEAM":     {"team": true, "TEAM": false},
	} {
		a := mustNew(t, Config{Server: severalServer, NamePattern: pattern})
		for name, want := range names {
			if _, ok := a.Named(name); ok != want {
				t.Errorf("pattern %q: %q is %v, want %v", pattern, name, ok, want)
			}
		}
	}
}

// The start of the path, before a cluster's name, is all krm-foyer's: any spelling of it
// must reach the proxy, which refuses it, and never a redirect to a cleaned path.
func TestOwnsEverySpelling(t *testing.T) {
	a := mustNew(t, Config{Path: "/workspaces/{cluster}/data", Server: severalServer})
	for raw, want := range map[string]bool{
		"/workspaces/team-a/data/api": true, "/workspaces": true, "/workspaces/": true, "/workspaces/x": true,
		"/%77orkspaces/team-a/data/api": true, "/x/../workspaces/team-a": true, "//workspaces/team-a": true,
		"/workspaces/../auth/session": true, "/workspaces/team-a/../../auth": true,
		"/workspaces/team-a/other": true, "/workspacesx": false, "/auth/session": false, "/k8s/api": false, "/": false,
	} {
		u, err := url.ParseRequestURI(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := a.Owns(&http.Request{RequestURI: raw, URL: u}); got != want {
			t.Errorf("Owns(%q) = %v, want %v", raw, got, want)
		}
	}
}

var fuzzed = []Config{
	{Server: oneServer},
	{Path: "/my/data", Server: "https://api.example/clusters/team-a"},
	{Server: severalServer},
	{Path: "/workspaces/{cluster}/data", Server: "https://api.example/c/{cluster}/proxy", NamePattern: "[a-m].*"},
}

// Whatever a browser asks for, what is read out of it is one of the names that are
// allowed, at the configured place on the configured host; and the rest is the browser's
// own bytes. A server that decodes and cleans the path reads the same.
func FuzzReadStaysUnderTheServersPath(f *testing.F) {
	for i := range fuzzed {
		for _, seed := range []string{
			"/k8s/api", "/my/data/api", "/k8s/clusters/team-a/api/v1/pods", "/workspaces/a/data/api", "/k8s/clusters/../api", "/k8s/clusters/%2E%2E/api",
			"/k8s/clusters/a%2F../api", "/k8s/clusters/a/../b/api", "/k8s/clusters/root:a/api", "/workspaces/a/data/..;/api", "/k8s/clusters/a..b/api",
		} {
			f.Add(i, seed)
		}
	}
	f.Fuzz(func(t *testing.T, i int, raw string) {
		if i < 0 || i >= len(fuzzed) {
			return
		}
		cfg := fuzzed[i]
		a := mustNew(t, cfg)
		c, rest, refused := a.Read(raw)
		if refused != nil {
			return
		}
		at := cfg.Path
		if at == "" {
			at = map[bool]string{false: "/k8s", true: "/k8s/clusters/{cluster}"}[strings.Contains(cfg.Server, "{cluster}")]
		}
		if raw != strings.Replace(at, "{cluster}", c.Name, 1)+rest {
			t.Fatalf("%q is read as %q and %q", raw, c.Name, rest)
		}
		if want := strings.Replace(cfg.Server, "{cluster}", c.Name, 1); c.Server.String() != want {
			t.Fatalf("%q goes to %q, want %q", raw, c.Server.String(), want)
		}
		if strings.Contains(at, "{cluster}") == (c.Name == "") {
			t.Fatalf("%q names %q", raw, c.Name)
		}
		sent := c.Server.Path + rest
		decoded, err := url.PathUnescape(sent)
		if err != nil {
			t.Fatalf("%q is sent as %q: %v", raw, sent, err)
		}
		if cleaned := path.Clean(decoded); !strings.HasPrefix(cleaned, c.Server.Path+"/") {
			t.Fatalf("%q is sent as %q, which cleans to %q", raw, sent, cleaned)
		}
	})
}

// A URL the template builds is read back as the same cluster and path, and a name that
// cannot be built cannot be read either.
func FuzzBuiltIsReadBack(f *testing.F) {
	for i := range fuzzed {
		f.Add(i, "team-a", "/api/v1/pods")
		f.Add(i, "", "/version")
		f.Add(i, "..", "/api")
		f.Add(i, "a/b", "/api")
	}
	f.Fuzz(func(t *testing.T, i int, name, rest string) {
		if i < 0 || i >= len(fuzzed) || !strings.HasPrefix(rest, "/") || strings.Contains(rest[1:], "/") || NonCanonical(rest[1:]) != "" {
			return
		}
		a := mustNew(t, fuzzed[i])
		c, ok := a.Named(name)
		if !ok {
			if a.Several() {
				if got, _, refused := a.Read(strings.Replace(a.Path(), "{cluster}", name, 1) + rest); refused == nil && got.Name == name {
					t.Fatalf("%q is refused as a name and read from a path", name)
				}
			}
			return
		}
		built := strings.Replace(a.Path(), "{cluster}", name, 1) + rest
		got, back, refused := a.Read(built)
		if refused != nil || got != c || back != rest {
			t.Fatalf("%q is read back as %v, %q, %v", built, got, back, refused)
		}
	})
}
