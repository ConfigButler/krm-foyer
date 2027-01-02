package auth

import (
	"bytes"
	"context"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/interruption"
	"github.com/ConfigButler/krm-foyer/internal/metrics"
	"github.com/ConfigButler/krm-foyer/internal/session"
	"github.com/ConfigButler/krm-foyer/internal/sessionstore"
)

const alice = "alice@example.com"

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// harness is krm-foyer's login routes on a TLS server, an issuer, and a recorder
// of every response a browser received.
type harness struct {
	t      *testing.T
	clock  *clock
	issuer *fakeIssuer
	// auth and sessions are those of the pod that requests go to.
	auth     *Auth
	sessions *session.Manager
	keys     *session.Keys
	// absolute is the session timeout of the pods started from here on.
	absolute time.Duration
	login    LoginConfig
	// store records the sessions of the pods started from here on. Nil records none.
	store *sessionstore.Store
	// tokens is the TokenLifetime of the pods.
	tokens  time.Duration
	handler atomic.Pointer[http.Handler]
	foyer   *httptest.Server
	// logs is everything krm-foyer logged, for the leak scan.
	logs syncBuffer
	mu   sync.Mutex
	seen []seenResponse
}

// syncBuffer is a buffer handlers on several goroutines can write to.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type seenResponse struct {
	target string
	header http.Header
	body   string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := newUndiscovered(t)
	if err := h.auth.Discover(t.Context()); err != nil {
		t.Fatal(err)
	}
	return h
}

func newUndiscovered(t *testing.T) *harness {
	t.Helper()
	return newUndiscoveredWith(t, LoginConfig{})
}

// newHarnessWith is newHarness with a login configuration.
func newHarnessWith(t *testing.T, login LoginConfig) *harness {
	t.Helper()
	h := newUndiscoveredWith(t, login)
	if err := h.auth.Discover(t.Context()); err != nil {
		t.Fatal(err)
	}
	return h
}

func newUndiscoveredWith(t *testing.T, login LoginConfig) *harness {
	t.Helper()
	h := &harness{t: t, clock: &clock{t: time.Now().Truncate(time.Second)}, login: login, absolute: 8 * time.Hour}
	h.issuer = newFakeIssuer(t, h.clock.Now)
	h.foyer = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		(*h.handler.Load()).ServeHTTP(w, r)
	}))
	h.foyer.StartTLS()
	t.Cleanup(h.foyer.Close)
	h.keys = testKeys(t, sessionKey)
	h.start()
	t.Cleanup(h.scan)
	return h
}

// sessionKey and otherKey are session keys, as a deployment writes them. strangerKey is
// another deployment's.
const (
	sessionKey  = "c2Vzc2lvbi1rZXktZm9yLWtybS1mb3llci10ZXN0cyE=" //nolint:gosec // a test key
	otherKey    = "YW5vdGhlci1zZXNzaW9uLWtleS1mb3ItdGhlLXRlc3Q=" //nolint:gosec // a test key
	strangerKey = "b3RoZXItZGVwbG95bWVudHMta2V5LW5vdC1vdXJzLi4=" //nolint:gosec // a test key
)

func testKeys(t *testing.T, lines ...string) *session.Keys {
	t.Helper()
	ks, err := session.ParseKeys([]byte(strings.Join(lines, "\n")))
	if err != nil {
		t.Fatal(err)
	}
	return ks
}

// pod is one krm-foyer process.
type pod struct {
	auth     *Auth
	sessions *session.Manager
	metrics  *metrics.Metrics
	handler  http.Handler
}

