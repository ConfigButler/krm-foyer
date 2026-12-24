package proxy

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/kubeapi"
	"github.com/ConfigButler/krm-foyer/internal/recheck/rechecktest"
)

// clusters is where the API servers of these tests are on their one host.
const clusters = "/clusters/{cluster}"

// With several clusters, a request goes to the one it names and there to the browser's own
// path, byte for byte, with the same user's token.
func TestEachRequestGoesToTheClusterItNames(t *testing.T) {
	for name, http2 := range protocols {
		t.Run(name, func(t *testing.T) {
			api := newAPIServerWith(t, http2, nil)
			own, err := kubeapi.New(kubeapi.Config{Path: "/workspaces/{cluster}/data", Server: api.URL + clusters})
			if err != nil {
				t.Fatal(err)
			}
			byDefault := newFoyerWith(t, api, credentials{token: userToken}, frontOptions{config: func(c *testConfig) { c.API = apiAt(t, api.URL+clusters) }})
			atOwnPath := newFoyerWith(t, api, credentials{token: userToken}, frontOptions{config: func(c *testConfig) { c.API = own }})
			var want []string
			for _, cluster := range []string{"team-a", "team-b", "a.b-1"} {
				for _, target := range []string{
					"/api/v1/namespaces/team-b/configmaps?labelSelector=app%3Dweb&cluster=other",
					"/apis/rbac.authorization.k8s.io/v1/clusterroles/system%3Aadmin", "/version",
				} {
					for f, prefix := range map[*foyer]string{&byDefault: "/k8s/clusters/" + cluster, &atOwnPath: "/workspaces/" + cluster + "/data"} {
						if resp := f.get(t, prefix+target); resp.StatusCode != http.StatusOK {
							t.Fatalf("GET %s%s = %d", prefix, target, resp.StatusCode)
						}
						want = append(want, "/clusters/"+cluster+target)
					}
				}
			}
			assertProtocol(t, api, http2)
			got := api.received()
			if len(got) != len(want) {
				t.Fatalf("%d requests reached the host, want %d", len(got), len(want))
			}
			for i, w := range want {
				if got[i].RequestURI != w || got[i].Header.Get("Authorization") != "Bearer "+userToken {
					t.Errorf("the host received %q, want %q", got[i].RequestURI, w)
				}
			}
		})
	}
}

// A cluster is named, never addressed: whatever stands where its name does, nothing
// reaches the host unless it is a name.
func TestNoNameLeavesTheHostsPath(t *testing.T) {
	api := newAPIServer(t, nil)
	f := newFoyerWith(t, api, credentials{token: userToken}, frontOptions{config: func(c *testConfig) {
		var err error
		if c.API, err = kubeapi.New(kubeapi.Config{Server: api.URL + clusters, NamePattern: "team-.*"}); err != nil {
			t.Fatal(err)
		}
	}})
	for _, at := range []string{
		"", "/", "/..", "/.", "/%2E%2E", "/%2e%2e", "/%252E%252E", "/..;", "/..%5C", "/..%2F..", "/team-a%2F..", "/team-a%2F..%2Froot", "/team-a%5C..",
		"/*", "/root", "/root:team-a", "/team-A", "/team-a:443", "/team-a@evil.example", "/team-" + strings.Repeat("a", 249), "/{cluster}",
		"/team-a/..", "/team-a/../root", "/team-a/../../admin", "/team-a/clusters/root", "/team-a/%2E%2E/root", "//team-a", "//evil.example",
	} {
		resp := f.get(t, "/k8s/clusters"+at+"/api/v1/secrets")
		if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusNotFound || resp.Header.Get("Krm-Foyer-Interruption") == "" {
			t.Errorf("a cluster at %q: %d, want krm-foyer's refusal", at, resp.StatusCode)
		}
	}
	for _, r := range api.received() {
		t.Errorf("%s reached the host", r.RequestURI)
	}
}

// Whether an open answer may go on is asked of the cluster it came from, and losing access
// there ends nothing on another cluster: not the same request, by the same user.
func TestLostAccessEndsAnswersOfThatClusterAlone(t *testing.T) {
	reviews := map[string]*rechecktest.Reviews{"team-a": {}, "team-b": {}}
	cancelled := make(chan string, 10)
	api := recheckedAPI{Reviews: &rechecktest.Reviews{}}
	api.apiServer = newAPIServerWith(t, true, func(w http.ResponseWriter, r *http.Request) {
		cluster, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/clusters/"), "/")
		if reviews[cluster] == nil {
			t.Errorf("%s reached the host", r.URL)
			return
		}
		if reviews[cluster].Serve(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"type":"ADDED"}`+"\n")
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
		cancelled <- cluster
	})
	o := api.rechecking(t, recheckEvery)
	rechecks := o.config
	o.config = func(c *testConfig) { rechecks(c); c.API = apiAt(t, api.URL+clusters) }
	f := newFoyerWith(t, api.apiServer, credentials{token: userToken}, o)
	const pods = "/api/v1/namespaces/shop/pods?watch=1"
	f.open(t, "/k8s/clusters/team-a"+pods)
	f.open(t, "/k8s/clusters/team-b"+pods)
	asked := func(cluster string, n int) {
		t.Helper()
		from := len(reviews[cluster].Asked())
		for deadline := time.Now().Add(within); len(reviews[cluster].Asked()) < from+n; time.Sleep(recheckEvery / 4) {
			if time.Now().After(deadline) {
				t.Fatalf("%s was not asked again", cluster)
			}
		}
	}
	asked("team-a", 2)
	asked("team-b", 2)
	reviews["team-a"].Allow(func(rechecktest.Review) bool { return false })
	select {
	case ended := <-cancelled:
		if ended != "team-a" {
			t.Fatalf("the watch of %s ended first", ended)
		}
	case <-time.After(within):
		t.Fatal("the watch outlived access to its cluster")
	}
	asked("team-b", 3)
	select {
	case ended := <-cancelled:
		t.Fatalf("the watch of %s ended too", ended)
	default:
	}
}

// The log says which cluster could not be reached, and with one there is nothing to say.
func TestTheLogNamesTheCluster(t *testing.T) {
	api := newAPIServer(t, nil)
	f := newFoyerWith(t, api, credentials{token: userToken}, frontOptions{config: func(c *testConfig) { c.API = apiAt(t, api.URL+clusters) }})
	api.Close()
	if resp := f.get(t, "/k8s/clusters/team-a/api"); resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("%d", resp.StatusCode)
	}
	if n := len(logLines(t, f.logs.String(), map[string]any{"msg": "API server unreachable", "cluster": "team-a"})); n != 1 {
		t.Errorf("%d log lines name the cluster:\n%s", n, f.logs)
	}
	one := newFoyer(t, api, credentials{token: userToken})
	one.get(t, "/k8s/api")
	if strings.Contains(one.logs.String(), `"cluster"`) {
		t.Errorf("a deployment with one cluster logs a name:\n%s", one.logs)
	}
}
