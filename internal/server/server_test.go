package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ConfigButler/krm-stream/gateway"

	"github.com/ConfigButler/krm-foyer/internal/kubeapi"
)

func get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	New(Config{Version: "v0.0.0-test"}).ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
	return rec
}

func TestProbes(t *testing.T) {
	for _, path := range []string{"/healthz", "/readyz"} {
		rec := get(t, path)
		if rec.Code != http.StatusOK || rec.Body.String() != "ok\n" {
			t.Errorf("GET %s = %d %q, want 200 \"ok\\n\"", path, rec.Code, rec.Body.String())
		}
	}
}

func TestStartPage(t *testing.T) {
	rec := get(t, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q, want text/html", ct)
	}
	if !strings.Contains(rec.Body.String(), "v0.0.0-test") {
		t.Error("start page does not show the version")
	}
}

func TestStylesheet(t *testing.T) {
	rec := get(t, "/_foyer/style.css")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /_foyer/style.css = %d, want 200", rec.Code)
	}
}

// The browser helper is a module script: browsers refuse to run one served with any
// type but JavaScript, and nosniff stops them guessing.
func TestBrowserHelper(t *testing.T) {
	rec := get(t, "/_foyer/foyer.js")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /_foyer/foyer.js = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/javascript") {
		t.Errorf("Content-Type = %q, want text/javascript", ct)
	}
	if !strings.Contains(rec.Body.String(), "export async function k8s(") {
		t.Errorf("the helper does not export k8s")
	}
}

// The helper's types, for a page in TypeScript to take a copy of (docs/frontend.md).
func TestBrowserHelperTypes(t *testing.T) {
	rec := get(t, "/_foyer/foyer.d.ts")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "export function k8s<") {
		t.Fatalf("GET /_foyer/foyer.d.ts = %d, without the types", rec.Code)
	}
	// Go takes .ts for what the system says it is, which can be a video.
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type = %q, want text/plain", ct)
	}
}

// The start page answers "/" only. Anything else must not fall through to it,
// or a mistyped API path would get HTML instead of an error.
func TestUnknownPathIsNotFound(t *testing.T) {
	for _, path := range []string{"/nope", "/k8s/api/v1/pods", "/_foyer/"} {
		if rec := get(t, path); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, rec.Code)
		}
	}
}

func TestSecurityHeadersOnEveryResponse(t *testing.T) {
	for _, path := range []string{"/", "/healthz", "/nope"} {
		rec := get(t, path)
		csp := rec.Header().Get("Content-Security-Policy")
		if !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "frame-ancestors 'none'") {
			t.Errorf("GET %s: Content-Security-Policy = %q", path, csp)
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("GET %s: missing X-Content-Type-Options", path)
		}
	}
}

func apiAt(t *testing.T, path, server string) *kubeapi.API {
	t.Helper()
	api, err := kubeapi.New(kubeapi.Config{Path: path, Server: server})
	if err != nil {
		t.Fatal(err)
	}
	return api
}

// At a path of your own, that path is the proxy's in every spelling, and /k8s is nobody's:
// whatever spelling it has, and wherever a redirect to a cleaned path leads, it is a 404.
func TestAnotherAPIPath(t *testing.T) {
	const several = "https://api.example/clusters/{cluster}"
	reached := ""
	h := New(Config{Version: "test", API: apiAt(t, "/workspaces/{cluster}/data", several), Kubernetes: http.HandlerFunc(
		func(_ http.ResponseWriter, r *http.Request) { reached = r.RequestURI })})
	for _, target := range []string{
		"/workspaces/team-a/data/api", "/workspaces", "/workspaces/team-a", "/workspaces/team-a/../team-b/data/api", "/%77orkspaces/team-a/data/api",
		"//workspaces/team-a/data/api", "/k8s/../workspaces/team-a/data/api",
	} {
		reached = ""
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil))
		if reached != target {
			t.Errorf("GET %s did not reach the API handler", target)
		}
	}
	for _, target := range []string{
		"/k8s", "/k8s/", "/k8s/api/v1/pods", "/k8s/clusters/team-a/api", "//k8s/api", "/k8s//api", "/%6B8s/api", "/k8s%2Fapi", "/x/../k8s/api", "/k8s/./api",
	} {
		reached = ""
		code := 0
		for at, hops := target, 0; hops < 3; hops++ {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, at, nil))
			if code = rec.Code; code < 300 || code > 399 {
				break
			}
			at = rec.Header().Get("Location")
		}
		if code != http.StatusNotFound || reached != "" {
			t.Errorf("GET %s ends in a %d, and reached the API handler as %q", target, code, reached)
		}
	}
}