// newPod starts a krm-foyer with these keys: a process that shares nothing with any other
// but the keys, the issuer and the address. Nothing is sent to it until route.
func (h *harness) newPod(keys *session.Keys) *pod {
	h.t.Helper()
	p := &pod{metrics: metrics.New()}
	var err error
	p.sessions, err = session.New(session.Config{
		Keys: keys, Origin: h.foyer.URL, AbsoluteTimeout: h.absolute, Now: h.clock.Now, Metrics: p.metrics,
		Store: h.store, TokenLifetime: h.tokens,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	issuerCA := x509.NewCertPool()
	issuerCA.AddCert(h.issuer.Certificate())
	p.auth, err = New(Config{
		PublicURL: h.foyer.URL, Issuer: h.issuer.URL, ClientID: clientID, ClientSecret: clientSecret,
		RootCAs: issuerCA, Sessions: p.sessions, Keys: keys, Now: h.clock.Now, Login: h.login, Metrics: p.metrics,
		Logger: slog.New(slog.NewJSONHandler(&h.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		h.t.Fatal(err)
	}
	p.handler = p.auth.Handler()
	return p
}

// route sends every request from here on to p, as a Service may at any moment.
func (h *harness) route(p *pod) {
	h.auth, h.sessions = p.auth, p.sessions
	h.handler.Store(&p.handler)
}

// pod is newPod with the keys written as a deployment writes them, ready to sign in.
func (h *harness) pod(keys ...string) *pod {
	h.t.Helper()
	p := h.newPod(testKeys(h.t, keys...))
	if err := p.auth.Discover(h.t.Context()); err != nil {
		h.t.Fatal(err)
	}
	return p
}

// start starts krm-foyer, or starts it again, with h.keys.
func (h *harness) start() {
	h.t.Helper()
	h.route(h.newPod(h.keys))
}

// restart replaces krm-foyer with a new process with these keys, and discovers the
// issuer again.
func (h *harness) restart(keys *session.Keys) {
	h.t.Helper()
	h.keys = keys
	h.start()
	if err := h.auth.Discover(h.t.Context()); err != nil {
		h.t.Fatal(err)
	}
}

// browser is a cookie jar over TLS that does not follow redirects, so each test
// sees every answer.
type browser struct {
	h      *harness
	jar    *cookiejar.Jar
	client *http.Client
}

func (h *harness) browser() *browser {
	jar, err := cookiejar.New(nil)
	if err != nil {
		h.t.Fatal(err)
	}
	return &browser{h: h, jar: jar, client: &http.Client{
		Jar:           jar,
		Transport:     recorder{h: h, next: h.foyer.Client().Transport},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// recorder keeps a copy of every response krm-foyer sent, for the leak scan.
type recorder struct {
	h    *harness
	next http.RoundTripper
}

func (rec recorder) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := rec.next.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	rec.h.mu.Lock()
	rec.h.seen = append(rec.h.seen, seenResponse{r.URL.String(), resp.Header.Clone(), string(body)})
	rec.h.mu.Unlock()
	return resp, nil
}

type response struct {
	code   int
	header http.Header
	body   string
}

func (b *browser) do(method, target string, header http.Header) response {
	b.h.t.Helper()
	if strings.HasPrefix(target, "/") {
		target = b.h.foyer.URL + target
	}
	r, err := http.NewRequestWithContext(context.Background(), method, target, nil)
	if err != nil {
		b.h.t.Fatal(err)
	}
	for k, v := range header {
		r.Header[k] = v
	}
	resp, err := b.client.Do(r)
	if err != nil {
		b.h.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return response{resp.StatusCode, resp.Header, string(body)}
}

func (b *browser) get(target string) response { return b.do(http.MethodGet, target, nil) }

// startLogin opens /auth/login and returns where it sent the browser.
func (b *browser) startLogin(returnTo string) string {
	b.h.t.Helper()
	target := "/auth/login"
	if returnTo != "" {
		target += "?" + url.Values{"return_to": {returnTo}}.Encode()
	}
	resp := b.get(target)
	if resp.code != http.StatusFound {
		b.h.t.Fatalf("GET %s = %d %s", target, resp.code, resp.body)
	}
	return resp.header.Get("Location")
}

// login walks the whole flow as user and returns the callback's answer.
func (b *browser) login(user, returnTo string) response {
	b.h.t.Helper()
	return b.get(b.h.issuer.authorize(b.startLogin(returnTo), user))
}

func (b *browser) cookie(name string) string {
	u, _ := url.Parse(b.h.foyer.URL)
	for _, c := range b.jar.Cookies(u) {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}

// loginCookies are the browser's logins in progress, by cookie name.
func (b *browser) loginCookies() map[string]string {
	u, _ := url.Parse(b.h.foyer.URL)
	m := map[string]string{}
	for _, c := range b.jar.Cookies(u) {
		if strings.HasPrefix(c.Name, transactionCookiePrefix) {
			m[c.Name] = c.Value
		}
	}
	return m
}

func (b *browser) session() (int, sessionState) {
	b.h.t.Helper()
	resp := b.get("/auth/session")
	var s sessionState
	if err := json.Unmarshal([]byte(resp.body), &s); err != nil {
		b.h.t.Fatalf("/auth/session answered %d %q", resp.code, resp.body)
	}
	return resp.code, s
}

func assertLoginError(t *testing.T, resp response, status int, reason string) {
	t.Helper()
	if resp.code != status || !strings.Contains(resp.body, "<code>"+reason+"</code>") {
		t.Fatalf("answered %d, want %d with reason %s:\n%s", resp.code, status, reason, resp.body)
	}
	if !strings.HasPrefix(resp.header.Get("Content-Type"), "text/html") || resp.header.Get("Cache-Control") != "no-store" ||
		!strings.Contains(resp.header.Get("Content-Security-Policy"), "default-src 'none'") {
		t.Errorf("error page headers: %v", resp.header)
	}
	for _, c := range resp.header.Values("Set-Cookie") {
		if strings.HasPrefix(c, session.CookieName+"=") && !strings.HasPrefix(c, session.CookieName+"=;") {
			t.Errorf("a refused login set a session cookie: %s", c)
		}
	}
}

// keySecrets are the session keys of these tests, and the login keys derived from them, in
// every spelling a response or a log line could give them. They are derived here again,
// with no code of what is tested.
var keySecrets = sync.OnceValue(func() map[string]string {
	secrets := map[string]string{}
	add := func(key []byte, what string) {
		for _, spelling := range []string{
			string(key), base64.StdEncoding.EncodeToString(key), base64.RawStdEncoding.EncodeToString(key),
			base64.RawURLEncoding.EncodeToString(key), hex.EncodeToString(key), strings.Trim(fmt.Sprintf("%d", key), "[]"),
		} {
			secrets[spelling] = what
		}
	}
	for _, line := range []string{sessionKey, otherKey, strangerKey} {
		key, err := base64.StdEncoding.DecodeString(line)
		if err != nil {
			panic(err)
		}
		add(key, "a session key")
		for _, purpose := range []string{"session cookie", "login cookie"} {
			derived, err := hkdf.Key(sha256.New, key, nil, "krm-foyer "+purpose+" v1 encryption", 32)
			if err != nil {
				panic(err)
			}
			add(derived, "the key of a "+purpose)
		}
	}
	return secrets
})

// scan runs after every test: no response a browser received and no line krm-foyer
// logged holds an ID token, an access token, the client secret, an authorization
// code, a PKCE verifier or a key anywhere, not even in a cookie's decoded bytes, and
// a session or login cookie appears only in the Set-Cookie that issues it. The cookies
// are secrets sealed; nothing is exempt from the scan for being a Set-Cookie.
func (h *harness) scan() {
	h.issuer.mu.Lock()
	secrets := maps.Clone(keySecrets())
	secrets[clientSecret] = "the client secret"
	for _, tok := range h.issuer.idTokens {
		secrets[tok] = "an ID token"
		// The signature alone identifies a token, and survives truncation.
		secrets[tok[strings.LastIndexByte(tok, '.')+1:]] = "an ID token's signature"
	}
	for _, tok := range h.issuer.accessTokens {
		secrets[tok] = "an access token"
	}
	for _, v := range h.issuer.verifiers {
		if v != "" {
			secrets[v] = "a PKCE verifier"
		}
	}
	for _, c := range h.issuer.issuedCodes {
		secrets[c] = "an authorization code"
	}
	h.issuer.mu.Unlock()

	h.mu.Lock()
	defer h.mu.Unlock()
	sealed := map[string]string{} // the cookies krm-foyer set, by value, each with its name
	for _, r := range h.seen {
		for _, c := range r.header.Values("Set-Cookie") {
			name, v, _ := strings.Cut(c, "=")
			if v, _, _ = strings.Cut(v, ";"); v != "" && (name == session.CookieName || strings.HasPrefix(name, transactionCookiePrefix)) {
				sealed[v] = name
			}
		}
	}
	for value, name := range sealed {
		raw, err := base64.RawURLEncoding.DecodeString(value)
		if err != nil {
			h.t.Errorf("the cookie %s is not base64url: %v", name, err)
		}
		for secret, what := range secrets {
			if bytes.Contains(raw, []byte(secret)) {
				h.t.Errorf("%s is in the cookie %s unsealed", what, name)
			}
		}
	}
	for _, r := range h.seen {
		for secret, what := range secrets {
			if strings.Contains(r.body, secret) || headerContains(r.header, secret, "") {
				h.t.Errorf("%s reached the browser in the answer to %s", what, r.target)
			}
		}
		for value, name := range sealed {
			if strings.Contains(r.body, value) || headerContains(r.header, value, name+"="+value+";") {
				h.t.Errorf("the value of %s reached the browser outside its Set-Cookie, in the answer to %s", name, r.target)
			}
		}
	}
	logs := h.logs.String()
	for secret, what := range secrets {
		if strings.Contains(logs, secret) {
			h.t.Errorf("%s was logged:\n%s", what, logs)
		}
	}
	for value, name := range sealed {
		if strings.Contains(logs, value) {
			h.t.Errorf("the value of %s was logged:\n%s", name, logs)
		}
	}
}

// headerContains reports whether s appears in any header field, apart from a
// Set-Cookie field starting with allowed.
func headerContains(h http.Header, s, allowed string) bool {
	for k, vs := range h {
		for _, v := range vs {
			if allowed != "" && k == "Set-Cookie" && strings.HasPrefix(v, allowed) {
				continue
			}
			if strings.Contains(k, s) || strings.Contains(v, s) {
				return true
			}
		}
	}
	return false
}

// A login: the browser goes to the issuer with PKCE, state and nonce, comes back,
// gets an opaque session cookie and lands on the path it asked for.
func TestLogin(t *testing.T) {
	h := newHarness(t)
	b := h.browser()

	location := b.startLogin("/apps/coffee?view=list")
	q, _ := url.Parse(location)
	if got := q.Query().Get("redirect_uri"); got != h.foyer.URL+"/auth/callback" {
		t.Errorf("redirect_uri = %q", got)
	}
	if got := q.Query().Get("scope"); got != "openid email profile" {
		t.Errorf("scope = %q; no offline_access while there is no refresh", got)
	}
	if q.Query().Get("code_challenge") == "" || q.Query().Get("state") == q.Query().Get("nonce") {
		t.Errorf("authorization request %v", q.Query())
	}

	resp := b.get(h.issuer.authorize(location, alice))
	if resp.code != http.StatusSeeOther || resp.header.Get("Location") != "/apps/coffee?view=list" {
		t.Fatalf("callback answered %d, Location %q:\n%s", resp.code, resp.header.Get("Location"), resp.body)
	}
	if n := len(b.loginCookies()); n != 0 {
		t.Errorf("%d login cookies outlived the callback", n)
	}
	if b.cookie(session.CookieName) == "" {
		t.Fatal("no session cookie")
	}

	code, s := b.session()
	if code != http.StatusOK || !s.Authenticated || s.Email != alice || s.Issuer != h.issuer.URL ||
		s.Subject != "sub-"+alice || s.CSRFToken == "" || s.CSRFHeader != session.CSRFHeader || s.ExpiresAt == nil {
		t.Fatalf("/auth/session = %d %+v", code, s)
	}
	// The token's expiry ends the session before the absolute timeout does.
	if !s.ExpiresAt.Equal(h.clock.Now().Add(time.Hour)) {
		t.Errorf("expiresAt = %v, want the token's expiry", s.ExpiresAt)
	}

	// The session holds the ID token the issuer issued, for the proxy.
	stored, err := h.sessions.Lookup(cookieRequest(b))
	if err != nil || stored.IDToken != h.issuer.idTokens[0] {
		t.Fatalf("stored session %+v, %v", stored, err)
	}
}

func cookieRequest(b *browser) *http.Request {
	r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, b.h.foyer.URL+"/k8s/api", nil)
	r.AddCookie(&http.Cookie{Name: session.CookieName, Value: b.cookie(session.CookieName)}) //nolint:gosec // a request cookie has no attributes
	return r
}

// The login cookie is host-only, Secure, HttpOnly and Lax, and lasts as long as a
// login may take.
func TestTransactionCookie(t *testing.T) {
	h := newHarness(t)
	resp := h.browser().get("/auth/login")
	cookies := (&http.Response{Header: resp.header}).Cookies()
	if len(cookies) != 1 {
		t.Fatalf("login set %v", cookies)
	}
	c := cookies[0]
	if !strings.HasPrefix(c.Name, transactionCookiePrefix) || !strings.HasPrefix(c.Name, "__Host-") || !c.Secure || !c.HttpOnly ||
		c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Domain != "" || c.MaxAge != 600 {
		t.Errorf("login cookie %+v", c)
	}
	if resp.header.Get("Cache-Control") != "no-store" {
		t.Error("the redirect to the issuer may be cached")
	}
}

// Login CSRF: an attacker starts a login, and sends the victim's browser to the
// callback with the attacker's code and state. The victim must not end up signed in
// as the attacker, with or without a login of their own in progress.
func TestCallbackIsBoundToTheBrowser(t *testing.T) {
	h := newHarness(t)
	attacker, victim := h.browser(), h.browser()
	callback := h.issuer.authorize(attacker.startLogin("/"), "mallory@example.com")

	assertLoginError(t, victim.get(callback), http.StatusBadRequest, "login-not-in-progress")
	if victim.cookie(session.CookieName) != "" {
		t.Fatal("the victim got a session")
	}

	own := victim.startLogin("/")
	assertLoginError(t, victim.get(callback), http.StatusBadRequest, "login-not-in-progress")
	if victim.cookie(session.CookieName) != "" {
		t.Fatal("the victim got a session")
	}
	if n := h.issuer.exchanged(); n != 0 {
		t.Errorf("%d codes were redeemed for a callback that did not belong", n)
	}
	// The attacker's callback did not use up the victim's own login.
	if resp := victim.get(h.issuer.authorize(own, alice)); resp.code != http.StatusSeeOther {
		t.Fatalf("the victim's own login then answered %d", resp.code)
	}
}

// One browser may have several logins in progress, as when two tabs find their
// session gone at once: each callback finishes its own login, in any order.
func TestLoginsInProgressInOneBrowser(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	first, second := b.startLogin("/first"), b.startLogin("/second")
	if n := len(b.loginCookies()); n != 2 {
		t.Fatalf("%d login cookies for two logins", n)
	}
	for _, c := range []struct{ location, returnTo string }{{second, "/second"}, {first, "/first"}} {
		resp := b.get(h.issuer.authorize(c.location, alice))
		if resp.code != http.StatusSeeOther || resp.header.Get("Location") != c.returnTo {
			t.Fatalf("callback for %s: %d %q\n%s", c.returnTo, resp.code, resp.header.Get("Location"), resp.body)
		}
	}
	if n := len(b.loginCookies()); n != 0 {
		t.Errorf("%d login cookies left", n)
	}
}

// A browser keeps at most maxBrowserTransactions logins in progress, the newest:
// every one is a cookie on every request.
func TestLoginsInProgressPerBrowserAreBounded(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	var locations []string
	for range maxBrowserTransactions + 2 {
		locations = append(locations, b.startLogin("/"))
		h.clock.Advance(time.Second) // so that newest is well defined
	}
	if n := len(b.loginCookies()); n != maxBrowserTransactions {
		t.Fatalf("%d login cookies, want %d", n, maxBrowserTransactions)
	}
	assertLoginError(t, b.get(h.issuer.authorize(locations[0], alice)), http.StatusBadRequest, "login-not-in-progress")
	if resp := b.get(h.issuer.authorize(locations[len(locations)-1], alice)); resp.code != http.StatusSeeOther {
		t.Fatalf("the newest login answered %d", resp.code)
	}
}

// A callback is used once: the browser's login cookie goes with it. Replayed with
// that cookie put back, which takes the browser itself, the code is the issuer's to
// refuse, being single use, and no session starts.
func TestCallbackIsSingleUse(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	location := b.startLogin("/")
	txn := b.loginCookies()
	callback := h.issuer.authorize(location, alice)
	if resp := b.get(callback); resp.code != http.StatusSeeOther {
		t.Fatalf("first callback: %d", resp.code)
	}
	assertLoginError(t, b.get(callback), http.StatusBadRequest, "login-not-in-progress")

	replay := h.browser()
	u, _ := url.Parse(h.foyer.URL)
	for name, value := range txn {
		replay.jar.SetCookies(u, []*http.Cookie{{Name: name, Value: value}}) //nolint:gosec // a request cookie has no attributes
	}
	assertLoginError(t, replay.get(callback), http.StatusBadGateway, "token-exchange-failed")
	if replay.cookie(session.CookieName) != "" {
		t.Fatal("the replay got a session")
	}
	if n := h.issuer.exchanged(); n != 1 {
		t.Errorf("the code was redeemed %d times", n)
	}
}

// A refused callback uses its login up too. One with a state of no login in this
// browser is refused without touching the logins that are.
func TestRefusedCallbackEndsTheTransaction(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	callback := h.issuer.authorize(b.startLogin("/"), alice)
	with := func(key, value string) string {
		u, _ := url.Parse(callback)
		q := u.Query()
		q.Set(key, value)
		u.RawQuery = q.Encode()
		return u.String()
	}
	assertLoginError(t, b.get(with("state", "guess")), http.StatusBadRequest, "login-not-in-progress")
	assertLoginError(t, b.get(with("code", "wrong")), http.StatusBadGateway, "token-exchange-failed")
	assertLoginError(t, b.get(callback), http.StatusBadRequest, "login-not-in-progress")
}

// A login cookie krm-foyer did not seal, or sealed for another login, is no login.
func TestForgedLoginCookie(t *testing.T) {
	h := newHarness(t)
	victim, attacker := h.browser(), h.browser()
	attacker.startLogin("/")
	var sealed string
	for _, v := range attacker.loginCookies() {
		sealed = v
	}
	location := victim.startLogin("/")
	callback := h.issuer.authorize(location, alice)
	name := ""
	for n := range victim.loginCookies() {
		name = n
	}
	u, _ := url.Parse(h.foyer.URL)
	for _, value := range []string{sealed, sealed[:len(sealed)-2] + "AA", "", "%%%", "AAAA"} {
		forged := h.browser()
		forged.jar.SetCookies(u, []*http.Cookie{{Name: name, Value: value}}) //nolint:gosec // a request cookie has no attributes
		assertLoginError(t, forged.get(callback), http.StatusBadRequest, "login-not-in-progress")
	}
	if n := h.issuer.exchanged(); n != 0 {
		t.Errorf("%d codes were redeemed", n)
	}
}

// Every malformed callback is refused before a code is redeemed.
func TestMalformedCallbacks(t *testing.T) {
	for name, edit := range map[string]func(q url.Values){
		"no state":    func(q url.Values) { q.Del("state") },
		"empty state": func(q url.Values) { q.Set("state", "") },
		"two states":  func(q url.Values) { q.Add("state", q.Get("state")) },
		"no code":     func(q url.Values) { q.Del("code") },
		"empty code":  func(q url.Values) { q.Set("code", "") },
		"two codes":   func(q url.Values) { q.Add("code", "other") },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			b := h.browser()
			u, _ := url.Parse(h.issuer.authorize(b.startLogin("/"), alice))
			q := u.Query()
			edit(q)
			u.RawQuery = q.Encode()
			resp := b.get(u.String())
			if resp.code != http.StatusBadRequest || h.issuer.exchanged() != 0 {
				t.Fatalf("answered %d after %d exchanges", resp.code, h.issuer.exchanged())
			}
		})
	}
}

// Two login cookies: krm-foyer cannot tell which login this callback belongs to.
func TestTwoLoginCookies(t *testing.T) {
	h := newHarness(t)
	a, b := h.browser(), h.browser()
	a.startLogin("/")
	callback := h.issuer.authorize(b.startLogin("/"), alice)
	var name, value, other string
	for n, v := range b.loginCookies() {
		name, value = n, v
	}
	for _, v := range a.loginCookies() {
		other = v
	}
	header := http.Header{"Cookie": {name + "=" + other + "; " + name + "=" + value}}
	assertLoginError(t, h.browser().do(http.MethodGet, callback, header), http.StatusBadRequest, "login-not-in-progress")
	if h.issuer.exchanged() != 0 {
		t.Error("a code was redeemed")
	}
}

// A login left at the issuer for longer than ten minutes is over.
func TestTransactionExpires(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	callback := h.issuer.authorize(b.startLogin("/"), alice)
	h.clock.Advance(transactionLifetime)
	assertLoginError(t, b.get(callback), http.StatusBadRequest, "login-not-in-progress")
}

// The issuer's answer is checked: whatever comes back from the token endpoint, a
// session starts only with an ID token from the configured issuer, for this client,
// unexpired, signed by the issuer's key and carrying this login's nonce.
func TestTokenResponseIsVerified(t *testing.T) {
	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		misbehave func(*fakeIssuer)
		status    int
		reason    string
	}{
		"code refused":         {func(f *fakeIssuer) { f.refuseCodes = true }, http.StatusBadGateway, "token-exchange-failed"},
		"no ID token":          {func(f *fakeIssuer) { f.omitIDToken = true }, http.StatusBadGateway, "id-token-invalid"},
		"another nonce":        {tamper(func(c map[string]any) { c["nonce"] = "other" }), http.StatusBadGateway, "nonce-mismatch"},
		"no nonce":             {tamper(func(c map[string]any) { delete(c, "nonce") }), http.StatusBadGateway, "nonce-mismatch"},
		"another audience":     {tamper(func(c map[string]any) { c["aud"] = "other-app" }), http.StatusBadGateway, "id-token-invalid"},
		"audience list":        {tamper(func(c map[string]any) { c["aud"] = []string{"other-app"} }), http.StatusBadGateway, "id-token-invalid"},
		"another issuer":       {tamper(func(c map[string]any) { c["iss"] = "https://evil.example" }), http.StatusBadGateway, "id-token-invalid"},
		"expired":              {tamper(func(c map[string]any) { c["exp"] = time.Now().Add(-time.Minute).Unix() }), http.StatusBadGateway, "id-token-invalid"},
		"no expiry":            {tamper(func(c map[string]any) { delete(c, "exp") }), http.StatusBadGateway, "id-token-invalid"},
		"signed by a stranger": {func(f *fakeIssuer) { f.signWith = otherKey }, http.StatusBadGateway, "id-token-invalid"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			tc.misbehave(h.issuer)
			b := h.browser()
			assertLoginError(t, b.login(alice, "/"), tc.status, tc.reason)
			if b.cookie(session.CookieName) != "" {
				t.Fatal("a session cookie was set")
			}
			if code, _ := b.session(); code != http.StatusUnauthorized {
				t.Fatalf("/auth/session = %d", code)
			}
		})
	}
}

// An issuer that refuses the token request by repeating it, in any part of its
// error, has its refusal logged by status and error code only. The request held the
// client secret, the code and the PKCE verifier; the scan after each case looks for
// them in the log.
func TestTokenErrorIsNotLogged(t *testing.T) {
	jsonError := func(status int, body map[string]string) func(http.ResponseWriter, string) {
		return func(w http.ResponseWriter, _ string) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(body)
		}
	}
	for name, tc := range map[string]struct {
		echo func(w http.ResponseWriter, request string)
		// logged are fields the log line must still carry, as JSON.
		logged []string
	}{
		"in error_description": {
			func(w http.ResponseWriter, req string) {
				jsonError(http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": req})(w, req)
			},
			[]string{`"issuer_status":400`, `"issuer_error":"invalid_grant"`},
		},
		"in error_uri": {
			func(w http.ResponseWriter, req string) {
				jsonError(http.StatusBadRequest, map[string]string{"error": "invalid_client", "error_uri": "https://issuer.example/e?" + url.QueryEscape(req)})(w, req)
			},
			[]string{`"issuer_status":400`, `"issuer_error":"invalid_client"`},
		},
		"as the error code": {
			func(w http.ResponseWriter, req string) {
				jsonError(http.StatusBadRequest, map[string]string{"error": req})(w, req)
			},
			[]string{`"issuer_status":400`, `"issuer_error":"unknown"`},
		},
		"in a body with no error code": {
			func(w http.ResponseWriter, req string) {
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, req) //nolint:gosec // the fake issuer echoing its request is the point
			},
			[]string{`"issuer_status":500`, `"issuer_error":"none"`},
		},
		"in a success that is not one": {
			func(w http.ResponseWriter, req string) {
				jsonError(http.StatusOK, map[string]string{"token_type": req})(w, req)
			},
			[]string{`"cause":"invalid-response"`},
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.issuer.echo = tc.echo
			assertLoginError(t, h.browser().login(alice, "/"), http.StatusBadGateway, "token-exchange-failed")
			logs := h.logs.String()
			for _, field := range append(tc.logged, `"msg":"token exchange failed"`) {
				if !strings.Contains(logs, field) {
					t.Errorf("the log has no %s:\n%s", field, logs)
				}
			}
		})
	}
}

// An ID token the verifier refuses is logged by cause only. The verifier's errors quote
// the token's claims and the issuer's key-set response, which hold whatever the issuer
// put there; here that is the client secret, and the scan after each case looks for it.
func TestIDTokenErrorIsNotLogged(t *testing.T) {
	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		misbehave func(*fakeIssuer)
		cause     string
	}{
		"in the audience":      {tamper(func(c map[string]any) { c["aud"] = clientSecret }), "audience-mismatch"},
		"in an audience list":  {tamper(func(c map[string]any) { c["aud"] = []string{"other-app", clientSecret} }), "audience-mismatch"},
		"in the issuer":        {tamper(func(c map[string]any) { c["iss"] = "https://" + clientSecret }), "issuer-mismatch"},
		"in the key set":       {func(f *fakeIssuer) { f.failKeys = clientSecret }, "keys-unavailable"},
		"expired":              {tamper(func(c map[string]any) { c["exp"] = time.Now().Add(-time.Minute).Unix() }), "expired"},
		"not yet valid":        {tamper(func(c map[string]any) { c["nbf"] = time.Now().Add(time.Hour).Unix() }), "not-yet-valid"},
		"signed by a stranger": {func(f *fakeIssuer) { f.signWith = otherKey }, "signature"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			tc.misbehave(h.issuer)
			assertLoginError(t, h.browser().login(alice, "/"), http.StatusBadGateway, "id-token-invalid")
			logs := h.logs.String()
			for _, field := range []string{`"msg":"ID token refused"`, `"cause":"` + tc.cause + `"`} {
				if !strings.Contains(logs, field) {
					t.Errorf("the log has no %s:\n%s", field, logs)
				}
			}
		})
	}
}

