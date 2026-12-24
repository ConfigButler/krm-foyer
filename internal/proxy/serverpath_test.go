package proxy

import (
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"testing"

	"github.com/ConfigButler/krm-foyer/internal/kubeapi"
)

// serverPath is where the API server of these tests is on its host.
const serverPath = "/clusters/team-a"

// newAPIServerAtPath is an API server at serverPath: its URL, which newFoyer gives the
// proxy, has that path.
func newAPIServerAtPath(t *testing.T, http2 bool) *apiServer {
	t.Helper()
	api := newAPIServerWith(t, http2, nil)
	api.URL += serverPath
	return api
}

// With an API server at a path, a request goes to that path and then the browser's own,
// byte for byte, and its query.
func TestForwardsUnderTheServersPath(t *testing.T) {
	for name, http2 := range protocols {
		t.Run(name, func(t *testing.T) {
			api := newAPIServerAtPath(t, http2)
			f := newFoyer(t, api, credentials{token: userToken})
			targets := []string{
				"/api/v1/namespaces/team-a/configmaps?labelSelector=app%3Dweb&limit=50",
				"/apis/rbac.authorization.k8s.io/v1/clusterroles/system%3Aaggregate-to-admin",
				"/api/v1/namespaces/team-a/configmaps?watch=1&x=/../../clusters/other",
				"/version",
				"/openapi/v3/apis/apps/v1?hash=AB%2B",
			}
			for _, target := range targets {
				if resp := f.get(t, "/k8s"+target); resp.StatusCode != http.StatusOK {
					t.Fatalf("GET /k8s%s = %d", target, resp.StatusCode)
				}
			}
			assertProtocol(t, api, http2)
			got := api.received()
			if len(got) != len(targets) {
				t.Fatalf("%d requests reached the API server, want %d", len(got), len(targets))
			}
			for i, target := range targets {
				if want := serverPath + target; got[i].RequestURI != want {
					t.Errorf("API server received %q, want %q", got[i].RequestURI, want)
				}
			}
		})
	}
}

// No request leaves the configured path: not up from it, not to a neighbour, and not by
// naming the path itself, which is krm-foyer's to add. Each is refused, and nothing is
// sent.
func TestNoRequestLeavesTheServersPath(t *testing.T) {
	api := newAPIServerAtPath(t, false)
	f := newFoyer(t, api, credentials{token: userToken})
	for _, target := range []string{
		"/k8s/../other/api/v1/secrets",
		"/k8s/api/../../other/api/v1/secrets",
		"/k8s/api/v1/../../../other/api/v1/secrets",
		"/k8s/api/%2E%2E/%2E%2E/other/api/v1/secrets",
		"/k8s/api/%2e%2e/%2e%2e/other/api/v1/secrets",
		"/k8s/api/..%2F..%2Fother/api/v1/secrets",
		"/k8s/api/..%5C..%5Cother/api/v1/secrets",
		"/k8s/api/..;/..;/other/api/v1/secrets",
		"/k8s/api/%252E%252E/%252E%252E/other/api/v1/secrets",
		"/k8s/../../api/v1/secrets",
		"/k8s/clusters/other/api/v1/secrets",
		"/k8s/clusters/team-a/api/v1/secrets",
		"/k8s/other/api/v1/secrets",
		"/k8s//clusters/other/api/v1/secrets",
		"/k8s//api.example/clusters/other/api",
		"/k8s",
		"/k8s/",
		"/k8s../other/api/v1/secrets",
	} {
		if resp := f.get(t, target); resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s = %d, want it refused", target, resp.StatusCode)
		}
	}
	for _, r := range api.received() {
		t.Errorf("%s reached the API server", r.RequestURI)
	}
}

// Whatever a browser asks for, a request that goes upstream goes to the configured path
// and one of the API's own routes below it: also for a server that decodes and cleans it,
// and for one that does so more than once, takes "\" for "/" and drops ";" parameters.
func FuzzStaysUnderTheServersPath(f *testing.F) {
	for _, seed := range []string{
		"/k8s/api/v1/namespaces", "/k8s/api/../../other/api", "/k8s/api/%2E%2E/%2E%2E/other", "/k8s/clusters/other/api", "/k8s//other", "/k8s/version",
		"/k8s/api/..%5C..%5Cother", "/k8s/api/..;/..;/other", "/k8s/api/%252E%252E/%252E%252E/other", "/k8s/api/..%2F..%2Fother",
	} {
		f.Add(seed)
	}
	api := apiAt(f, "https://api.example"+serverPath)
	f.Fuzz(func(t *testing.T, raw string) {
		cluster, checked, refused := CheckPath(api, raw)
		if refused != nil {
			return
		}
		sent := upstreamURL(cluster, checked, "x=1").RequestURI()
		if sent != serverPath+strings.TrimPrefix(raw, kubeapi.DefaultPath)+"?x=1" {
			t.Fatalf("%q is sent as %q", raw, sent)
		}
		parsed, err := url.ParseRequestURI(sent)
		if err != nil {
			t.Fatalf("%q is sent as %q, which does not parse: %v", raw, sent, err)
		}
		for _, read := range []string{parsed.Path, lenient(parsed.Path)} {
			if cleaned := path.Clean(read); !strings.HasPrefix(cleaned, serverPath+"/") {
				t.Fatalf("%q is sent as %q, which a server may clean to %q", raw, sent, cleaned)
			}
		}
	})
}

var (
	encoded    = regexp.MustCompile(`%[0-9A-Fa-f]{2}`)
	parameters = regexp.MustCompile(`;[^/]*`)
)

// lenient reads a path as the least strict server might: decoded until nothing is left
// to decode, with "\" for "/", and without ";" parameters.
func lenient(p string) string {
	for encoded.MatchString(p) {
		p = encoded.ReplaceAllStringFunc(p, func(e string) string { decoded, _ := url.PathUnescape(e); return decoded })
	}
	return parameters.ReplaceAllString(strings.ReplaceAll(p, `\`, "/"), "")
}