// The helper learns the path from a module, which must run as one and never be stale. The
// start page names the same path.
func TestTheConfiguredPathIsServed(t *testing.T) {
	for _, tc := range []struct{ path, server, want string }{
		{"", "https://api.example", "/k8s"},
		{"/data", "https://api.example", "/data"},
		{"", "https://api.example/clusters/{cluster}", "/k8s/clusters/{cluster}"},
	} {
		h := New(Config{Version: "test", API: apiAt(t, tc.path, tc.server), Kubernetes: http.NotFoundHandler(), Auth: http.NotFoundHandler()})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/_foyer/config.js", nil))
		if want := "export const apiPath = \"" + tc.want + "\";\n"; rec.Code != http.StatusOK || rec.Body.String() != want {
			t.Errorf("config.js = %d %q, want %q", rec.Code, rec.Body.String(), want)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/javascript") || rec.Header().Get("Cache-Control") != "no-cache" {
			t.Errorf("config.js has the headers %v", rec.Header())
		}
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
		if !strings.Contains(rec.Body.String(), "under <code>"+tc.want+"/</code>") {
			t.Errorf("the start page does not name %s", tc.want)
		}
	}
}

// /k8s in any spelling reaches the API handler, which refuses what is not
// canonical. ServeMux must not get the chance to redirect it to a cleaned path.
func TestKubernetesRoutesReachTheProxy(t *testing.T) {
	reached := ""
	h := New(Config{Version: "test", API: apiAt(t, "", "https://api.example"), Kubernetes: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		reached = r.RequestURI
	})})
	for _, target := range []string{
		"/k8s", "/k8s/", "/k8s/api/v1/pods?watch=1", "//k8s/api", "/k8s/../healthz",
		"/k8s/api/../../healthz", "/%6B8s/api", "/x/../k8s/api", "/k8s%2Fapi",
	} {
		reached = ""
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil))
		if reached != target {
			t.Errorf("GET %s did not reach the API handler (status %d, Location %q)", target, rec.Code, rec.Header().Get("Location"))
		}
	}
	for _, target := range []string{"/k8sx", "/k8s-api/x", "/healthz", "/"} {
		reached = ""
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil))
		if reached != "" {
			t.Errorf("GET %s reached the API handler", target)
		}
	}
}

// Liveness never waits for the issuer or the session store; readiness does, and says so.
func TestReadiness(t *testing.T) {
	ready := false
	h := New(Config{Version: "test", WaitingFor: func() string {
		if ready {
			return ""
		}
		return "the one thing"
	}})
	for _, tc := range []struct {
		ready bool
		path  string
		code  int
	}{
		{false, "/healthz", http.StatusOK},
		{false, "/readyz", http.StatusServiceUnavailable},
		{true, "/readyz", http.StatusOK},
	} {
		ready = tc.ready
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil))
		if rec.Code != tc.code {
			t.Errorf("ready=%v GET %s = %d, want %d", tc.ready, tc.path, rec.Code, tc.code)
		}
		if got := rec.Body.String(); tc.code != http.StatusOK && got != "waiting for the one thing\n" {
			t.Errorf("GET %s says %q, and not what it waits for", tc.path, got)
		}
	}
}

// /auth/ belongs to the login handler, every method and path under it; without
// one it does not exist.
func TestAuthRoutes(t *testing.T) {
	var reached []string
	h := New(Config{Version: "test", Auth: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		reached = append(reached, r.Method+" "+r.URL.Path)
	})})
	for _, target := range []string{"/auth/login", "/auth/callback?code=x", "/auth/session"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil))
	}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/auth/logout", nil))
	if got := strings.Join(reached, ", "); got != "GET /auth/login, GET /auth/callback, GET /auth/session, POST /auth/logout" {
		t.Errorf("reached %s", got)
	}
	if rec := get(t, "/auth/login"); rec.Code != http.StatusNotFound {
		t.Errorf("without login, /auth/login = %d", rec.Code)
	}
	// The start page says whether sign-in is on, and nothing about how.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	if !strings.Contains(rec.Body.String(), `href="/auth/login"`) {
		t.Error("the start page does not offer sign-in")
	}
	if strings.Contains(get(t, "/").Body.String(), `href="/auth/login"`) {
		t.Error("the start page offers sign-in without login configured")
	}
}

// GET /auth/whoami reaches its own handler, and every other request under /auth/
// reaches Auth, whoami's other methods included.
func TestWhoAmIRoute(t *testing.T) {
	var reached []string
	record := func(who string) http.Handler {
		return http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			reached = append(reached, who+" "+r.Method+" "+r.URL.Path)
		})
	}
	h := New(Config{Version: "test", Auth: record("auth"), WhoAmI: record("whoami")})
	for _, r := range []struct{ method, target string }{
		{http.MethodGet, "/auth/whoami"}, {http.MethodHead, "/auth/whoami"}, {http.MethodPost, "/auth/whoami"},
		{http.MethodGet, "/auth/whoami/x"}, {http.MethodGet, "/auth/session"},
	} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), r.method, r.target, nil))
	}
	want := "whoami GET /auth/whoami, whoami HEAD /auth/whoami, auth POST /auth/whoami, auth GET /auth/whoami/x, auth GET /auth/session"
	if got := strings.Join(reached, ", "); got != want {
		t.Errorf("reached %s, want %s", got, want)
	}
}