// An issuer that cannot be reached for the token request is logged as such.
func TestTokenEndpointUnreachable(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	callback := h.issuer.authorize(b.startLogin("/"), alice)
	h.issuer.Close()
	assertLoginError(t, b.get(callback), http.StatusBadGateway, "token-exchange-failed")
	if logs := h.logs.String(); !strings.Contains(logs, `"cause":"unreachable"`) {
		t.Errorf("the log does not say the issuer was unreachable:\n%s", logs)
	}
}

func tamper(f func(map[string]any)) func(*fakeIssuer) {
	return func(i *fakeIssuer) { i.tamper = f }
}

// A login that does not end at a local path is refused before the issuer is
// involved, and an accepted one comes back to exactly that path.
func TestReturnPath(t *testing.T) {
	h := newHarness(t)
	for _, p := range []string{
		"https://evil.example/", "//evil.example", "///evil.example", "////evil.example", "//", "/\\evil.example", "\\\\evil.example", "/\t/evil.example",
		"/\n/evil.example", " /x", "/x y", "evil.example", "javascript:alert(1)", "http:/evil.example",
		"/caf\u00e9", "/" + strings.Repeat("a", maxReturnTo),
	} {
		resp := h.browser().get("/auth/login?" + url.Values{"return_to": {p}}.Encode())
		assertLoginError(t, resp, http.StatusBadRequest, "return-path-not-local")
		if resp.header.Get("Set-Cookie") != "" {
			t.Errorf("return_to %q started a login", p)
		}
	}
	// Two return_to parameters: which one would be checked, and which one used?
	assertLoginError(t, h.browser().get("/auth/login?return_to=/a&return_to=//evil.example"),
		http.StatusBadRequest, "return-path-not-local")

	for _, p := range []string{"/", "/a/b?c=d&e=%2F%2Fx", "/%2F%2Fevil.example", "/a#frag", "/a/../b", "/a//b/", "/a/./b"} {
		b := h.browser()
		if loc := b.login(alice, p).header.Get("Location"); loc != p {
			t.Errorf("return_to %q came back as %q", p, loc)
		}
	}
	if loc := h.browser().login(alice, "").header.Get("Location"); loc != "/" {
		t.Errorf("no return_to came back as %q", loc)
	}
}

