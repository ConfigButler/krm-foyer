package auth

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/metrics"
	"github.com/ConfigButler/krm-foyer/internal/session"
)

// setCookie puts a cookie in b, as whoever holds the browser could.
func (b *browser) setCookie(name, value string) {
	u, _ := url.Parse(b.h.foyer.URL)
	b.jar.SetCookies(u, []*http.Cookie{{Name: name, Value: value, Path: "/"}}) //nolint:gosec // a request cookie has no attributes
}

// oneLogin is the name and value of b's only login in progress.
func (b *browser) oneLogin() (name, value string) {
	b.h.t.Helper()
	all := b.loginCookies()
	if len(all) != 1 {
		b.h.t.Fatalf("%d logins in progress, want one", len(all))
	}
	for name, value = range all {
	}
	return name, value
}

// unknownKeys is what p counted of the cookies that name a key it does not have.
func (p *pod) unknownKeys(t *testing.T, cookie string) int {
	t.Helper()
	w := httptest.NewRecorder()
	p.metrics.Handler().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	_, rest, ok := strings.Cut(w.Body.String(), `krm_foyer_unknown_key_cookies_total{cookie="`+cookie+`"} `)
	if !ok {
		t.Fatalf("no krm_foyer_unknown_key_cookies_total for %s", cookie)
	}
	var n int
	if _, err := fmt.Sscan(rest, &n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A login started on one pod finishes on another, which shares only its keys, and the
// session it ends in is one on both.
func TestLoginFinishesOnAnotherPod(t *testing.T) {
	h := newHarness(t)
	one, other := h.pod(sessionKey), h.pod(sessionKey)
	for name, pods := range map[string][2]*pod{"one way": {one, other}, "and back": {other, one}} {
		t.Run(name, func(t *testing.T) {
			b := h.browser()
			h.route(pods[0])
			callback := h.issuer.authorize(b.startLogin("/apps/coffee?view=list"), alice)
			h.route(pods[1])
			resp := b.get(callback)
			if resp.code != http.StatusSeeOther || resp.header.Get("Location") != "/apps/coffee?view=list" {
				t.Fatalf("the callback on the other pod answered %d, Location %q:\n%s", resp.code, resp.header.Get("Location"), resp.body)
			}
			if n := len(b.loginCookies()); n != 0 {
				t.Errorf("%d login cookies outlived the callback", n)
			}
			for _, p := range pods {
				h.route(p)
				if code, s := b.session(); code != http.StatusOK || s.Email != alice {
					t.Errorf("/auth/session = %d %+v", code, s)
				}
			}
		})
	}
}

// The logins in progress in one browser are counted over the pods: starting one on a pod
// keeps those started on another, up to the bound.
func TestLoginsInProgressOverPods(t *testing.T) {
	h := newHarness(t)
	pods := []*pod{h.pod(sessionKey), h.pod(sessionKey)}
	b := h.browser()
	var locations []string
	for i := range maxBrowserTransactions + 1 {
		h.route(pods[i%2])
		locations = append(locations, b.startLogin("/"))
		h.clock.Advance(time.Second) // so that newest is well defined
	}
	if n := len(b.loginCookies()); n != maxBrowserTransactions {
		t.Fatalf("%d login cookies, want %d", n, maxBrowserTransactions)
	}
	for _, location := range locations[1:] {
		if resp := b.get(h.issuer.authorize(location, alice)); resp.code != http.StatusSeeOther {
			t.Fatalf("a login among the newest answered %d", resp.code)
		}
	}
}

// A rotation in three steps, each a rollout of two pods, loses nothing: whichever pod a
// request reaches, every live session answers and every login in progress finishes, those
// begun before a step included. The old key goes after the longer of the session timeout and
// the ten minutes a login may take, hence a timeout on either side of that.
func TestRotationLosesNothing(t *testing.T) {
	for _, absolute := range []time.Duration{8 * time.Hour, 5 * time.Minute} {
		t.Run(absolute.String(), func(t *testing.T) {
			h := newHarness(t)
			h.absolute = absolute

			type login struct {
				b        *browser
				callback string
				ends     time.Time
				stages   int // how many more stages this user takes at the issuer
			}
			var pending []login
			var signedIn []*browser
			ends := map[*browser]time.Time{}
			finished := 0
			begin := func(stages int) {
				b := h.browser()
				pending = append(pending, login{b, h.issuer.authorize(b.startLogin("/"), alice), h.clock.Now().Add(transactionLifetime), stages})
			}
			// serve is what users do while these two pods serve: each pod is sent every
			// session, and starts a login that the next stage finishes, one that takes both
			// steps that come before the wait, and one that is left until the old key goes.
			// From then on, every login that has not expired has to finish.
			serve := func(stage string, pods ...*pod) {
				t.Helper()
				removing := strings.HasPrefix(stage, "the key removed")
				waiting := pending
				pending = nil
				for i, l := range waiting {
					if !h.clock.Now().Before(l.ends) {
						continue // over: ten minutes have passed
					}
					if l.stages--; l.stages > 0 && !removing {
						pending = append(pending, l)
						continue
					}
					h.route(pods[i%2])
					if resp := l.b.get(l.callback); resp.code != http.StatusSeeOther {
						t.Fatalf("%s: a login in progress answered %d:\n%s", stage, resp.code, resp.body)
					}
					finished++
					code, s := l.b.session()
					if code != http.StatusOK {
						t.Fatalf("%s: a session just begun answers %d", stage, code)
					}
					signedIn, ends[l.b] = append(signedIn, l.b), *s.ExpiresAt
				}
				for _, p := range pods {
					h.route(p)
					live := 0
					for _, b := range signedIn {
						if !h.clock.Now().Before(ends[b]) {
							continue
						}
						live++
						if code, _ := b.session(); code != http.StatusOK {
							t.Errorf("%s: a live session answers %d", stage, code)
						}
					}
					if live == 0 && stage != "before" {
						t.Errorf("%s: no session was live, so this shows nothing", stage)
					}
					for _, stages := range []int{1, 4, 99} {
						begin(stages)
					}
				}
			}

			before := []*pod{h.pod(sessionKey), h.pod(sessionKey)}
			added := []*pod{h.pod(sessionKey, otherKey), h.pod(sessionKey, otherKey)}
			first := []*pod{h.pod(otherKey, sessionKey), h.pod(otherKey, sessionKey)}
			removed := []*pod{h.pod(otherKey), h.pod(otherKey)}

			serve("before", before...)
			for _, step := range []struct {
				name     string
				old, new []*pod
			}{{"the key added", before, added}, {"the key first", added, first}} {
				h.clock.Advance(time.Minute)
				serve(step.name+", on one pod", step.old[1], step.new[0])
				h.clock.Advance(time.Minute)
				serve(step.name, step.new...)
			}
			// The last cookies of the old key were sealed while the second step rolled out. All
			// have ended after the wait; users went on signing in during it.
			wait := max(absolute, transactionLifetime)
			h.clock.Advance(wait - 2*time.Minute)
			for range 6 {
				begin(1) // with the new key
			}
			h.clock.Advance(2 * time.Minute)
			serve("the key removed, on one pod", first[1], removed[0])
			h.clock.Advance(time.Minute)
			serve("the key removed", removed...)

			if finished < 20 {
				t.Errorf("only %d logins were finished", finished)
			}
			for _, pods := range [][]*pod{before, added, first, removed} {
				for _, p := range pods {
					if s, l := p.unknownKeys(t, metrics.CookieSession), p.unknownKeys(t, metrics.CookieLogin); s+l != 0 {
						t.Errorf("a pod was sent %d sessions and %d logins of a key it does not have", s, l)
					}
				}
			}
		})
	}
}

// Removing the old key waits for logins too: with a session timeout of five minutes, a
// login of six minutes is still good, and is lost with its key.
func TestRemovingAKeyEndsItsLogins(t *testing.T) {
	h := newHarness(t)
	h.absolute = 5 * time.Minute
	both, removed := h.pod(otherKey, sessionKey), h.pod(otherKey)
	h.route(h.pod(sessionKey, otherKey))
	kept, lost := h.browser(), h.browser()
	keptCallback := h.issuer.authorize(kept.startLogin("/"), alice)
	lostCallback := h.issuer.authorize(lost.startLogin("/"), alice)
	h.clock.Advance(6 * time.Minute)
	h.route(both)
	if resp := kept.get(keptCallback); resp.code != http.StatusSeeOther {
		t.Fatalf("with its key still there, the login answered %d", resp.code)
	}
	h.route(removed)
	assertLoginError(t, lost.get(lostCallback), http.StatusBadRequest, "login-not-in-progress")
}

// Why a rotation is not two steps: a pod that still has the old list opens nothing that
// the new key sealed, neither a session nor a login. It counts both.
func TestANewKeyInFrontIsUnknownToTheOldPods(t *testing.T) {
	h := newHarness(t)
	old, renewed := h.pod(sessionKey), h.pod(otherKey, sessionKey)
	h.route(renewed)
	signedIn, pending := h.browser(), h.browser()
	signedIn.login(alice, "/")
	callback := h.issuer.authorize(pending.startLogin("/"), alice)

	h.route(old)
	if code, _ := signedIn.session(); code != http.StatusUnauthorized {
		t.Errorf("a session of the new key answers %d on a pod without it", code)
	}
	assertLoginError(t, pending.get(callback), http.StatusBadRequest, "login-not-in-progress")
	if s, l := old.unknownKeys(t, metrics.CookieSession), old.unknownKeys(t, metrics.CookieLogin); s != 1 || l != 1 {
		t.Errorf("counted %d sessions and %d logins, want one of each", s, l)
	}
	if s, l := renewed.unknownKeys(t, metrics.CookieSession), renewed.unknownKeys(t, metrics.CookieLogin); s != 0 || l != 0 {
		t.Errorf("the pod that has the key counted %d sessions and %d logins", s, l)
	}
}

// Every way to pass off a cookie as a login in progress, tried on another pod than the
// victim's login started on: none redeems a code, and none ends in a session.
func TestForgedLoginOnAnotherPod(t *testing.T) {
	h := newHarness(t)
	started, other, stranger := h.pod(sessionKey), h.pod(sessionKey), h.pod(strangerKey)
	keys := testKeys(t, sessionKey)
	encode := base64.RawURLEncoding.EncodeToString

	h.route(started)
	signedIn := h.browser()
	signedIn.login(alice, "/")
	redeemed := h.issuer.exchanged()

	// The login the attacker wants finished: its callback, and everything its cookie holds
	// but the seal.
	victim := h.browser()
	callback := h.issuer.authorize(victim.startLogin("/"), alice)
	name, value := victim.oneLogin()
	sealed, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := keys.For(session.LoginCookie).Open(sealed, name)
	if err != nil {
		t.Fatalf("the login cookie is not sealed with the deployment's login key, for its name: %v", err)
	}
	var inside transaction
	if err := json.Unmarshal(plain, &inside); err != nil {
		t.Fatal(err)
	}
	expired := inside
	expired.Expires = h.clock.Now()
	expiredPlain, _ := json.Marshal(expired)

	attacker := h.browser()
	attacker.startLogin("/")
	_, moved := attacker.oneLogin()

	h.route(stranger)
	foreign := h.browser()
	foreign.startLogin("/")
	_, ofStranger := foreign.oneLogin()

	h.route(other)
	for what, value := range map[string]string{
		"a session cookie's value":                  signedIn.cookie(session.CookieName),
		"this login, sealed as a session":           encode(keys.For(session.SessionCookie).Seal(plain, name)),
		"this login, sealed as a session cookie is": encode(keys.For(session.SessionCookie).Seal(plain, session.CookieName)),
		"this login, sealed as a session's record":  encode(keys.For(session.SessionRecord).Seal(plain, name)),
		"this login, sealed for another name":       encode(keys.For(session.LoginCookie).Seal(plain, name+"x")),
		"this login, with another deployment's key": encode(testKeys(t, strangerKey).For(session.LoginCookie).Seal(plain, name)),
		"this login, once it has expired":           encode(keys.For(session.LoginCookie).Seal(expiredPlain, name)),
		"this login, not sealed":                    encode(plain),
		"another login's cookie":                    moved,
		"another login's cookie, of another key":    ofStranger,
		"this login's cookie, cut short":            encode(sealed[:len(sealed)-3]),
		"this login's cookie, twice":                value + value,
		"this login's cookie, in another spelling":  value + "=",
		"nothing": "",
		"the version and the ID of our key, no more":  encode(sealed[:9]),
		"the version and the ID of our key, and junk": encode(append(bytes.Clone(sealed[:9]), make([]byte, 64)...)),
	} {
		t.Run(what, func(t *testing.T) {
			forged := h.browser()
			forged.setCookie(name, value)
			assertLoginError(t, forged.get(callback), http.StatusBadRequest, "login-not-in-progress")
			if forged.cookie(session.CookieName) != "" {
				t.Error("it ended in a session")
			}
		})
	}

	// And the other way round: a login in progress is no session.
	for what, value := range map[string]string{
		"a login cookie's value":                 value,
		"a login, sealed for the session's name": encode(keys.For(session.LoginCookie).Seal(plain, session.CookieName)),
	} {
		t.Run(what+" as a session", func(t *testing.T) {
			forged := h.browser()
			forged.setSession(value)
			if code, _ := forged.session(); code != http.StatusUnauthorized {
				t.Errorf("/auth/session = %d", code)
			}
		})
	}

	if n := h.issuer.exchanged(); n != redeemed {
		t.Errorf("%d codes were redeemed", n-redeemed)
	}
	// What was refused was the cookie, each time: the victim's own still finishes.
	if resp := victim.get(callback); resp.code != http.StatusSeeOther {
		t.Fatalf("the victim's own login answered %d:\n%s", resp.code, resp.body)
	}
}

// Every byte of a login cookie is authenticated, the version and the key's ID in front of
// the ciphertext included.
func TestTamperedLoginCookie(t *testing.T) {
	h := newHarness(t)
	victim := h.browser()
	callback := h.issuer.authorize(victim.startLogin("/"), alice)
	name, value := victim.oneLogin()
	sealed, _ := base64.RawURLEncoding.DecodeString(value)
	h.route(h.pod(sessionKey))
	target, _ := url.Parse(callback)
	for i := range sealed {
		changed := bytes.Clone(sealed)
		changed[i] ^= 1
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target.RequestURI(), nil)
		r.AddCookie(&http.Cookie{Name: name, Value: base64.RawURLEncoding.EncodeToString(changed)}) //nolint:gosec // a request cookie has no attributes
		w := httptest.NewRecorder()
		(*h.handler.Load()).ServeHTTP(w, r)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "login-not-in-progress") {
			t.Fatalf("with byte %d of %d changed, the callback answered %d", i, len(sealed), w.Code)
		}
	}
	if n := h.issuer.exchanged(); n != 0 {
		t.Errorf("%d codes were redeemed", n)
	}
	if resp := victim.get(callback); resp.code != http.StatusSeeOther {
		t.Fatalf("unchanged, it answered %d", resp.code)
	}
}

