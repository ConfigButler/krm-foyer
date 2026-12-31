package auth

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	authenticationv1 "k8s.io/api/authentication/v1"

	"github.com/ConfigButler/krm-foyer/internal/interruption"
	"github.com/ConfigButler/krm-foyer/internal/kubeapi"
	"github.com/ConfigButler/krm-foyer/internal/server"
)

// fakeIdentify stands in for the API server's SelfSubjectReview: it records the
// request it was asked about, and answers as the API server would.
type fakeIdentify struct {
	mu       sync.Mutex
	asked    []*http.Request
	clusters []string
	refuse   bool
}

var aliceInfo = authenticationv1.UserInfo{
	Username: "oidc:alice@example.com", UID: "uid-alice",
	Groups: []string{"system:authenticated", "oidc:voters"},
	Extra:  map[string]authenticationv1.ExtraValue{"configbutler.ai/claims/email": {alice}},
}

func (f *fakeIdentify) identify(w http.ResponseWriter, r *http.Request, cluster kubeapi.Cluster) (authenticationv1.UserInfo, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked, f.clusters = append(f.asked, r), append(f.clusters, cluster.Name)
	if f.refuse {
		(&interruption.Interruption{Status: http.StatusServiceUnavailable, Reason: "ServiceUnavailable", Message: "no answer"}).Serve(w, r)
		return authenticationv1.UserInfo{}, false
	}
	return aliceInfo, true
}

func (f *fakeIdentify) calls() []*http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*http.Request(nil), f.asked...)
}

// checkHarness serves /auth/check beside the login routes, as the binary does.
func checkHarness(t *testing.T, login LoginConfig) (*harness, *fakeIdentify) {
	t.Helper()
	return checkHarnessAt(t, login, "https://api.example")
}

func checkHarnessAt(t *testing.T, login LoginConfig, apiServer string) (*harness, *fakeIdentify) {
	t.Helper()
	api, err := kubeapi.New(kubeapi.Config{Server: apiServer})
	if err != nil {
		t.Fatal(err)
	}
	h := newHarnessWith(t, login)
	f := &fakeIdentify{}
	// With the API beside it, as in the binary: a page's path must not end up there.
	handler := server.New(server.Config{API: api, Auth: h.auth.Handler(), Check: h.auth.Check(api, f.identify),
		Kubernetes: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("%s %s reached the API proxy", r.Method, r.RequestURI)
			w.WriteHeader(http.StatusTeapot)
		})})
	h.handler.Store(&handler)
	return h, f
}

func decodeIdentity(t *testing.T, header http.Header) CheckIdentity {
	t.Helper()
	values := header.Values(IdentityHeader)
	if len(values) != 1 {
		t.Fatalf("%s = %q, want one value", IdentityHeader, values)
	}
	raw, err := base64.RawURLEncoding.DecodeString(values[0])
	if err != nil {
		t.Fatal(err)
	}
	var id CheckIdentity
	if err := json.Unmarshal(raw, &id); err != nil {
		t.Fatal(err)
	}
	return id
}

// The forged copy a browser may send of the identity header, which must never come
// back as if krm-foyer had said it.
var forgedIdentity = base64.RawURLEncoding.EncodeToString([]byte(`{"userInfo":{"username":"system:admin"},"connector":"room-pass"}`))