// An error from the issuer is shown by its code only. The rest of the callback is
// anyone's text, and is not repeated on krm-foyer's origin.
func TestIssuerError(t *testing.T) {
	h := newHarness(t)
	for code, shown := range map[string]string{"access_denied": "access_denied", "<b>made-up</b>": "unknown"} {
		b := h.browser()
		u, _ := url.Parse(b.startLogin("/back"))
		callback := u.Query().Get("redirect_uri") + "?" + url.Values{
			"error": {code}, "error_description": {"<a href=//evil.example>Call 555-0100</a>"},
			"state": {u.Query().Get("state")},
		}.Encode()
		resp := b.get(callback)
		assertLoginError(t, resp, http.StatusBadRequest, "issuer-refused")
		if !strings.Contains(resp.body, "<code>"+shown+"</code>") || strings.Contains(resp.body, "555-0100") ||
			strings.Contains(resp.body, "made-up") {
			t.Errorf("error page for %q:\n%s", code, resp.body)
		}
		if !strings.Contains(resp.body, `href="/auth/login?return_to=%2Fback"`) {
			t.Errorf("no way to try again:\n%s", resp.body)
		}
	}
}

// An error answer is only shown for the login it belongs to: with another state it
// is no login in progress, and the login that is stays.
func TestIssuerErrorNeedsTheState(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	location := b.startLogin("/")
	u, _ := url.Parse(location)
	callback := u.Query().Get("redirect_uri") + "?" + url.Values{"error": {"access_denied"}, "state": {"forged"}}.Encode()
	assertLoginError(t, b.get(callback), http.StatusBadRequest, "login-not-in-progress")
	if resp := b.get(h.issuer.authorize(location, alice)); resp.code != http.StatusSeeOther {
		t.Fatalf("the login in progress then answered %d", resp.code)
	}
}