// A login expires on every pod, ten minutes after it began on one.
func TestLoginExpiresOnAnotherPod(t *testing.T) {
	h := newHarness(t)
	other := h.pod(sessionKey)
	late, inTime := h.browser(), h.browser()
	lateCallback := h.issuer.authorize(late.startLogin("/"), alice)
	inTimeCallback := h.issuer.authorize(inTime.startLogin("/"), alice)
	h.route(other)
	h.clock.Advance(transactionLifetime - time.Second)
	if resp := inTime.get(inTimeCallback); resp.code != http.StatusSeeOther {
		t.Fatalf("in its last second, the login answered %d", resp.code)
	}
	h.clock.Advance(time.Second)
	// The browser would have dropped the cookie by now; one that kept it gains nothing.
	assertLoginError(t, late.get(lateCallback), http.StatusBadRequest, "login-not-in-progress")
	if n := h.issuer.exchanged(); n != 1 {
		t.Errorf("%d codes were redeemed, want one", n)
	}
}

// A callback that was used on one pod, sent to another with its login cookie put back: no
// pod remembers that it was used, and the issuer, whose code it is, refuses it.
func TestUsedCallbackOnAnotherPod(t *testing.T) {
	h := newHarness(t)
	other := h.pod(sessionKey)
	b := h.browser()
	location := b.startLogin("/")
	name, value := b.oneLogin()
	callback := h.issuer.authorize(location, alice)
	if resp := b.get(callback); resp.code != http.StatusSeeOther {
		t.Fatalf("the callback answered %d", resp.code)
	}
	h.route(other)
	replay := h.browser()
	replay.setCookie(name, value)
	assertLoginError(t, replay.get(callback), http.StatusBadGateway, "token-exchange-failed")
	if replay.cookie(session.CookieName) != "" {
		t.Fatal("the replay got a session")
	}
	if n := h.issuer.exchanged(); n != 1 {
		t.Errorf("the code was redeemed %d times", n)
	}
}