// Signed out, the check answers as /k8s does: a 401 Status for code, a page with a
// sign-in link back to the page the ingress names for a person, and, when the ingress
// asks, a redirect to the login for a page load only. It never names an identity,
// whatever the browser sent, and asks no one who the user is.
func TestCheckSignedOut(t *testing.T) {
	h, f := checkHarness(t, LoginConfig{})
	b := h.browser()
	forged := http.Header{IdentityHeader: {forgedIdentity}}

	code := b.do(http.MethodGet, "/auth/check?identity=true", forged)
	if code.code != http.StatusUnauthorized || !hasReason(code.body, "Unauthorized") ||
		code.header.Get(interruption.Header) != "Unauthorized" || code.header.Get("Cache-Control") != "no-store" {
		t.Errorf("a fetch: %d %v %s", code.code, code.header, code.body)
	}

	page := b.do(http.MethodGet, "/auth/check", http.Header{
		"Sec-Fetch-Dest": {"document"}, "Sec-Fetch-Mode": {"navigate"}, "X-Forwarded-Uri": {"/room?id=7"},
	})
	if page.code != http.StatusUnauthorized || !strings.Contains(page.body, `/auth/login?return_to=%2Froom%3Fid%3D7`) {
		t.Errorf("a page load: %d %s", page.code, page.body)
	}

	for name, tc := range map[string]struct {
		header   http.Header
		location string
	}{
		"Traefik's page":             {http.Header{"X-Forwarded-Uri": {"/room?id=7"}}, "/auth/login?return_to=%2Froom%3Fid%3D7"},
		"nginx's page":               {http.Header{"X-Original-Uri": {"/coffee"}}, "/auth/login?return_to=%2Fcoffee"},
		"a navigation":               {http.Header{"Sec-Fetch-Mode": {"navigate"}, "X-Forwarded-Uri": {"/a"}}, "/auth/login?return_to=%2Fa"},
		"no page":                    {nil, "/auth/login?return_to=%2F"},
		"another site":               {http.Header{"X-Forwarded-Uri": {"//evil.example/"}}, "/auth/login?return_to=%2F"},
		"a backslash":                {http.Header{"X-Forwarded-Uri": {`/\evil.example`}}, "/auth/login?return_to=%2F"},
		"an absolute URL":            {http.Header{"X-Forwarded-Uri": {"https://evil.example/"}}, "/auth/login?return_to=%2F"},
		"two pages":                  {http.Header{"X-Forwarded-Uri": {"/a", "/b"}}, "/auth/login?return_to=%2F"},
		"a forged one, then nginx's": {http.Header{"X-Forwarded-Uri": {"//evil.example"}, "X-Original-Uri": {"/b"}}, "/auth/login?return_to=%2Fb"},
	} {
		got := b.do(http.MethodGet, "/auth/check?redirect=true", tc.header)
		// Absolute, at the public URL: an ingress resolves a relative Location against
		// the check's own address.
		if want := h.foyer.URL + tc.location; got.code != http.StatusFound || got.header.Get("Location") != want || got.header.Get(IdentityHeader) != "" {
			t.Errorf("%s: %d to %q, want 302 to %q", name, got.code, got.header.Get("Location"), want)
		}
	}

	// A script gets the 401 it can act on, and a write is never sent to a login page.
	for name, header := range map[string]http.Header{
		"a fetch": {"Sec-Fetch-Mode": {"cors"}},
		"a POST":  {"X-Forwarded-Method": {http.MethodPost}},
	} {
		got := b.do(http.MethodGet, "/auth/check?redirect=true", header)
		if got.code != http.StatusUnauthorized || !hasReason(got.body, "Unauthorized") {
			t.Errorf("%s: %d %s, want the 401 Status", name, got.code, got.body)
		}
	}
	for _, resp := range []response{code, page} {
		if resp.header.Get(IdentityHeader) != "" {
			t.Errorf("a signed-out answer carries %s", IdentityHeader)
		}
	}
	if n := len(f.calls()); n != 0 {
		t.Errorf("asked who a signed-out browser is %d times", n)
	}
}