// Logging in again starts a new session, with a new CSRF token. The previous cookie
// is not revoked: a copy of it is the session it was until it expires. That is the
// limit of sessions kept in cookies, recorded here.
func TestLoginAgainStartsANewSession(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	b.login(alice, "/")
	first := b.cookie(session.CookieName)
	_, before := b.session()
	b.login(alice, "/")
	_, after := b.session()
	if second := b.cookie(session.CookieName); second == first || second == "" || after.CSRFToken == before.CSRFToken {
		t.Fatal("the session did not change")
	}
	old := h.browser()
	old.setSession(first)
	if code, s := old.session(); code != http.StatusOK || s.CSRFToken != before.CSRFToken {
		t.Fatalf("a copy of the previous cookie answers %d: this test records that it stays a session", code)
	}
}

// setSession puts a session cookie in b, as a copy of someone's would be.
func (b *browser) setSession(value string) {
	u, _ := url.Parse(b.h.foyer.URL)
	b.jar.SetCookies(u, []*http.Cookie{{Name: session.CookieName, Value: value, Path: "/"}}) //nolint:gosec // a request cookie has no attributes
}

// A restart, with the same keys, keeps every session: the same user, CSRF token and
// end, from the cookie alone. A login in progress is finished after it, and comes back
// to the page it was for.
func TestRestart(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	b.login(alice, "/")
	_, before := b.session()
	pending := h.browser()
	location := pending.startLogin("/after")

	h.clock.Advance(transactionLifetime - time.Second)
	h.restart(h.keys)

	code, after := b.session()
	if code != http.StatusOK || after.CSRFToken != before.CSRFToken || !after.ExpiresAt.Equal(*before.ExpiresAt) ||
		after.Subject != before.Subject || after.Email != before.Email {
		t.Fatalf("after a restart /auth/session = %d %+v, was %+v", code, after, before)
	}
	// Its CSRF proof still works, here on logout.
	if resp := b.do(http.MethodPost, "/auth/logout", http.Header{"Origin": {h.foyer.URL}, session.CSRFHeader: {after.CSRFToken}}); resp.code != http.StatusNoContent {
		t.Fatalf("logout with the proof from before the restart: %d", resp.code)
	}

	resp := pending.get(h.issuer.authorize(location, alice))
	if resp.code != http.StatusSeeOther || resp.header.Get("Location") != "/after" {
		t.Fatalf("the login in progress answered %d, Location %q:\n%s", resp.code, resp.header.Get("Location"), resp.body)
	}
	if code, s := pending.session(); code != http.StatusOK || s.Email != alice {
		t.Fatalf("after it, /auth/session = %d %+v", code, s)
	}
}