// Every request with a cookie of a key this pod does not have counts that cookie once, on
// every route that reads it, however often krm-foyer looks at it. Nothing else counts.
func TestUnknownKeyCookiesAreCounted(t *testing.T) {
	h := newHarness(t)
	h.route(h.pod(strangerKey))
	foreign := h.browser()
	foreign.login(alice, "/")
	strangersSession := foreign.cookie(session.CookieName)
	strangersCallback := h.issuer.authorize(foreign.startLogin("/"), alice)
	strangersName, strangersLogin := foreign.oneLogin()

	ours := h.pod(sessionKey)
	h.route(ours)
	own := h.browser()
	own.login(alice, "/")
	ownSession := own.cookie(session.CookieName)
	ownCallback := h.issuer.authorize(own.startLogin("/"), alice)
	ownName, ownLogin := own.oneLogin()
	cut := func(s string) string {
		raw, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(raw[:len(raw)-3])
	}

	request := func(method, target string, cookies ...string) func() {
		return func() {
			if u, err := url.Parse(target); err == nil {
				target = u.RequestURI()
			}
			r := httptest.NewRequestWithContext(t.Context(), method, target, nil)
			r.Header.Set("Cookie", strings.Join(cookies, "; "))
			r.Header.Set("Origin", h.foyer.URL)
			ours.handler.ServeHTTP(httptest.NewRecorder(), r)
		}
	}
	token := func(cookie string) func() {
		return func() {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/k8s/api", nil)
			r.Header.Set("Cookie", cookie)
			_, _ = ours.auth.Token(r)
		}
	}
	check := func(cookie string) func() {
		return func() {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/auth/check", nil)
			r.Header.Set("Cookie", cookie)
			ours.auth.Check(nil, nil).ServeHTTP(httptest.NewRecorder(), r)
		}
	}
	for name, tc := range map[string]struct {
		send            func()
		sessions, login int
	}{
		"/auth/session, another key":       {request("GET", "/auth/session", session.CookieName+"="+strangersSession), 1, 0},
		"/auth/logout, another key":        {request("POST", "/auth/logout", session.CookieName+"="+strangersSession), 1, 0},
		"/auth/check, another key":         {check(session.CookieName + "=" + strangersSession), 1, 0},
		"/k8s, another key":                {token(session.CookieName + "=" + strangersSession), 1, 0},
		"the callback, another key":        {request("GET", strangersCallback, strangersName+"="+strangersLogin), 0, 1},
		"/auth/login, another key":         {request("GET", "/auth/login", strangersName+"="+strangersLogin), 0, 1},
		"/auth/session, our key":           {request("GET", "/auth/session", session.CookieName+"="+ownSession), 0, 0},
		"/auth/session, cut short":         {request("GET", "/auth/session", session.CookieName+"="+cut(ownSession)), 0, 0},
		"/auth/session, no cookie":         {request("GET", "/auth/session"), 0, 0},
		"/auth/session, junk":              {request("GET", "/auth/session", session.CookieName+"=AAAA"), 0, 0},
		"/auth/login, our key":             {request("GET", "/auth/login", ownName+"="+ownLogin), 0, 0},
		"the callback, cut short":          {request("GET", ownCallback, ownName+"="+cut(ownLogin)), 0, 0},
		"the callback, no cookie":          {request("GET", ownCallback), 0, 0},
		"a page with another key's login":  {request("GET", "/auth/session", strangersName+"="+strangersLogin), 0, 0},
		"a page with both, of another key": {request("GET", "/auth/session", strangersName+"="+strangersLogin, session.CookieName+"="+strangersSession), 1, 0},
	} {
		t.Run(name, func(t *testing.T) {
			s, l := ours.unknownKeys(t, metrics.CookieSession), ours.unknownKeys(t, metrics.CookieLogin)
			tc.send()
			if s, l = ours.unknownKeys(t, metrics.CookieSession)-s, ours.unknownKeys(t, metrics.CookieLogin)-l; s != tc.sessions || l != tc.login {
				t.Errorf("counted %d sessions and %d logins, want %d and %d", s, l, tc.sessions, tc.login)
			}
		})
	}
}