// Signed in, the gate's answer is 204 and nothing more; with identity=true it is the
// API server's answer, with the session's display name and connector, in one header.
// The identity is asked about the request the ingress forwards, and a browser's own
// copy of the header is never what comes back.
func TestCheckSignedIn(t *testing.T) {
	login := LoginConfig{SessionClaims: SessionClaims{Connector: "/federated_claims/connector_id"}}
	h, f := checkHarness(t, login)
	h.issuer.mu.Lock()
	h.issuer.tamper = func(claims map[string]any) {
		claims["name"] = "Alice Example"
		claims["federated_claims"] = map[string]any{"connector_id": "room-pass"}
	}
	h.issuer.mu.Unlock()
	b := h.browser()
	b.login(alice, "/")
	_, s := b.session()

	gate := b.do(http.MethodGet, "/auth/check", http.Header{IdentityHeader: {forgedIdentity}})
	if gate.code != http.StatusNoContent || gate.header.Get(IdentityHeader) != "" || gate.header.Get("Cache-Control") != "no-store" {
		t.Errorf("the page gate: %d %v", gate.code, gate.header)
	}
	if n := len(f.calls()); n != 0 {
		t.Errorf("the page gate asked who the user is %d times", n)
	}

	got := b.do(http.MethodGet, "/auth/check?identity=true", http.Header{
		IdentityHeader: {forgedIdentity}, "X-Forwarded-Uri": {"/public/vote"},
	})
	if got.code != http.StatusNoContent {
		t.Fatalf("identity: %d %s", got.code, got.body)
	}
	id := decodeIdentity(t, got.header)
	if id.UserInfo.Username != aliceInfo.Username || id.UserInfo.UID != aliceInfo.UID ||
		strings.Join(id.UserInfo.Groups, ",") != "system:authenticated,oidc:voters" ||
		id.UserInfo.Extra["configbutler.ai/claims/email"][0] != alice ||
		id.DisplayName != "Alice Example" || id.Connector != "room-pass" ||
		id.Issuer != h.issuer.URL || !id.ExpiresAt.Equal(*s.ExpiresAt) {
		t.Errorf("identity = %+v", id)
	}
	raw, _ := base64.RawURLEncoding.DecodeString(got.header.Get(IdentityHeader))
	if strings.Contains(string(raw), h.issuer.idTokens[0]) || strings.Contains(string(raw), "system:admin") {
		t.Errorf("the identity holds a token or the browser's forgery: %s", raw)
	}
	asked := f.calls()
	if len(asked) != 1 || asked[0].Method != http.MethodGet || asked[0].RequestURI != "/public/vote" {
		t.Fatalf("asked about %v", asked)
	}
}

// A write to a domain backend needs what a write to /k8s needs: the session's CSRF
// proof, from krm-foyer's origin. The ingress names the browser's method; without
// the proof the answer is the 403 /k8s would give, and no one is asked who the user is.
func TestCheckHoldsWritesToTheCSRFRules(t *testing.T) {
	h, f := checkHarness(t, LoginConfig{})
	b := h.browser()
	b.login(alice, "/")
	_, s := b.session()
	post := func(header http.Header) response {
		header.Set("X-Forwarded-Method", http.MethodPost)
		return b.do(http.MethodGet, "/auth/check?identity=true", header)
	}

	for name, tc := range map[string]struct {
		header http.Header
		reason string
	}{
		"no proof":              {http.Header{"Origin": {h.foyer.URL}}, "CSRFProofRequired"},
		"another site's":        {http.Header{"Origin": {"https://evil.example"}, csrfKey: {s.CSRFToken}}, "CrossOriginRequest"},
		"a wrong token":         {http.Header{"Origin": {h.foyer.URL}, csrfKey: {"guess"}}, "CSRFProofRequired"},
		"no origin, no fetch":   {http.Header{csrfKey: {s.CSRFToken}}, "CrossOriginRequest"},
		"a cross-site fetch":    {http.Header{"Sec-Fetch-Site": {"same-site"}, csrfKey: {s.CSRFToken}}, "CrossOriginRequest"},
		"two tokens, one right": {http.Header{"Origin": {h.foyer.URL}, csrfKey: {s.CSRFToken, "x"}}, "CSRFProofRequired"},
	} {
		got := post(tc.header)
		if got.code != http.StatusForbidden || !hasReason(got.body, tc.reason) || got.header.Get(IdentityHeader) != "" {
			t.Errorf("%s: %d %s, want 403 %s", name, got.code, got.body, tc.reason)
		}
	}
	if n := len(f.calls()); n != 0 {
		t.Fatalf("asked who the user is for %d refused writes", n)
	}

	// A method spelt any other way is a write too, not a read.
	got := b.do(http.MethodGet, "/auth/check?identity=true", http.Header{"X-Forwarded-Method": {"get"}})
	if got.code != http.StatusForbidden {
		t.Errorf("a lower-case get: %d, want the 403 of a write", got.code)
	}

	ok := post(http.Header{"Origin": {h.foyer.URL}, csrfKey: {s.CSRFToken}})
	if ok.code != http.StatusNoContent || decodeIdentity(t, ok.header).UserInfo.Username != aliceInfo.Username {
		t.Errorf("a write with proof: %d %v", ok.code, ok.header)
	}
	if asked := f.calls(); len(asked) != 1 || asked[0].Method != http.MethodPost {
		t.Errorf("asked about %v, want the POST", asked)
	}
}