// Keys: a restart with the new key behind the old one, and then in front of it, keeps every
// session, and the second seals new ones with the new key; once the old key is gone, its
// sessions are gone too, and krm-foyer asks for a login.
func TestRestartRotatingKeys(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	b.login(alice, "/")

	for _, keys := range [][]string{{sessionKey, otherKey}, {otherKey, sessionKey}} {
		h.restart(testKeys(t, keys...))
		if code, _ := b.session(); code != http.StatusOK {
			t.Fatalf("during the overlap: %d", code)
		}
	}
	fresh := h.browser()
	fresh.login(alice, "/")

	h.restart(testKeys(t, otherKey))
	if code, _ := b.session(); code != http.StatusUnauthorized {
		t.Fatalf("a cookie of a removed key answers %d", code)
	}
	if code, _ := fresh.session(); code != http.StatusOK {
		t.Fatalf("a cookie of the remaining key answers %d", code)
	}

	// Another deployment's keys open none of these sessions.
	h.restart(testKeys(t, strangerKey))
	if code, _ := fresh.session(); code != http.StatusUnauthorized {
		t.Fatalf("a cookie of another deployment's key answers %d", code)
	}
}

// A token too large for the cookie ends the login with a reason, and no cookie: the
// token is never cut short, split or kept on the server.
func TestTokenTooLargeForACookie(t *testing.T) {
	h := newHarness(t)
	h.issuer.mu.Lock()
	h.issuer.tamper = func(claims map[string]any) {
		groups := make([]string, 200)
		for i := range groups {
			groups[i] = fmt.Sprintf("a-rather-long-group-name-%03d", i)
		}
		claims["groups"] = groups
	}
	h.issuer.mu.Unlock()
	b := h.browser()
	assertLoginError(t, b.login(alice, "/"), http.StatusBadGateway, "session-too-large")
	if b.cookie(session.CookieName) != "" {
		t.Error("a session cookie was set")
	}
}