// A login cookie of the first release that shared its key is still the login it was: during
// an upgrade, pods of both releases finish each other's logins. Changing a label or the
// format fails here, and takes two releases (docs/several-replicas.md).
func TestOpensALoginOfTheFirstSharedFormat(t *testing.T) {
	// The cookie's name and its value, sealed with sessionKey.
	written, err := os.ReadFile("testdata/login-cookie-v1.txt")
	if err != nil {
		t.Fatal(err)
	}
	cookie := strings.Fields(string(written))
	keys, err := session.ParseKeys([]byte(sessionKey))
	if err != nil {
		t.Fatal(err)
	}
	began := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	got, ok := newTransactions(func() time.Time { return began }, keys, nil).open(cookie[0], cookie[1])
	want := transaction{
		State: "-oPypZn0WZxg1sx_utmsVsl1tLuW_C5bwwVSoyh3ZKs", Nonce: "wJITMgOcxKn8qcET4fJf-prksP5Z9gxizk5GUTko9P8",
		Verifier: "AwB1dvPOFCpqItbKEDnA63f9c389Hgew_tM5K_sxKKo", ReturnTo: "/reports?week=1",
		Expires: began.Add(transactionLifetime), Params: map[string]string{"connector_id": "github"},
	}
	if !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("it opens as %+v, %v; want %+v", got, ok, want)
	}
}