// When the API server cannot say who the user is, its answer is the check's, with no
// identity: never one guessed from the token.
func TestCheckWithoutAnAnswer(t *testing.T) {
	h, f := checkHarness(t, LoginConfig{})
	f.refuse = true
	b := h.browser()
	b.login(alice, "/")
	got := b.do(http.MethodGet, "/auth/check?identity=true", nil)
	if got.code != http.StatusServiceUnavailable || got.header.Get(IdentityHeader) != "" {
		t.Errorf("%d %v", got.code, got.header)
	}
}

// An ingress that asks wrongly is told so, rather than given a guess at what it meant:
// identity=1 must not quietly be a check without identity.
func TestCheckOptions(t *testing.T) {
	h, f := checkHarness(t, LoginConfig{})
	b := h.browser()
	b.login(alice, "/")
	for name, tc := range map[string]struct {
		query  string
		header http.Header
	}{
		"identity=1":            {"identity=1", nil},
		"identity twice":        {"identity=true&identity=true", nil},
		"redirect=yes":          {"redirect=yes", nil},
		"an unknown option":     {"identity=true&user=admin", nil},
		"a broken query":        {"identity=%zz", nil},
		"two methods":           {"", http.Header{"X-Forwarded-Method": {"GET", "POST"}}},
		"an empty method":       {"", http.Header{"X-Forwarded-Method": {""}}},
		"a method with a space": {"", http.Header{"X-Forwarded-Method": {"GET POST"}}},
	} {
		got := b.do(http.MethodGet, "/auth/check?"+tc.query, tc.header)
		if got.code != http.StatusBadRequest || !hasReason(got.body, "BadRequest") || got.header.Get(IdentityHeader) != "" {
			t.Errorf("%s: %d %s, want 400", name, got.code, got.body)
		}
	}
	if n := len(f.calls()); n != 0 {
		t.Errorf("asked who the user is for %d bad checks", n)
	}
	for _, query := range []string{"", "identity=true", "redirect=true", "redirect=true&identity=true"} {
		if got := b.do(http.MethodGet, "/auth/check?"+query, nil); got.code != http.StatusNoContent {
			t.Errorf("%q: %d %s", query, got.code, got.body)
		}
	}
}