// /auth/session without a session: 401, with nothing but that, and never cached.
func TestSessionWithoutOne(t *testing.T) {
	h := newHarness(t)
	resp := h.browser().get("/auth/session")
	if resp.code != http.StatusUnauthorized || strings.TrimSpace(resp.body) != `{"authenticated":false}` ||
		resp.header.Get("Cache-Control") != "no-store" || resp.header.Get("Content-Type") != "application/json" {
		t.Fatalf("%d %v %s", resp.code, resp.header, resp.body)
	}
}

// Logout needs the same proof as any mutation, so another site cannot sign the user
// out; with it, the cookie is cleared. A copy of the cookie is not revoked: it is the
// session until it expires, the deliberate limit this test records.
func TestLogout(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	b.login(alice, "/")
	_, s := b.session()
	id := b.cookie(session.CookieName)
	proof := http.Header{"Origin": {h.foyer.URL}, session.CSRFHeader: {s.CSRFToken}}

	for name, header := range map[string]http.Header{
		"no proof":       {"Origin": {h.foyer.URL}},
		"wrong proof":    {"Origin": {h.foyer.URL}, session.CSRFHeader: {"guess"}},
		"another origin": {"Origin": {"https://evil.example"}, session.CSRFHeader: {s.CSRFToken}},
		"no origin":      {session.CSRFHeader: {s.CSRFToken}},
	} {
		resp := b.do(http.MethodPost, "/auth/logout", header)
		if resp.code != http.StatusForbidden || !strings.Contains(resp.body, `"kind":"Status"`) {
			t.Errorf("%s: %d %s", name, resp.code, resp.body)
		}
		if got := resp.header.Values(interruption.Header); len(got) != 1 || !hasReason(resp.body, got[0]) {
			t.Errorf("%s: %s = %q, want the Status's reason", name, interruption.Header, got)
		}
		if code, _ := b.session(); code != http.StatusOK {
			t.Fatalf("%s: a refused logout ended the session", name)
		}
	}
	if resp := b.get("/auth/logout"); resp.code != http.StatusMethodNotAllowed {
		t.Errorf("GET /auth/logout = %d", resp.code)
	}

	resp := b.do(http.MethodPost, "/auth/logout", proof)
	if resp.code != http.StatusNoContent {
		t.Fatalf("logout: %d %s", resp.code, resp.body)
	}
	if b.cookie(session.CookieName) != "" {
		t.Error("the cookie was not cleared")
	}
	if code, _ := b.session(); code != http.StatusUnauthorized {
		t.Errorf("the browser that logged out still has a session: %d", code)
	}
	// A copy of the cookie still is one.
	replay := h.browser()
	replay.setSession(id)
	if code, _ := replay.session(); code != http.StatusOK {
		t.Fatalf("a copy of the cookie answers %d after logout: this test records that it stays a session", code)
	}
	// Until it expires, with nothing kept by krm-foyer.
	h.clock.Advance(time.Hour)
	if code, _ := replay.session(); code != http.StatusUnauthorized {
		t.Fatalf("a copy of the cookie answers %d past its expiry", code)
	}
	// A browser keeps its Lax cookie back from another site's form, so that request looks
	// like one without a session. An answer that clears the cookie would sign the user out.
	for name, header := range map[string]http.Header{
		"another site's form":     {"Origin": {"https://evil.example"}, "Sec-Fetch-Site": {"cross-site"}},
		"another subdomain's":     {"Origin": {"https://evil.example"}, "Sec-Fetch-Site": {"same-site"}},
		"a sandboxed frame":       {"Origin": {"null"}, "Sec-Fetch-Site": {"cross-site"}},
		"no origin, cross-site":   {"Sec-Fetch-Site": {"cross-site"}},
		"no origin, nothing else": nil,
		"two origins":             {"Origin": {h.foyer.URL, "https://evil.example"}},
	} {
		resp := h.browser().do(http.MethodPost, "/auth/logout", header)
		if resp.code != http.StatusForbidden || !hasReason(resp.body, "CrossOriginRequest") {
			t.Errorf("without a session, %s: %d %s", name, resp.code, resp.body)
		}
		if set := resp.header.Values("Set-Cookie"); len(set) != 0 {
			t.Errorf("without a session, %s: the refusal sets a cookie: %q", name, set)
		}
	}
	// Signing out when not signed in is not an error.
	if resp := h.browser().do(http.MethodPost, "/auth/logout", http.Header{"Origin": {h.foyer.URL}}); resp.code != http.StatusNoContent {
		t.Errorf("logout without a session: %d", resp.code)
	}
	if resp := h.browser().get("/auth/logged-out"); resp.code != http.StatusOK || !strings.Contains(resp.body, `href="/auth/login"`) {
		t.Errorf("logged-out page: %d", resp.code)
	}
}

