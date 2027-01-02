package auth

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/ConfigButler/krm-foyer/internal/interruption"
	"github.com/ConfigButler/krm-foyer/internal/session"
	"github.com/ConfigButler/krm-foyer/internal/sessionstore"
)

// newRecordedHarness is newHarness with a session store.
func newRecordedHarness(t *testing.T) (*harness, *miniredis.Miniredis) {
	t.Helper()
	return newTokensHarness(t, 0)
}

// newTokensHarness is that with pods that answer API servers, if the issuer's tokens last for
// lifetime.
func newTokensHarness(t *testing.T, lifetime time.Duration) (*harness, *miniredis.Miniredis) {
	t.Helper()
	h := newHarness(t)
	h.tokens = lifetime
	valkey := miniredis.RunT(t)
	store, err := sessionstore.New(sessionstore.Config{Address: valkey.Addr(), KeyPrefix: "foyer",
		Sealer: h.keys.For(session.SessionRecord), Now: h.clock.Now, TokenLifetime: lifetime})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	h.store = store
	h.restart(h.keys)
	return h, valkey
}

func (b *browser) logout(csrf string) response {
	b.h.t.Helper()
	return b.do(http.MethodPost, "/auth/logout", http.Header{"Origin": {b.h.foyer.URL}, session.CSRFHeader: {csrf}})
}

// With a store, a logout is the end of every copy of the cookie, on every route that asks
// whose it is, and at every pod.
func TestALogoutEndsACopiedCookie(t *testing.T) {
	h, valkey := newRecordedHarness(t)
	b, thief := h.browser(), h.browser()
	b.login(alice, "/")
	_, s := b.session()
	thief.setSession(b.cookie(session.CookieName))
	if code, _ := thief.session(); code != http.StatusOK {
		t.Fatalf("the copy answers %d before the logout, so this tests nothing", code)
	}
	if resp := b.logout("guess"); resp.code != http.StatusForbidden {
		t.Errorf("a logout without the proof: %d", resp.code)
	}
	if resp := b.logout(s.CSRFToken); resp.code != http.StatusNoContent || resp.body != "" {
		t.Fatalf("logout: %d %s", resp.code, resp.body)
	}
	for _, p := range []*pod{{auth: h.auth, sessions: h.sessions, handler: *h.handler.Load()}, h.pod(sessionKey)} {
		h.route(p)
		if code, _ := thief.session(); code != http.StatusUnauthorized {
			t.Errorf("/auth/session answers the copy %d", code)
		}
		r := h.request(t, thief)
		if _, refused := p.auth.Token(r); refused == nil || refused.Status != http.StatusUnauthorized {
			t.Errorf("the API half gives the copy a token: %v", refused)
		}
	}
	// It cannot sign anybody out either, and its browser gets rid of it.
	if resp := thief.logout(s.CSRFToken); resp.code != http.StatusNoContent || thief.cookie(session.CookieName) != "" {
		t.Errorf("a logout with the copy: %d, cookie %q", resp.code, thief.cookie(session.CookieName))
	}
	dump := valkey.Dump()
	for _, secret := range []string{alice, s.CSRFToken, s.Subject, h.issuer.URL} {
		if strings.Contains(dump, secret) {
			t.Errorf("the store holds %q", secret)
		}
	}
}

// request is an API request with b's session cookie.
func (h *harness) request(t *testing.T, b *browser) *http.Request {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, h.foyer.URL+"/k8s/api", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.AddCookie(&http.Cookie{Name: session.CookieName, Value: b.cookie(session.CookieName)}) //nolint:gosec // a request cookie has no attributes
	return r
}

// A store that cannot be reached: nobody is told that they are signed out, a login says why
// it is refused, and a logout says what is not certain.
func TestTheStoreCannotBeReached(t *testing.T) {
	h, valkey := newRecordedHarness(t)
	signedIn := h.browser()
	signedIn.login(alice, "/")
	_, s := signedIn.session()
	cookie := signedIn.cookie(session.CookieName)
	stranger := h.browser()
	started := stranger.startLogin("/back")
	valkey.Close()
	h.restart(h.keys) // a process that has not seen the session

	resp := signedIn.get("/auth/session")
	if resp.code != http.StatusServiceUnavailable || resp.header.Get(interruption.Header) != "ServiceUnavailable" ||
		resp.header.Get("Retry-After") == "" || len(resp.header.Values("Set-Cookie")) != 0 {
		t.Errorf("/auth/session: %d %v %s", resp.code, resp.header, resp.body)
	}
	if _, refused := h.auth.Token(h.request(t, signedIn)); refused == nil || refused.Status != http.StatusServiceUnavailable {
		t.Errorf("the API half: %v, want a 503", refused)
	}
	resp = stranger.get(h.issuer.authorize(started, alice))
	assertLoginError(t, resp, http.StatusServiceUnavailable, "session-store-unavailable")
	if !strings.Contains(resp.body, `href="/auth/login?return_to=%2Fback"`) {
		t.Errorf("the page does not offer to try again:\n%s", resp.body)
	}

	resp = signedIn.logout(s.CSRFToken)
	if resp.code != http.StatusAccepted || strings.TrimSpace(resp.body) != `{"confirmed":false}` || signedIn.cookie(session.CookieName) != "" {
		t.Errorf("a logout: %d %s, cookie %q", resp.code, resp.body, signedIn.cookie(session.CookieName))
	}
	// Another tab, or a second click: there is no cookie any more, and nothing has changed.
	if again := signedIn.logout(s.CSRFToken); again.code != http.StatusAccepted || strings.TrimSpace(again.body) != `{"confirmed":false}` {
		t.Errorf("a second logout: %d %s", again.code, again.body)
	}
	signedIn.setSession(cookie)
	if code, _ := signedIn.session(); code != http.StatusUnauthorized {
		t.Errorf("after the logout, the cookie answers %d here", code)
	}
	if page := signedIn.get("/auth/logged-out?confirmed=false"); page.code != http.StatusOK || !strings.Contains(page.body, "not confirmed everywhere") {
		t.Errorf("the page after it does not say what is not certain:\n%s", page.body)
	}
	if page := signedIn.get("/auth/logged-out"); strings.Contains(page.body, "not confirmed") {
		t.Error("the page after a confirmed logout says that it is not")
	}
	if strings.Contains(h.logs.String(), "session check failed") {
		t.Error("every request logs that the store is down")
	}
}