// With several clusters, each may know the user by another name. So a check that asks who
// they are says which cluster to ask, the identity says which one answered, and nobody is
// asked, or answered for, when it does not.
func TestCheckPerCluster(t *testing.T) {
	const several = "https://api.example/clusters/{cluster}"
	h, f := checkHarnessAt(t, LoginConfig{}, several)
	b := h.browser()
	b.login(alice, "/")
	for _, cluster := range []string{"team-a", "team-b"} {
		got := b.do(http.MethodGet, "/auth/check?identity=true&cluster="+cluster, http.Header{IdentityHeader: {forgedIdentity}})
		if got.code != http.StatusNoContent {
			t.Fatalf("%s: %d %s", cluster, got.code, got.body)
		}
		if id := decodeIdentity(t, got.header); id.Cluster != cluster {
			t.Errorf("an identity of %s says it is of %q", cluster, id.Cluster)
		}
	}
	if got := strings.Join(f.clusters, ","); got != "team-a,team-b" {
		t.Fatalf("asked %s", got)
	}
	// Whether a browser is signed in depends on no cluster.
	if got := b.do(http.MethodGet, "/auth/check", nil); got.code != http.StatusNoContent || got.header.Get(IdentityHeader) != "" {
		t.Errorf("the page gate: %d %v", got.code, got.header)
	}
	for query, want := range map[string]int{
		"identity=true":                                     400, // which?
		"identity=true&redirect=true":                       400,
		"identity=true&cluster=":                            400,
		"identity=true&cluster=team-a&cluster=team-b":       400,
		"identity=true&cluster=team-a&cluster=team-a":       400,
		"identity=true&cluster=team-a;cluster=team-b":       400,
		"cluster=team-a":                                    400, // asks for no identity
		"redirect=true&cluster=team-a":                      400,
		"identity=true&cluster=..":                          404,
		"identity=true&cluster=*":                           404,
		"identity=true&cluster=root:team-a":                 404,
		"identity=true&cluster=team-a%2F..":                 404,
		"identity=true&cluster=" + strings.Repeat("a", 254): 404,
	} {
		got := b.do(http.MethodGet, "/auth/check?"+query, nil)
		if got.code != want || got.header.Get(IdentityHeader) != "" || got.header.Get(interruption.Header) == "" {
			t.Errorf("%q: %d %v, want krm-foyer's %d", query, got.code, got.header, want)
		}
	}
	if n := len(f.calls()); n != 2 {
		t.Errorf("asked %d times, want nobody asked for a refused check", n)
	}

	one, _ := checkHarness(t, LoginConfig{})
	b = one.browser()
	b.login(alice, "/")
	if got := b.do(http.MethodGet, "/auth/check?identity=true&cluster=team-a", nil); got.code != http.StatusBadRequest {
		t.Errorf("one cluster, and a name: %d", got.code)
	}
	got := b.do(http.MethodGet, "/auth/check?identity=true", nil)
	if raw, _ := base64.RawURLEncoding.DecodeString(got.header.Get(IdentityHeader)); strings.Contains(string(raw), `"cluster"`) {
		t.Errorf("one cluster, and the identity names it: %s", raw)
	}
}

// ask sends a check whose target arrives byte for byte, as an ingress sends it: a client
// would clean and re-encode a URL.
func (b *browser) ask(method, target string, header http.Header) response {
	b.h.t.Helper()
	foyer, err := url.Parse(b.h.foyer.URL)
	if err != nil {
		b.h.t.Fatal(err)
	}
	r, err := http.NewRequestWithContext(b.h.t.Context(), method, b.h.foyer.URL, nil)
	if err != nil {
		b.h.t.Fatal(err)
	}
	r.URL = &url.URL{Scheme: foyer.Scheme, Host: foyer.Host, Opaque: target}
	for k, v := range header {
		r.Header[k] = v
	}
	resp, err := b.client.Do(r)
	if err != nil {
		b.h.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		b.h.t.Fatal(err)
	}
	return response{code: resp.StatusCode, header: resp.Header, body: string(body)}
}

// askedPages are what a browser may ask an ingress for: plain, hostile, and with everything the
// check itself has a meaning for.
var askedPages = []string{
	"/", "/admin/x?tab=1", "/admin/edit?name=x&tab=history", "/search?q=a%26b%3Dc%25&tag=x+y&sum=1%2B1", "/a?", "/a??b", "/a/",
	// Parameters of the page, which are not the check's or the login's.
	"/x?identity=true", "/x?redirect=true", "/x?redirect=no&identity=1", "/x?identity=true&cluster=team-b", "/x?cluster=team-b",
	"/x?return_to=//evil.example", "/x?return_to=%2Fevil&oidc.login_hint=mallory", "/x?a=b;c", "/x?a=%zz",
	"/identity=true/x", "/redirect=true/identity=true", "/x&identity=true", "/x&redirect=true?y",
	// Ways off the site.
	"//evil.example/", "///evil.example", `/\evil.example`, "//evil.example?identity=true", "/%2Fevil.example", "/%5Cevil.example", "/%2F%2Fevil.example",
	"/%09/evil.example", "/https://evil.example/", "/x?u=https://evil.example/", "/@evil.example", "/.//evil.example", "/..//evil.example",
	// Paths ServeMux, or the API's own route, would take for themselves.
	"/a//b", "/a/../b", "/a/./b", "/..", "/../..", "/../../k8s/api", "/../../../k8s/api/v1/secrets", "/../session", "/../../auth/login", "/k8s/api", "/auth/login",
	"/" + strings.Repeat("a", maxReturnTo), "/x?" + strings.Repeat("a", maxReturnTo),
}