// Until the issuer has been discovered, there is no login, and readiness says so.
func TestNotReadyUntilDiscovered(t *testing.T) {
	h := newUndiscovered(t)
	if h.auth.Ready() {
		t.Fatal("ready before discovery")
	}
	assertLoginError(t, h.browser().get("/auth/login"), http.StatusServiceUnavailable, "issuer-unavailable")
	if err := h.auth.Discover(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !h.auth.Ready() {
		t.Fatal("not ready after discovery")
	}
}

// Run keeps trying until the issuer answers.
func TestRunRetries(t *testing.T) {
	h := newUndiscovered(t)
	h.issuer.mu.Lock()
	h.issuer.failDiscovery = 1
	h.issuer.mu.Unlock()
	done := make(chan struct{})
	go func() { h.auth.Run(t.Context()); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
	}
	if !h.auth.Ready() {
		t.Fatal("not ready after Run")
	}
	h.issuer.mu.Lock()
	defer h.issuer.mu.Unlock()
	if h.issuer.failDiscovery != 0 {
		t.Fatal("Run never met the failing issuer")
	}
}

// Anyone can start a login, so starting many must not stop anyone else signing in:
// a login in progress is held by its browser, not by krm-foyer.
func TestLoginFloodLocksNobodyOut(t *testing.T) {
	h := newHarness(t)
	handler := h.auth.Handler()
	for range 20000 {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/auth/login", nil))
		if w.Code != http.StatusFound {
			t.Fatalf("a login was refused with %d", w.Code)
		}
	}
	if resp := h.browser().login(alice, "/"); resp.code != http.StatusSeeOther {
		t.Fatalf("after the flood, login answered %d", resp.code)
	}
}

// The issuer is reached only over verified TLS and never through a proxy from the
// environment: without its CA, discovery fails, and the transport has no proxy
// function. That is read from the transport, because Go never proxies the loopback
// address the fake issuer listens on, so an environment variable would prove nothing.
func TestIssuerTransport(t *testing.T) {
	h := newUndiscovered(t)
	if tr, ok := h.auth.client.Transport.(*http.Transport); !ok || tr.Proxy != nil {
		t.Fatal("the issuer transport may use a proxy from the environment")
	}
	if err := h.auth.Discover(t.Context()); err != nil {
		t.Fatal(err)
	}

	untrusting, err := New(Config{
		PublicURL: h.foyer.URL, Issuer: h.issuer.URL, ClientID: clientID, ClientSecret: clientSecret,
		Sessions: h.sessions, Keys: h.keys,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := untrusting.Discover(t.Context()); err == nil {
		t.Fatal("discovered an issuer whose certificate nothing vouches for")
	}
}

func TestNewRejectsBadConfig(t *testing.T) {
	sessions, err := session.New(session.Config{Keys: testKeys(t, sessionKey), Origin: "https://foyer.example.test", AbsoluteTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	good := Config{PublicURL: "https://foyer.example.test", Issuer: "https://dex.example.test", ClientID: clientID, ClientSecret: clientSecret,
		Sessions: sessions, Keys: testKeys(t, sessionKey)}
	for name, mutate := range map[string]func(*Config){
		"http public URL":      func(c *Config) { c.PublicURL = "http://foyer.example.test" },
		"public URL with path": func(c *Config) { c.PublicURL = "https://foyer.example.test/app" },
		"http issuer":          func(c *Config) { c.Issuer = "http://dex.example.test" },
		"no client ID":         func(c *Config) { c.ClientID = "" },
		"no client secret":     func(c *Config) { c.ClientSecret = "" },
		"no sessions":          func(c *Config) { c.Sessions = nil },
		"no keys":              func(c *Config) { c.Keys = nil },
		"no openid scope":      func(c *Config) { c.Scopes = []string{"email"} },
		"offline_access scope": func(c *Config) { c.Scopes = []string{"openid", "offline_access"} },
		"empty scope list":     func(c *Config) { c.Scopes = []string{} },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := good
			mutate(&cfg)
			if _, err := New(cfg); err == nil {
				t.Fatal("New accepted it")
			}
		})
	}
	if _, err := New(good); err != nil {
		t.Fatal(err)
	}
}
