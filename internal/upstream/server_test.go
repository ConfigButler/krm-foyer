package upstream

import (
	"net/url"
	"path"
	"strings"
	"testing"

	"k8s.io/client-go/rest"
)

// The API server may be at a path of its host, written the one way every client of it
// writes it.
func TestServerURLAccepts(t *testing.T) {
	for raw, want := range map[string]string{
		"https://api.example":                     "https://api.example",
		"https://api.example/":                    "https://api.example",
		"https://api.example:6443":                "https://api.example:6443",
		"https://api.example/clusters/team-a":     "https://api.example/clusters/team-a",
		"https://api.example/k8s/clusters/c-m-1":  "https://api.example/k8s/clusters/c-m-1",
		"https://[fd00::1]:6443/a/root:org:team":  "https://[fd00::1]:6443/a/root:org:team",
		"https://api.example/a.b/_c/~d/..e/f=g,h": "https://api.example/a.b/_c/~d/..e/f=g,h",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		got, err := ServerURL(u)
		if err != nil || got.String() != want {
			t.Errorf("ServerURL(%q) = %q, %v, want %q", raw, got.String(), err, want)
		}
	}
}

func TestServerURLRefuses(t *testing.T) {
	if _, err := ServerURL(nil); err == nil {
		t.Error("ServerURL accepted no URL")
	}
	for _, raw := range []string{
		"", "/clusters/a", "api.example/clusters/a", "http://api.example", "https://", "https:///clusters/a",
		"https:api.example/clusters/a",
		"https://u:p@api.example/clusters/a", "https://u@api.example",
		"https://api.example?x=1", "https://api.example/clusters/a?x=1", "https://api.example/clusters/a?",
		"https://api.example/clusters/a#x", "https://api.example#x",
		// Trailing and repeated slashes, and dot segments.
		"https://api.example/clusters/a/", "https://api.example//", "https://api.example//clusters/a",
		"https://api.example/clusters//a", "https://api.example/clusters/../a", "https://api.example/..",
		"https://api.example/clusters/./a", "https://api.example/clusters/a/.",
		// Percent-encoding, needed or not: client-go would write these another way.
		"https://api.example/clusters%2Fa", "https://api.example/clusters/%2e%2e/a", "https://api.example/clusters/%61",
		"https://api.example/a%3Ab", "https://api.example/a%20b", "https://api.example/a b", "https://api.example/a!b",
		"https://api.example/clusters/é", "https://api.example/a%25b",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("%q does not parse, so it tests nothing: %v", raw, err)
		}
		if got, err := ServerURL(u); err == nil {
			t.Errorf("ServerURL(%q) = %q, want an error", raw, got.String())
		} else if strings.Contains(err.Error(), "u:p") {
			t.Errorf("the refusal of %q repeats its password: %v", raw, err)
		}
	}
}

// FuzzServerURL states the one-parser rule for the configured path: krm-foyer's proxy
// writes it as it was given, client-go joins and encodes it its own way, and for a path
// that is accepted both are the same bytes, which mean the same decoded or cleaned.
func FuzzServerURL(f *testing.F) {
	for _, seed := range []string{
		"", "/", "/clusters/team-a", "/clusters/root:org", "/a%3Ab", "/a%2Fb", "/a/../b", "/a/%2E%2E/b", "//a", "/a/", "/a!b", "/a;b=c", "/é",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, at string) {
		given, err := url.Parse("https://api.example" + at)
		if err != nil {
			return
		}
		u, err := ServerURL(given)
		if err != nil {
			return
		}
		if u.Host != given.Host || u.String() != strings.TrimSuffix(given.String(), "/") {
			t.Fatalf("ServerURL(%q) = %q", given, u.String())
		}
		written := u.Path + "/api/v1/namespaces"
		if path.Clean(written) != written {
			t.Fatalf("ServerURL(%q): %q cleans to %q", given, written, path.Clean(written))
		}
		if decoded, err := url.PathUnescape(written); err != nil || decoded != written {
			t.Fatalf("ServerURL(%q): %q decodes to %q, %v", given, written, decoded, err)
		}
		base, _, err := rest.DefaultServerUrlFor(&rest.Config{Host: u.String()})
		if err != nil {
			t.Fatal(err)
		}
		request := rest.NewRequestWithClient(base, "", rest.ClientContentConfig{}, nil).AbsPath("/api/v1/namespaces")
		if got := request.URL().RequestURI(); got != written {
			t.Fatalf("ServerURL(%q): client-go asks for %q, the proxy for %q", given, got, written)
		}
	})
}
