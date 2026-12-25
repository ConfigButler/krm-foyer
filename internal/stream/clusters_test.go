package stream

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ConfigButler/krm-stream/gateway"

	"github.com/ConfigButler/krm-foyer/internal/gate"
	"github.com/ConfigButler/krm-foyer/internal/interruption"
	"github.com/ConfigButler/krm-foyer/internal/kubeapi"
	"github.com/ConfigButler/krm-foyer/internal/recheck/rechecktest"
)

// clusterFront is one host with an API server for each of team-a and team-b, which know
// one token by different names and have the same namespace. It serves nothing else.
type clusterFront struct {
	*apiServer
	reviews map[string]*rechecktest.Reviews
	mu      sync.Mutex
	// strays are the paths asked for outside the two.
	strays []string
}

func newClusterFront(t *testing.T) *clusterFront {
	t.Helper()
	c := &clusterFront{reviews: map[string]*rechecktest.Reviews{"team-a": {}, "team-b": {}}}
	c.apiServer = newAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
		cluster, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/clusters/"), "/")
		reviews := c.reviews[cluster]
		switch {
		case !strings.HasPrefix(r.URL.Path, "/clusters/") || reviews == nil:
			c.mu.Lock()
			c.strays = append(c.strays, r.URL.Path)
			c.mu.Unlock()
			http.NotFound(w, r)
		case reviews.Serve(w, r):
		case strings.HasSuffix(rest, "/selfsubjectreviews"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"apiVersion": "authentication.k8s.io/v1", "kind": "SelfSubjectReview",
				"status": map[string]any{"userInfo": map[string]any{"username": cluster + ":" + strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")}},
			})
		default:
			snapshotOf(w, 10, "a note of "+cluster)
			<-r.Context().Done()
		}
	})
	return c
}

func (c *clusterFront) noStrays(t *testing.T) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.strays) > 0 {
		t.Errorf("the host was asked for %q", c.strays)
	}
}

func (c *clusterFront) api(t *testing.T) *kubeapi.API {
	t.Helper()
	return apiAt(t, c.URL+"/clusters/{cluster}")
}

// foyer serves streams of both clusters, rechecked every so often.
func (c *clusterFront) foyer(t *testing.T) foyer {
	t.Helper()
	return newFoyer(t, c.apiServer, credentials{token: userToken}, func(cfg *Config, _ *gate.Config) {
		cfg.API, cfg.Recheck = c.api(t), checker(t, c.apiServer, recheckEvery, nil)
	})
}

// A stream shows the cluster its target names, and never an object of the other, though
// the user, the namespace and the names are the same.
func TestAStreamIsOfTheClusterItsTargetNames(t *testing.T) {
	c := newClusterFront(t)
	f := c.foyer(t)
	for _, cluster := range []string{"team-a", "team-b", "team-a"} {
		seen := f.open(t.Context(), t, notes+"&target="+cluster, nil).until(t, "synced")
		first := string(seen[1].Object)
		if !strings.Contains(first, "a note of "+cluster) {
			t.Errorf("a stream of %s shows %s", cluster, first)
		}
	}
	c.noStrays(t)
}

// Lost access to one cluster ends the streams of it, and of no other.
func TestLostAccessEndsStreamsOfThatClusterAlone(t *testing.T) {
	c := newClusterFront(t)
	f := c.foyer(t)
	leaving := f.open(t.Context(), t, notes+"&target=team-a", nil)
	staying := f.open(t.Context(), t, notes+"&target=team-b", nil)
	leaving.until(t, "synced")
	staying.until(t, "synced")
	askedAtLeast(t, c.reviews["team-a"], 4)
	askedAtLeast(t, c.reviews["team-b"], 4)

	c.reviews["team-a"].Allow(func(rechecktest.Review) bool { return false })
	if e, err := leaving.next(); err != nil || e.Code != "FORBIDDEN" || !e.Terminal {
		t.Fatalf("%+v, %v; want a terminal FORBIDDEN", e, err)
	}
	askedAtLeast(t, c.reviews["team-b"], len(c.reviews["team-b"].Asked())+4)
	ended := make(chan event, 1)
	go func() {
		e, _ := staying.next()
		ended <- e
	}()
	select {
	case e := <-ended:
		t.Errorf("the other cluster's stream ended too: %+v", e)
	case <-time.After(3 * recheckEvery):
	}
	if n := len(logLines(f.logs.String(), map[string]any{"msg": "refused", "code": "FORBIDDEN", "cluster": "team-a"})); n != 1 {
		t.Errorf("%d log lines name the cluster:\n%s", n, f.logs)
	}
	c.noStrays(t)
}

// badNames are names of no cluster, which must be refused wherever one is given.
var badNames = []string{
	"", "..", ".", "*", "%2E%2E", "team-a/..", "team-a/../team-b", "team-a%2F..", "root:team-a", "Team-A", "-a", "a-", "team-a ", "team-a\n",
	"https://evil.example", "//evil.example", "evil.example:443", "{cluster}", strings.Repeat("a", 254),
}