// An ingress may append the page to the check's path rather than name it in a header, and
// ask with the browser's own method (Envoy does both). The answer is the one it would get
// the other way, for whatever page and whatever method, but that yes is a 200. So nothing in
// the page means anything to the check, and no write is ever taken for a read.
func TestAnAppendedPageIsCheckedAsAForwardedOne(t *testing.T) {
	h, f := checkHarness(t, LoginConfig{})
	in, out := h.browser(), h.browser()
	in.login(alice, "/")
	_, s := in.session()
	navigation := http.Header{"Sec-Fetch-Mode": {"navigate"}, "Sec-Fetch-Dest": {"document"}}
	proof := http.Header{"Origin": {h.foyer.URL}, csrfKey: {s.CSRFToken}}

	yes := 0
	for _, page := range askedPages {
		for _, options := range []string{"", "redirect=true", "identity=true", "redirect=true&identity=true"} {
			for name, tc := range map[string]struct {
				b      *browser
				method string
				header http.Header
			}{
				"signed out, a navigation":      {out, http.MethodGet, navigation},
				"signed out, a script":          {out, http.MethodGet, http.Header{"Sec-Fetch-Mode": {"cors"}}},
				"signed out, a write":           {out, http.MethodPost, navigation},
				"signed in":                     {in, http.MethodGet, navigation},
				"signed in, HEAD":               {in, http.MethodHead, nil},
				"a write with proof":            {in, http.MethodPost, proof},
				"a write without proof":         {in, http.MethodDelete, http.Header{"Origin": {h.foyer.URL}}},
				"a write from another origin":   {in, http.MethodPut, http.Header{"Origin": {"https://evil.example"}, csrfKey: {s.CSRFToken}}},
				"a method nobody has heard of":  {in, "BREW", nil},
				"a CORS preflight for a method": {in, http.MethodOptions, http.Header{"Origin": {"https://evil.example"}, "Access-Control-Request-Method": {"PUT"}}},
			} {
				forwarded := http.Header{forwardedMethod: {tc.method}, forwardedURI: {page}}
				appended := http.Header{}
				for k, v := range tc.header {
					forwarded[k], appended[k] = v, v
				}
				want := tc.b.ask(http.MethodGet, "/auth/check?"+options, forwarded)
				got := tc.b.ask(tc.method, "/auth/check/"+options+page, appended)
				if want.code == http.StatusNoContent {
					want.code = http.StatusOK
					yes++
				}
				if tc.method == http.MethodHead {
					want.body = "" // as HEAD's answers have none
				}
				if got.code != want.code || got.body != want.body {
					t.Errorf("%s, %q, %s: %d %.200s\nwant %d %.200s", name, options, page, got.code, got.body, want.code, want.body)
				}
				for _, k := range []string{"Location", IdentityHeader, interruption.Header, "Cache-Control", "Content-Security-Policy", "Content-Type"} {
					if g, w := strings.Join(got.header.Values(k), "|"), strings.Join(want.header.Values(k), "|"); g != w && (k != "Content-Type" || tc.method != http.MethodHead) {
						t.Errorf("%s, %q, %s: %s is %q, want %q", name, options, page, k, g, w)
					}
				}
			}
		}
	}
	// Three of the browsers are let through, whatever the page and the options.
	if want := 3 * 4 * len(askedPages); yes != want {
		t.Errorf("%d checks were a yes, want %d: the comparison compares refusals", yes, want)
	}
	if len(f.calls()) == 0 {
		t.Error("no one was asked who the user is")
	}
}