// GET /_foyer/access reaches the page, and nothing else does: not the files beside it, and
// no other method.
func TestAccessRoute(t *testing.T) {
	reached := 0
	h := New(Config{Version: "test", Access: http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached++ })})
	for _, tc := range []struct {
		method, target string
		code, reached  int
	}{
		{http.MethodGet, "/_foyer/access?namespace=shop", http.StatusOK, 1},
		{http.MethodPost, "/_foyer/access", http.StatusMethodNotAllowed, 0},
		{http.MethodGet, "/_foyer/access/", http.StatusNotFound, 0},
		{http.MethodGet, "/_foyer/access.html", http.StatusNotFound, 0},
		{http.MethodGet, "/_foyer/style.css", http.StatusOK, 0},
	} {
		reached = 0
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), tc.method, tc.target, nil))
		if rec.Code != tc.code || reached != tc.reached {
			t.Errorf("%s %s = %d, and reached the page %d times", tc.method, tc.target, rec.Code, reached)
		}
	}
	if rec := get(t, "/_foyer/access"); rec.Code != http.StatusNotFound {
		t.Errorf("without login, the page is a %d", rec.Code)
	}
}

// GET /auth/check, with its query, reaches the check; any other method goes to Auth,
// which has no such route. With a page appended, every method and every page reaches it, as
// it arrived: neither ServeMux nor the API's route gets to read the page's path.
func TestCheckRoute(t *testing.T) {
	var reached []string
	record := func(who string) http.Handler {
		return http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			reached = append(reached, who+" "+r.Method+" "+r.URL.RequestURI())
		})
	}
	h := New(Config{Version: "test", Auth: record("auth"), WhoAmI: record("whoami"), Check: record("check"),
		API: apiAt(t, "", "https://api.example"), Kubernetes: record("kubernetes")})
	for _, r := range []struct{ method, target string }{
		{http.MethodGet, "/auth/check?identity=true"}, {http.MethodHead, "/auth/check"},
		{http.MethodPost, "/auth/check"}, {http.MethodGet, "/auth/checks/x"},
		{http.MethodPost, "/auth/check/redirect=true/x?y"}, {http.MethodGet, "/auth/check/redirect=true//a/../b"},
		{http.MethodGet, "/auth/check/redirect=true/../../../k8s/api"}, {http.MethodGet, "/k8s/auth/check/x"},
	} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), r.method, r.target, nil))
	}
	want := "check GET /auth/check?identity=true, check HEAD /auth/check, auth POST /auth/check, auth GET /auth/checks/x, " +
		"check POST /auth/check/redirect=true/x?y, check GET /auth/check/redirect=true//a/../b, " +
		"check GET /auth/check/redirect=true/../../../k8s/api, kubernetes GET /k8s/auth/check/x"
	if got := strings.Join(reached, ", "); got != want {
		t.Errorf("reached %s, want %s", got, want)
	}
}

// /stream/v1 reaches the stream with any method, so that it answers the ones it
// refuses itself; no other path under /stream does.
func TestStreamRoute(t *testing.T) {
	var reached []string
	h := New(Config{Version: "test", Stream: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		reached = append(reached, r.Method+" "+r.URL.Path)
	})})
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), method, "/stream/v1?resource=notes&version=v1", nil))
	}
	for _, target := range []string{"/stream", "/stream/", "/stream/v1/", "/stream/v2"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", target, rec.Code)
		}
	}
	if got := strings.Join(reached, ", "); got != "GET /stream/v1, POST /stream/v1" {
		t.Errorf("reached %s", got)
	}
	if rec := get(t, "/stream/v1"); rec.Code != http.StatusNotFound {
		t.Errorf("without streams, /stream/v1 = %d", rec.Code)
	}
}

// A stream gets a response writer it can flush and give write deadlines, over
// HTTP/1.1 and HTTP/2, through every route krm-foyer puts in front of it. The write
// timeout that bounds a stalled browser, and with it a shared stream's recheck,
// depends on both; a wrapper that hid them would end every stream at once.
func TestStreamsCanFlushAndSetWriteDeadlines(t *testing.T) {
	got := make(chan error, 1)
	h := New(Config{Version: "test", API: apiAt(t, "", "https://api.example"), Kubernetes: http.NotFoundHandler(), Stream: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		got <- gateway.CheckHTTPStreaming(w)
	})})
	h1 := httptest.NewServer(h)
	t.Cleanup(h1.Close)
	h2 := httptest.NewUnstartedServer(h)
	h2.EnableHTTP2 = true
	h2.StartTLS()
	t.Cleanup(h2.Close)

	for name, srv := range map[string]*httptest.Server{"HTTP/1.1": h1, "HTTP/2": h2} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/stream/v1?resource=notes&version=v1", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if want := name[len("HTTP/")] - '0'; resp.ProtoMajor != int(want) {
			t.Errorf("%s: served over %s", name, resp.Proto)
		}
		if err := <-got; err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