// A target that is missing, or names no cluster that is served, is a terminal refusal,
// and nothing is sent anywhere.
func TestATargetThatIsNoCluster(t *testing.T) {
	c := newClusterFront(t)
	f := newFoyer(t, c.apiServer, credentials{token: userToken}, func(cfg *Config, _ *gate.Config) {
		api, err := kubeapi.New(kubeapi.Config{Server: c.URL + "/clusters/{cluster}", NamePattern: "team-a|a+|evil.*"})
		if err != nil {
			t.Fatal(err)
		}
		cfg.API = api
	})
	targets := map[string]string{"no target": notes, "not in the pattern": notes + "&target=team-b", "two, the first bad": notes + "&target=..&target=team-a"}
	for _, name := range badNames {
		targets[name] = notes + "&target=" + url.QueryEscape(name)
	}
	for name, target := range targets {
		e, err := f.open(t.Context(), t, target, nil).next()
		if err != nil || e.Type != "error" || e.Code != "SCOPE_INVALID" || !e.Terminal {
			t.Errorf("%q: %+v, %v; want a terminal SCOPE_INVALID", name, e, err)
		}
	}
	if n := len(c.received()); n != 0 {
		t.Errorf("%d requests reached the host", n)
	}
}

// Who the user is depends on the cluster, so /auth/whoami asks the one it is told, says
// which that was, and answers for none when it is told none.
func TestWhoAmIPerCluster(t *testing.T) {
	c := newClusterFront(t)
	g, err := gate.New(gate.Config{Credentials: expiring{credentials{token: userToken}}})
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{API: c.api(t), Gate: g, RootCAs: c.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs})
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(s.WhoAmI())
	t.Cleanup(front.Close)
	for _, cluster := range []string{"team-a", "team-b"} {
		code, _, body := getWhoamiOf(t, front, "cluster="+cluster, nil)
		if code != http.StatusOK || !strings.Contains(body, `"username":"`+cluster+":"+userToken+`"`) || !strings.Contains(body, `"cluster":"`+cluster+`"`) {
			t.Errorf("%s: %d %s", cluster, code, body)
		}
	}
	before := len(c.received())
	bad := map[string]int{"": 400, "cluster=team-a&cluster=team-b": 400, "cluster=team-a&cluster=team-b;x": 400, "Cluster=team-a": 400}
	for _, name := range badNames[1:] {
		bad["cluster="+url.QueryEscape(name)] = 404
	}
	for query, want := range bad {
		if code, header, body := getWhoamiOf(t, front, query, nil); code != want || header.Get(interruption.Header) == "" {
			t.Errorf("%q: %d %s, want krm-foyer's %d", query, code, body, want)
		}
	}
	if n := len(c.received()); n != before {
		t.Errorf("%d requests of refused questions reached the host", n-before)
	}
	c.noStrays(t)
}

// An answer that is reused is reused for the cluster that gave it: the other knows the
// same token by another name.
func TestAnIdentityIsNeverAnotherClusters(t *testing.T) {
	c := newClusterFront(t)
	g, err := gate.New(gate.Config{Credentials: expiring{credentials{token: userToken}}})
	if err != nil {
		t.Fatal(err)
	}
	api := c.api(t)
	s, err := New(Config{API: api, Gate: g, RootCAs: c.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs})
	if err != nil {
		t.Fatal(err)
	}
	s.identities = newIdentities(func() time.Time { return sessionEnd.Add(-time.Hour) })
	for range 3 {
		for _, name := range []string{"team-a", "team-b"} {
			cluster, _ := api.Named(name)
			info, ok := s.Identify(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/auth/check", nil), cluster)
			if want := name + ":" + userToken; !ok || info.Username != want {
				t.Fatalf("%s says the user is %q (%v), want %q", name, info.Username, ok, want)
			}
		}
	}
	if n := len(c.received()); n != 2 {
		t.Errorf("%d reviews for two clusters asked three times each, want 2", n)
	}
}

// A shared watch is one identity's at one API server, so krm-foyer does not start with
// shared watches and several clusters.
func TestSharedWatchesNeedOneCluster(t *testing.T) {
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte(sharedToken), 0o600); err != nil {
		t.Fatal(err)
	}
	shared := &SharedConfig{TokenFile: token, Resources: []gateway.GroupResource{{Resource: "configmaps", Scope: gateway.ResourceScopeNamespaced}}}
	for server, ok := range map[string]bool{"https://api.example": true, "https://api.example/clusters/{cluster}": false} {
		if _, err := New(Config{API: apiAt(t, server), Gate: mustGate(t), Recheck: mustChecker(t), Shared: shared}); (err == nil) != ok {
			t.Errorf("shared watches at %s: %v", server, err)
		}
	}
}