// The same without a comparison, for the traps that matter most.
func TestAnAppendedPageMeansNothingToTheCheck(t *testing.T) {
	h, f := checkHarness(t, LoginConfig{})
	b := h.browser()

	// The page is where the login returns to, and nothing it says is the check's option. A
	// page named in a header is a browser's say, as the ingress names it in the path.
	for target, returnTo := range map[string]string{
		"/auth/check/redirect=true/admin/x?tab=1":                         "/admin/x?tab=1",
		"/auth/check/redirect=true/x?redirect=no&identity=1&cluster=a":    "/x?redirect=no&identity=1&cluster=a",
		"/auth/check/redirect=true/x?return_to=//evil.example":            "/x?return_to=//evil.example",
		"/auth/check/redirect=true/search?q=a%26b%3Dc%25&tag=x+y&s=1%2B1": "/search?q=a%26b%3Dc%25&tag=x+y&s=1%2B1",
		"/auth/check/redirect=true/%2F%2Fevil.example":                    "/%2F%2Fevil.example",
		"/auth/check/redirect=true//evil.example/":                        "/",
		`/auth/check/redirect=true/\evil.example`:                         "/",
		"/auth/check/redirect=true/a/../../b":                             "/a/../../b",
	} {
		got := b.ask(http.MethodGet, target, http.Header{forwardedURI: {"/forged"}, originalURI: {"/forged"}})
		want := h.foyer.URL + "/auth/login?" + url.Values{"return_to": {returnTo}}.Encode()
		if got.code != http.StatusFound || got.header.Get("Location") != want {
			t.Errorf("%s: %d to %q, want 302 to %q", target, got.code, got.header.Get("Location"), want)
		}
	}
	if got := b.ask(http.MethodGet, "/auth/check//x?redirect=true", nil); got.code != http.StatusUnauthorized {
		t.Errorf("a page that asks for a redirect gets a %d, want the 401 of a check without one", got.code)
	}

	b.login(alice, "/")
	for _, target := range []string{"/auth/check//x?identity=true", "/auth/check/redirect=true/x?identity=true", "/auth/check/redirect=true/identity=true"} {
		got := b.ask(http.MethodGet, target, http.Header{IdentityHeader: {forgedIdentity}})
		if got.code != http.StatusOK || got.header.Values(IdentityHeader) != nil || got.body != "" {
			t.Errorf("%s: %d %v %q, want a 200 with no identity", target, got.code, got.header, got.body)
		}
	}
	if n := len(f.calls()); n != 0 {
		t.Errorf("a page had krm-foyer ask who the user is, %d times", n)
	}
}

// The check's own method is the browser's. What the browser says in X-Forwarded-Method can
// only turn a read into a write, never a write into a read.
func TestAWriteIsNeverCheckedAsARead(t *testing.T) {
	h, f := checkHarness(t, LoginConfig{})
	b := h.browser()
	b.login(alice, "/")
	const target = "/auth/check/identity=true/public/vote"
	for _, tc := range []struct {
		method string
		header []string
		want   int
	}{
		{http.MethodPost, nil, 403},
		{http.MethodPost, []string{"GET"}, 403},
		{http.MethodPost, []string{"HEAD"}, 403},
		{http.MethodDelete, []string{"GET"}, 403},
		{"get", []string{"GET"}, 403},
		{http.MethodPost, []string{"GET", "GET"}, 400},
		{http.MethodPost, []string{""}, 400},
		{http.MethodGet, []string{"POST"}, 403},
		{http.MethodHead, []string{"POST"}, 403},
		{http.MethodGet, []string{"GET"}, 200},
		{http.MethodGet, nil, 200},
	} {
		header := http.Header{"Origin": {h.foyer.URL}, "X-Http-Method-Override": {"GET"}, "X-Original-Method": {"GET"}}
		if tc.header != nil {
			header[forwardedMethod] = tc.header
		}
		before := len(f.calls())
		got := b.ask(tc.method, target, header)
		if got.code != tc.want || (got.header.Get(IdentityHeader) != "") != (tc.want == 200) {
			t.Errorf("%s with %s %q: %d %v, want %d", tc.method, forwardedMethod, tc.header, got.code, got.header, tc.want)
		}
		if asked := len(f.calls()) - before; (asked == 1) != (tc.want == 200) {
			t.Errorf("%s with %s %q: asked who the user is %d times", tc.method, forwardedMethod, tc.header, asked)
		}
	}
	// The form with its options in the query is a GET, and stays one: a write asked there
	// has no answer that could be taken for a yes.
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodOptions} {
		if got := b.ask(method, "/auth/check?identity=true", http.Header{forwardedMethod: {"GET"}}); got.code != http.StatusNotFound {
			t.Errorf("%s /auth/check: %d, want a 404", method, got.code)
		}
	}
}

// An ingress set up wrongly is told so, on every request, and lets nobody through.
func TestAnAppendedPageWithoutOptionsThatExist(t *testing.T) {
	h, f := checkHarness(t, LoginConfig{})
	b := h.browser()
	b.login(alice, "/")
	for _, target := range []string{
		// Envoy's path without options, and with them where the page's query goes.
		"/auth/check/admin/x?tab=1", "/auth/check/x", "/auth/check?redirect=true/admin/x?tab=1",
		// Its pathOverride: no page.
		"/auth/check/redirect=true", "/auth/check/redirect=true?x=/y", "/auth/check/", "/auth/check/?redirect=true/x",
		"/auth/check/redirect=yes/x", "/auth/check/identity=true&identity=true/x", "/auth/check/identity=true&user=admin/x", "/auth/check/redirect/x",
		"/auth/check/redirect=true&cluster=team-a/x", "/auth/check/identity=true&cluster=team-a/x", "/auth/check/identity=true;redirect=true/x",
		"/auth/check/../x", "/auth/check/./x", "/auth/check/../../k8s/api",
	} {
		got := b.ask(http.MethodGet, target, nil)
		if got.code != http.StatusBadRequest || !hasReason(got.body, "BadRequest") || got.header.Get(IdentityHeader) != "" {
			t.Errorf("%s: %d %s, want 400", target, got.code, got.body)
		}
	}
	// In any other spelling it is no route.
	for _, target := range []string{"/auth/%63heck/redirect=true/x", "/auth/checks/redirect=true/x"} {
		if got := b.ask(http.MethodGet, target, nil); got.code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", target, got.code)
		}
	}
	if n := len(f.calls()); n != 0 {
		t.Errorf("asked who the user is for %d bad checks", n)
	}
}

// The cluster is the ingress's to name, in the options, and never the page's.
func TestAnAppendedPagePerCluster(t *testing.T) {
	h, f := checkHarnessAt(t, LoginConfig{}, "https://api.example/clusters/{cluster}")
	b := h.browser()
	b.login(alice, "/")
	got := b.ask(http.MethodGet, "/auth/check/identity=true&cluster=team-a/x?identity=true&cluster=team-b", nil)
	if got.code != http.StatusOK || decodeIdentity(t, got.header).Cluster != "team-a" {
		t.Errorf("%d %v, want team-a's identity", got.code, got.header)
	}
	for target, want := range map[string]int{
		"/auth/check/identity=true/x?cluster=team-b":           400,
		"/auth/check/identity=true/cluster=team-b":             400,
		"/auth/check/identity=true&cluster=team-a%2Fteam-b/x":  404,
		"/auth/check/identity=true&cluster=..%2Fteam-b/x":      404,
		"/auth/check/identity=true&cluster=team-a&cluster=b/x": 400,
	} {
		if got := b.ask(http.MethodGet, target, nil); got.code != want || got.header.Get(IdentityHeader) != "" {
			t.Errorf("%s: %d %v, want %d", target, got.code, got.header, want)
		}
	}
	if got := strings.Join(f.clusters, ","); got != "team-a" {
		t.Errorf("asked %s", got)
	}
}
