package auth

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/interruption"
	"github.com/ConfigButler/krm-foyer/internal/kubeapi"
	"github.com/ConfigButler/krm-foyer/internal/pages"
	"github.com/ConfigButler/krm-foyer/internal/session"
	"github.com/ConfigButler/krm-foyer/internal/sessionstore"
)

const (
	bob       = "bob@example.com"
	firefox   = "Mozilla/5.0 (X11; Linux x86_64; rv:150.0) Gecko/20100101 Firefox/150.0"
	safari    = "Mozilla/5.0 (iPhone; CPU iPhone OS 20_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/20.0 Mobile/15E148 Safari/604.1"
	formMedia = "application/x-www-form-urlencoded"
)

// person is whose session a test starts without an issuer.
type person struct{ issuer, subject string }

// as is a browser with a session of who, started as a login does, from userAgent.
func (h *harness) as(who person, userAgent string) *browser {
	h.t.Helper()
	w, r := httptest.NewRecorder(), httptest.NewRequestWithContext(h.t.Context(), http.MethodGet, "/auth/callback", nil)
	r.Header["User-Agent"] = []string{userAgent}
	if err := h.sessions.Start(w, r, session.Session{Issuer: who.issuer, Subject: who.subject,
		IDToken: "token of " + who.subject, TokenExpiry: h.clock.Now().Add(time.Hour)}); err != nil {
		h.t.Fatal(err)
	}
	b := h.browser()
	resp := w.Result()
	_ = resp.Body.Close()
	b.setSession(resp.Cookies()[0].Value)
	return b
}

// post sends body as a page would: kind is its Content-Type.
func (b *browser) post(target, kind, body string, header http.Header) response {
	b.h.t.Helper()
	r, err := http.NewRequestWithContext(b.h.t.Context(), http.MethodPost, b.h.foyer.URL+target, strings.NewReader(body))
	if err != nil {
		b.h.t.Fatal(err)
	}
	r.Header.Set("Content-Type", kind)
	maps.Copy(r.Header, header)
	resp, err := b.client.Do(r)
	if err != nil {
		b.h.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	got, _ := io.ReadAll(resp.Body)
	return response{resp.StatusCode, resp.Header, string(got)}
}

// own is the header of a request from krm-foyer's own origin.
func (h *harness) own() http.Header { return http.Header{"Origin": {h.foyer.URL}} }

// signOut submits one of the page's forms: end is "here" or "everywhere".
func (b *browser) signOut(end, csrf string) response {
	b.h.t.Helper()
	return b.post("/auth/sessions", formMedia, url.Values{"end": {end}, "csrf": {csrf}}.Encode(), b.h.own())
}

func (b *browser) everywhere(csrf string) response {
	b.h.t.Helper()
	header := b.h.own()
	header[session.CSRFHeader] = []string{csrf}
	return b.do(http.MethodPost, "/auth/logout/everywhere", header)
}

func (b *browser) csrf() string {
	b.h.t.Helper()
	code, s := b.session()
	if code != http.StatusOK {
		b.h.t.Fatalf("no session to take a CSRF token from: %d", code)
	}
	return s.CSRFToken
}

func (b *browser) listed() response {
	b.h.t.Helper()
	return b.do(http.MethodGet, "/auth/sessions", http.Header{"Accept": {"application/json"}})
}

func (b *browser) list() openSessions {
	b.h.t.Helper()
	resp := b.listed()
	var list openSessions
	if err := json.Unmarshal([]byte(resp.body), &list); err != nil || resp.code != http.StatusOK {
		b.h.t.Fatalf("/auth/sessions answered %d %q", resp.code, resp.body)
	}
	return list
}

// page opens /auth/sessions in a tab.
func (b *browser) page() response {
	b.h.t.Helper()
	return b.do(http.MethodGet, "/auth/sessions", http.Header{"Accept": {"text/html,application/xhtml+xml,*/*;q=0.8"}, "Sec-Fetch-Dest": {"document"}})
}

// assertSignedIn checks each browser against whether it should have a session.
func assertSignedIn(t *testing.T, when string, want bool, browsers ...*browser) {
	t.Helper()
	for i, b := range browsers {
		code, _ := b.session()
		if (code == http.StatusOK) != want {
			t.Errorf("%s: browser %d answers %d, signed in should be %v", when, i, code, want)
		}
	}
}

func devices(list openSessions) (out []string) {
	for _, s := range list.Sessions {
		out = append(out, s.Device)
	}
	return out
}

// Two browsers of one person and one of another: each sees their own person's sessions, its
// own marked and first, at any pod, and nothing that names a session.
func TestEachPersonSeesTheirOwnSessions(t *testing.T) {
	h, _ := newRecordedHarness(t)
	alice := person{h.issuer.URL, "alice"}
	laptop := h.as(alice, firefox)
	h.clock.Advance(20 * time.Minute)
	phone := h.as(alice, safari)
	other := h.as(person{h.issuer.URL, "bob"}, firefox)
	h.clock.Advance(10 * time.Minute)

	for _, p := range []*pod{{auth: h.auth, sessions: h.sessions, handler: *h.handler.Load()}, h.pod(sessionKey)} {
		h.route(p)
		for _, want := range []struct {
			who     *browser
			devices []string
		}{
			{laptop, []string{"Firefox on Linux", "Safari on iPhone"}},
			{phone, []string{"Safari on iPhone", "Firefox on Linux"}},
			{other, []string{"Firefox on Linux"}},
		} {
			list := want.who.list()
			if got := devices(list); !slices.Equal(got, want.devices) || list.Total != len(want.devices) {
				t.Errorf("listed %q of %d, want %q", got, list.Total, want.devices)
			}
			for i, s := range list.Sessions {
				if s.Current != (i == 0) {
					t.Errorf("session %d of %q: current is %v", i, want.devices, s.Current)
				}
			}
			page := want.who.page()
			if page.code != http.StatusOK || strings.Count(page.body, "<li>") != len(want.devices) || strings.Count(page.body, "This browser</span>") != 1 {
				t.Errorf("the page answers %d:\n%s", page.code, page.body)
			}
			first, _, _ := strings.Cut(page.body, "</li>")
			if !strings.Contains(first, want.devices[0]) || !strings.Contains(first, "This browser</span>") {
				t.Errorf("the page does not have this browser first:\n%s", page.body)
			}
		}
	}
	now := h.clock.Now().UTC()
	own := laptop.list().Sessions[0]
	if !own.SignedInAt.Equal(now.Add(-30*time.Minute)) || !own.LastUsedAt.Equal(now) || !own.EndsAt.Equal(now.Add(30*time.Minute)) {
		t.Errorf("signed in at %v, used at %v, ends at %v; it is %v", own.SignedInAt, own.LastUsedAt, own.EndsAt, now)
	}
	if page := laptop.page().body; !strings.Contains(page, now.Add(-30*time.Minute).Format("2 January 2006, 15:04")+" UTC</time>") {
		t.Errorf("the page does not say when, and in what zone:\n%s", page)
	}
}

// What an entry holds is what a person needs, and not the name of a session: no handle, no ID,
// no cookie and no token.
func TestAListNamesNoSession(t *testing.T) {
	h, valkey := newRecordedHarness(t)
	b := h.browser()
	b.login(alice, "/")
	h.as(person{h.issuer.URL, "sub-" + alice}, safari)
	csrf := b.csrf()

	resp := b.listed()
	var raw struct {
		Sessions []map[string]any `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(resp.body), &raw); err != nil || len(raw.Sessions) != 2 {
		t.Fatalf("%v: %s", err, resp.body)
	}
	want := []string{"current", "device", "endsAt", "lastUsedAt", "signedInAt"}
	for _, s := range raw.Sessions {
		if got := slices.Sorted(maps.Keys(s)); !slices.Equal(got, want) {
			t.Errorf("a session has the fields %q, want %q", got, want)
		}
	}
	if strings.Contains(resp.body, csrf) {
		t.Error("the list holds the CSRF token")
	}
	s, err := h.sessions.Lookup(h.request(t, b))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]string{s.Handle(): "the handle", s.ID: "the ID", s.IDToken: "the ID token", b.cookie(session.CookieName): "the cookie",
		string(sessionstore.PersonOf(s.Issuer, s.Subject)): "the person's name in the store"}
	for _, key := range valkey.Keys() {
		names[key[strings.LastIndex(key, ":")+1:]] = "the last part of " + key
	}
	delete(names, "sessions") // the index: a word, and in the URL of the form
	for _, body := range []string{resp.body, b.page().body} {
		for secret, what := range names {
			if strings.Contains(body, secret) {
				t.Errorf("%s is in the answer:\n%s", what, body)
			}
		}
	}
}

// Signing out here ends one session, for its copied cookie too. The person's other browser and
// everybody else go on.
func TestSignOutHereEndsOneSession(t *testing.T) {
	h, _ := newRecordedHarness(t)
	alice := person{h.issuer.URL, "alice"}
	here, there, copied, other := h.as(alice, firefox), h.as(alice, safari), h.browser(), h.as(person{h.issuer.URL, "bob"}, firefox)
	copied.setSession(here.cookie(session.CookieName))
	goesOn, err := h.sessions.Lookup(h.request(t, there))
	if err != nil {
		t.Fatal(err)
	}
	live := h.sessions.Watch(t.Context(), goesOn)

	resp := here.signOut("here", here.csrf())
	if resp.code != http.StatusOK || !strings.Contains(resp.body, "<h1>You are signed out</h1>") || strings.Contains(resp.body, "not confirmed") {
		t.Errorf("answered %d:\n%s", resp.code, resp.body)
	}
	if here.cookie(session.CookieName) != "" {
		t.Error("the cookie was not cleared")
	}
	for _, p := range []*pod{{auth: h.auth, sessions: h.sessions, handler: *h.handler.Load()}, h.pod(sessionKey)} {
		h.route(p)
		assertSignedIn(t, "after signing out here", false, here, copied)
		assertSignedIn(t, "after signing out here", true, there, other)
	}
	if !live(t.Context()) {
		t.Error("a response of the person's other session was ended")
	}
	if list := there.list(); list.Total != 1 {
		t.Errorf("%d sessions are left, want 1", list.Total)
	}
}

// Signing out everywhere, by the page or by code, ends every session of the person at every
// pod: requests at once, open responses at their next check, copied cookies for good. Nobody
// else notices, and a login right after it stays.
func TestSignOutEverywhereEndsThePersonsSessions(t *testing.T) {
	for name, end := range map[string]func(*browser, string) response{
		"the page": func(b *browser, csrf string) response { return b.signOut("everywhere", csrf) },
		"code":     (*browser).everywhere,
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := newRecordedHarness(t)
			first := &pod{auth: h.auth, sessions: h.sessions, handler: *h.handler.Load()}
			second := h.pod(sessionKey)
			alice := person{h.issuer.URL, "alice"}
			here, there, copied, other := h.as(alice, firefox), h.as(alice, safari), h.browser(), h.as(person{h.issuer.URL, "bob"}, firefox)
			copied.setSession(there.cookie(session.CookieName))
			live := map[*browser]func() bool{}
			for _, b := range []*browser{there, other} {
				s, err := second.sessions.Lookup(h.request(t, b))
				if err != nil {
					t.Fatal(err)
				}
				watch := second.sessions.Watch(t.Context(), s)
				live[b] = func() bool { return watch(t.Context()) }
				if !live[b]() {
					t.Fatal("a response of an open session is not live, so this tests nothing")
				}
			}

			resp := end(here, here.csrf())
			if name == "code" && resp.code != http.StatusNoContent ||
				name == "the page" && (resp.code != http.StatusOK || !strings.Contains(resp.body, "<h1>You are signed out everywhere</h1>")) {
				t.Errorf("answered %d:\n%s", resp.code, resp.body)
			}
			if here.cookie(session.CookieName) != "" {
				t.Error("the cookie was not cleared")
			}
			again := h.as(alice, firefox)
			h.clock.Advance(2 * time.Second) // past what one check may take from another
			for _, p := range []*pod{first, second} {
				h.route(p)
				assertSignedIn(t, "after signing out everywhere", false, here, there, copied)
				assertSignedIn(t, "after signing out everywhere", true, other, again)
			}
			if live[there]() {
				t.Error("a response of another session of the person, at the other pod, goes on")
			}
			if !live[other]() {
				t.Error("somebody else's response was ended")
			}
			if list := again.list(); list.Total != 1 {
				t.Errorf("after signing in again, %d sessions are open, want 1", list.Total)
			}
		})
	}
}

// Every way a form can come from somebody else, or not be the page's. None ends anything.
func TestTheFormsNeedTheSessionsProof(t *testing.T) {
	h, _ := newRecordedHarness(t)
	alice := person{h.issuer.URL, "alice"}
	victim, sibling, other := h.as(alice, firefox), h.as(alice, safari), h.as(person{h.issuer.URL, "bob"}, firefox)
	csrf, own := victim.csrf(), h.own()
	with := func(more http.Header) http.Header { maps.Copy(more, own); return more }

	for _, end := range []string{"here", "everywhere"} {
		good := "end=" + end + "&csrf=" + csrf
		for name, c := range map[string]struct {
			target, kind, body string
			header             http.Header
			want               int
		}{
			"from another site":               {"", formMedia, good, http.Header{"Origin": {"https://evil.example"}}, 403},
			"from a sandboxed page":           {"", formMedia, good, http.Header{"Origin": {"null"}}, 403},
			"from nowhere":                    {"", formMedia, good, nil, 403},
			"from a sibling host":             {"", formMedia, good, http.Header{"Sec-Fetch-Site": {"same-site"}}, 403},
			"from two origins":                {"", formMedia, good, http.Header{"Origin": {h.foyer.URL, h.foyer.URL}}, 403},
			"without a token":                 {"", formMedia, "end=" + end, own, 403},
			"with an empty token":             {"", formMedia, "end=" + end + "&csrf=", own, 403},
			"with a wrong token":              {"", formMedia, "end=" + end + "&csrf=guess", own, 403},
			"with somebody else's token":      {"", formMedia, "end=" + end + "&csrf=" + other.csrf(), own, 403},
			"with the person's other token":   {"", formMedia, "end=" + end + "&csrf=" + sibling.csrf(), own, 403},
			"with the token twice":            {"", formMedia, good + "&csrf=" + csrf, own, 403},
			"with the token in the query":     {"?csrf=" + csrf, formMedia, "end=" + end, own, 403},
			"with the token in a header":      {"", formMedia, "end=" + end, with(http.Header{session.CSRFHeader: {csrf}}), 403},
			"with everything in the query":    {"?" + good, formMedia, "", own, 400},
			"with the choice in the query":    {"?end=" + end, formMedia, "csrf=" + csrf, own, 400},
			"with two choices":                {"", formMedia, good + "&end=here", own, 400},
			"with a choice that is none":      {"", formMedia, "end=Everywhere&csrf=" + csrf, own, 400},
			"as plain text":                   {"", "text/plain", good, own, 400},
			"as multipart":                    {"", "multipart/form-data; boundary=x", good, own, 400},
			"as JSON":                         {"", "application/json", `{"end":"` + end + `","csrf":"` + csrf + `"}`, own, 400},
			"with a body that cannot be read": {"", formMedia, good + "&x=%zz", own, 400},
			"with a body without end":         {"", formMedia, good + "&x=" + strings.Repeat("x", 1<<20), own, 400},
		} {
			resp := victim.post("/auth/sessions"+c.target, c.kind, c.body, c.header)
			if resp.code != c.want || len(resp.header.Values("Set-Cookie")) != 0 {
				t.Errorf("%s, %s: answered %d, want %d; Set-Cookie %q", end, name, resp.code, c.want, resp.header.Values("Set-Cookie"))
			}
			if resp.header.Get(interruption.Header) == "" || !strings.HasPrefix(resp.header.Get("Content-Type"), "text/html") {
				t.Errorf("%s, %s: a person gets no page that says what krm-foyer refused: %v", end, name, resp.header)
			}
			if victim.list().Total != 2 || other.list().Total != 1 {
				t.Fatalf("%s, %s: ended a session", end, name)
			}
		}
	}
}

// Code needs the header, as for any mutation.
func TestSigningOutEverywhereByCodeNeedsTheProofInTheHeader(t *testing.T) {
	h, _ := newRecordedHarness(t)
	victim, other := h.as(person{h.issuer.URL, "alice"}, firefox), h.as(person{h.issuer.URL, "bob"}, firefox)
	csrf := victim.csrf()
	for name, c := range map[string]struct {
		target, body string
		header       http.Header
	}{
		"another site":           {"", "", http.Header{"Origin": {"https://evil.example"}, session.CSRFHeader: {csrf}}},
		"no origin":              {"", "", http.Header{session.CSRFHeader: {csrf}}},
		"no token":               {"", "", h.own()},
		"somebody else's token":  {"", "", http.Header{"Origin": {h.foyer.URL}, session.CSRFHeader: {other.csrf()}}},
		"the token in the query": {"?csrf=" + csrf + "&" + session.CSRFHeader + "=" + csrf, "", h.own()},
		"the token in the body":  {"", "end=everywhere&csrf=" + csrf, h.own()},
	} {
		resp := victim.post("/auth/logout/everywhere"+c.target, formMedia, c.body, c.header)
		if resp.code != http.StatusForbidden {
			t.Errorf("%s: answered %d", name, resp.code)
		}
		assertSignedIn(t, name, true, victim, other)
	}
	if resp := victim.get("/auth/logout/everywhere"); resp.code != http.StatusMethodNotAllowed {
		t.Errorf("GET /auth/logout/everywhere = %d", resp.code)
	}
	assertSignedIn(t, "a GET", true, victim, other)
}

// A token in a body is a proof in the page's forms and nowhere else.
func TestATokenInABodyCountsNowhereElse(t *testing.T) {
	h, _ := newRecordedHarness(t)
	b := h.as(person{h.issuer.URL, "alice"}, firefox)
	form := url.Values{"end": {"here"}, "csrf": {b.csrf()}, session.CSRFHeader: {b.csrf()}}.Encode()
	for _, target := range []string{"/auth/logout", "/auth/logout?" + form, "/auth/logout/everywhere"} {
		if resp := b.post(target, formMedia, form, h.own()); resp.code != http.StatusForbidden {
			t.Errorf("POST %s answered %d", target, resp.code)
		}
	}
	api, err := kubeapi.New(kubeapi.Config{Path: "/k8s", Server: "https://api.example"})
	if err != nil {
		t.Fatal(err)
	}
	check := h.auth.Check(api, nil)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		request := func(method, target string) *http.Request {
			r := httptest.NewRequestWithContext(t.Context(), method, target, strings.NewReader(form))
			r.Header = h.own()
			r.Header.Set("Content-Type", formMedia)
			r.AddCookie(&http.Cookie{Name: session.CookieName, Value: b.cookie(session.CookieName)}) //nolint:gosec // a request cookie has no attributes
			return r
		}
		if _, refused := h.auth.Token(request(method, "/k8s/api/v1/namespaces?"+form)); refused == nil || refused.Reason != "CSRFProofRequired" {
			t.Errorf("%s: the API half gives a token for it: %v", method, refused)
		}
		w := httptest.NewRecorder()
		asked := request(http.MethodGet, "/auth/check")
		asked.Header.Set(forwardedMethod, method)
		check.ServeHTTP(w, asked)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s: /auth/check answers %d", method, w.Code)
		}
	}
	assertSignedIn(t, "after all of them", true, b)
}

// A browser keeps its Lax cookie back from another site's form. krm-foyer then sees no session,
// and the browser would still obey an answer that clears the cookie.
func TestAnotherSiteSignsNobodyOut(t *testing.T) {
	h, _ := newRecordedHarness(t)
	without := h.browser()
	for _, header := range []http.Header{{"Origin": {"https://evil.example"}}, {"Origin": {"null"}}, {"Sec-Fetch-Site": {"cross-site"}}, nil} {
		for target, body := range map[string]string{
			"/auth/logout": "", "/auth/logout/everywhere": "", "/auth/sessions": "end=here&csrf=x", "/auth/sessions?": "end=everywhere&csrf=x",
		} {
			resp := without.post(target, formMedia, body, header)
			if len(resp.header.Values("Set-Cookie")) != 0 || resp.code < 400 {
				t.Errorf("POST %s with %v: answered %d and Set-Cookie %q", target, header, resp.code, resp.header.Values("Set-Cookie"))
			}
			if strings.Contains(resp.body, "You are signed out") {
				t.Errorf("POST %s with %v: says that the user is signed out", target, header)
			}
		}
	}
}

// The cookie of a session that ended shows no list, and ends nobody else's session.
func TestAnEndedSessionIsToldNothing(t *testing.T) {
	h, _ := newRecordedHarness(t)
	alice := person{h.issuer.URL, "alice"}
	ended, there := h.as(alice, firefox), h.as(alice, safari)
	copied := ended.cookie(session.CookieName)
	csrf := ended.csrf()
	ended.logout(csrf)
	again := func() *browser { ended.setSession(copied); return ended }

	if resp := again().listed(); resp.code != http.StatusUnauthorized || strings.Contains(resp.body, "iPhone") {
		t.Errorf("the list: %d %s", resp.code, resp.body)
	}
	if resp := again().page(); resp.code != http.StatusUnauthorized || strings.Contains(resp.body, "iPhone") ||
		!strings.Contains(resp.body, `href="/auth/login?return_to=%2Fauth%2Fsessions"`) {
		t.Errorf("the page: %d\n%s", resp.code, resp.body)
	}
	if resp := again().everywhere(csrf); resp.code != http.StatusUnauthorized {
		t.Errorf("everywhere, by code: %d", resp.code)
	}
	resp := again().signOut("everywhere", csrf)
	if resp.code != http.StatusUnauthorized || strings.Contains(resp.body, "signed out everywhere") || !strings.Contains(resp.body, "could not tell whose") ||
		!strings.Contains(resp.body, "<h1>You are not signed in</h1>") || strings.Contains(resp.body, "ended already") || strings.Contains(resp.body, "already ended") {
		t.Errorf("everywhere, by the page: %d\n%s", resp.code, resp.body)
	}
	if resp := again().signOut("here", csrf); resp.code != http.StatusOK || ended.cookie(session.CookieName) != "" {
		t.Errorf("here, by the page: %d, cookie %q", resp.code, ended.cookie(session.CookieName))
	}
	assertSignedIn(t, "after an ended session asked", true, there)
	if resp := h.browser().page(); resp.code != http.StatusUnauthorized || resp.header.Get(interruption.Header) != "Unauthorized" {
		t.Errorf("without a cookie, the page: %d", resp.code)
	}
}

// Whose sessions they are comes from the sealed cookie. Nothing else in a request can say.
func TestNoParameterNamesSomebodyElse(t *testing.T) {
	h, _ := newRecordedHarness(t)
	victim := h.as(person{h.issuer.URL, "alice"}, safari)
	attacker := h.as(person{h.issuer.URL, "mallory"}, firefox)
	s, err := h.sessions.Lookup(h.request(t, victim))
	if err != nil {
		t.Fatal(err)
	}
	q := url.Values{}
	header := http.Header{}
	for name, value := range map[string]string{
		"issuer": s.Issuer, "iss": s.Issuer, "subject": s.Subject, "sub": s.Subject, "user": s.Subject, "email": s.Subject,
		"handle": s.Handle(), "session": s.Handle(), "id": s.ID, "person": string(sessionstore.PersonOf(s.Issuer, s.Subject)),
	} {
		q.Set(name, value)
		header.Set("X-"+name, value)
	}
	header.Set("X-Remote-User", s.Subject)
	header.Set("Impersonate-User", s.Subject)

	asJSON := maps.Clone(header)
	asJSON.Set("Accept", "application/json")
	for _, h := range []http.Header{header, asJSON} {
		if resp := attacker.do(http.MethodGet, "/auth/sessions?"+q.Encode(), h); resp.code != http.StatusOK || strings.Contains(resp.body, "iPhone") {
			t.Errorf("the list: %d %s", resp.code, resp.body)
		}
	}
	maps.Copy(header, h.own())
	q.Set("end", "everywhere")
	q.Set("csrf", attacker.csrf())
	if resp := attacker.post("/auth/sessions?"+q.Encode(), formMedia, q.Encode(), header); resp.code != http.StatusOK {
		t.Errorf("everywhere, by the page: %d", resp.code)
	}
	assertSignedIn(t, "after the attacker signed out everywhere by the page", true, victim)
	assertSignedIn(t, "after the attacker signed out everywhere by the page", false, attacker)

	attacker = h.as(person{h.issuer.URL, "mallory"}, firefox)
	header.Set(session.CSRFHeader, attacker.csrf())
	if resp := attacker.post("/auth/logout/everywhere?"+q.Encode(), formMedia, q.Encode(), header); resp.code != http.StatusNoContent {
		t.Errorf("everywhere, by code: %d", resp.code)
	}
	assertSignedIn(t, "after the attacker signed out everywhere by code", true, victim)
}

// The same subject at another issuer is somebody else, and so are an issuer and a subject that
// read the same once they are joined.
func TestPeopleAreToldApartByIssuerAndSubject(t *testing.T) {
	h, _ := newRecordedHarness(t)
	everybody := []person{
		{"https://one.example", "42"}, {"https://two.example", "42"},
		{"https://one.example/a", "b"}, {"https://one.example/", "ab"}, {"https://one.example/ab", ""}, {"https://one.example", "/ab"},
		{"https://one.example", "42\x00"}, {"https://one.example\x00", "42"}, {"https://one.example", "42 "}, {"HTTPS://one.example", "42"},
	}
	browsers := make([]*browser, len(everybody))
	for i, who := range everybody {
		browsers[i] = h.as(who, firefox)
	}
	for i, b := range browsers {
		if list := b.list(); list.Total != 1 || len(list.Sessions) != 1 {
			t.Errorf("%q sees %d sessions, want their own", everybody[i], list.Total)
		}
	}
	for i, b := range browsers {
		b.everywhere(b.csrf())
		assertSignedIn(t, fmt.Sprintf("after %q signed out everywhere", everybody[i]), false, browsers[:i+1]...)
		assertSignedIn(t, fmt.Sprintf("after %q signed out everywhere", everybody[i]), true, browsers[i+1:]...)
	}
}

// A User-Agent is whatever a client likes to send. Only words of krm-foyer's own are shown.
func TestAUserAgentPutsNothingInThePage(t *testing.T) {
	h, _ := newRecordedHarness(t)
	evil := person{h.issuer.URL, "alice"}
	for _, agent := range []string{
		`<script>alert(1)</script> Firefox/1 Linux`, `"><img src=x onerror=alert(1)> Firefox/1`, "Firefox/1\x00\x1b[31m\r\nSet-Cookie: a=b",
		"{{.CSRFToken}} Chrome/1", "\u202eFirefox/1 evil", strings.Repeat("A", 100<<10), "Firefox/1 " + strings.Repeat("<b>", 30<<10), "",
	} {
		h.as(evil, agent)
	}
	b := h.as(evil, firefox)
	// Over the wire too: krm-foyer takes the login, and a header of this size.
	big := h.browser()
	big.login(alice, "/")
	if resp := big.do(http.MethodGet, "/auth/sessions", http.Header{"User-Agent": {strings.Repeat("<i>", 33<<10)}, "Sec-Fetch-Dest": {"document"}}); resp.code != http.StatusOK || strings.Contains(resp.body, "<i>") {
		t.Errorf("a page for a User-Agent of 100 kB: %d", resp.code)
	}
	known := []string{"Firefox on Linux", "Firefox", "Chrome", "Unknown browser"}
	for _, d := range devices(b.list()) {
		if !slices.Contains(known, d) {
			t.Errorf("a session is called %.100q", d)
		}
	}
	page := b.page()
	for _, bad := range []string{"<script", "alert(1)", "onerror", "\x1b", "\x00", "AAAA", "<b>", "evil"} {
		if strings.Contains(page.body, bad) {
			t.Errorf("the page holds %q", bad)
		}
	}
	if len(page.body) > 16<<10 {
		t.Errorf("the page is %d bytes", len(page.body))
	}
}

// A person's own name is text on the page too.
func TestASubjectIsNotMarkup(t *testing.T) {
	h, _ := newRecordedHarness(t)
	page := h.as(person{h.issuer.URL, `<script>alert(1)</script>`}, firefox).page()
	if strings.Contains(page.body, "<script") || !strings.Contains(page.body, "&lt;script&gt;") {
		t.Errorf("the page:\n%s", page.body)
	}
}

// However many sessions somebody has, the page shows a hundred of them and says how many more
// there are. Signing out everywhere ends every one, those not shown too.
func TestVeryManySessions(t *testing.T) {
	const others = 1700
	h, valkey := newRecordedHarness(t)
	who := person{h.issuer.URL, "alice"}
	oldest := h.as(who, firefox)
	other := h.as(person{h.issuer.URL, "bob"}, firefox)
	copies := []*browser{h.as(who, safari)}
	now := h.clock.Now()
	for i := range others {
		rec := sessionstore.Record{Began: now, Used: now, Ends: now.Add(2*time.Hour + time.Duration(i)*time.Second), Device: "Samsung Internet on ChromeOS"}
		if err := h.store.Record(t.Context(), sessionstore.ID{Person: sessionstore.PersonOf(who.issuer, who.subject), Handle: fmt.Sprint(i)}, rec); err != nil {
			t.Fatal(err)
		}
	}
	list := oldest.list()
	if len(list.Sessions) != 100 || list.Total != others+2 || !list.Sessions[0].Current {
		t.Errorf("listed %d of %d, its own first: %v", len(list.Sessions), list.Total, list.Sessions[0].Current)
	}
	page := oldest.page()
	if strings.Count(page.body, "<li>") != 100 || !strings.Contains(page.body, fmt.Sprintf("And %d more", others+2-100)) {
		t.Errorf("the page shows %d sessions, and does not say how many more there are", strings.Count(page.body, "<li>"))
	}
	if len(page.body) > 100<<10 {
		t.Errorf("the page is %d bytes", len(page.body))
	}
	if resp := oldest.signOut("everywhere", oldest.csrf()); resp.code != http.StatusOK {
		t.Fatalf("everywhere: %d", resp.code)
	}
	if keys := valkey.Keys(); len(keys) != 2 { // bob's record and index
		t.Errorf("%d keys are left, want somebody else's two", len(keys))
	}
	assertSignedIn(t, "after signing out everywhere", false, copies...)
	assertSignedIn(t, "after signing out everywhere", true, other)
}

// Without a store there is no list, and nobody is told that there is one, or that they are
// signed out everywhere.
func TestWithoutAStoreThereIsNoList(t *testing.T) {
	h := newHarness(t)
	here, there := h.browser(), h.browser()
	here.login(alice, "/")
	there.login(alice, "/")
	csrf := here.csrf()
	if _, s := here.session(); s.SessionsRecorded == nil || *s.SessionsRecorded {
		t.Error("/auth/session does not say that no sessions are recorded")
	}
	page := here.page()
	if page.code != http.StatusOK || !strings.Contains(page.body, "does not keep a list") || !strings.Contains(page.body, `id="here"`) ||
		strings.Contains(page.body, `value="everywhere"`) || strings.Contains(page.body, "<li>") {
		t.Errorf("the page: %d\n%s", page.code, page.body)
	}
	for name, resp := range map[string]response{"the list": here.listed(), "everywhere": here.everywhere(csrf)} {
		if resp.code != http.StatusNotImplemented || resp.header.Get(interruption.Header) != "NotImplemented" {
			t.Errorf("%s: %d %s", name, resp.code, resp.body)
		}
	}
	resp := here.signOut("everywhere", csrf)
	if resp.code != http.StatusNotImplemented || !strings.Contains(resp.body, "Nothing was ended") || !strings.Contains(resp.body, `id="here"`) {
		t.Errorf("everywhere, by the page: %d\n%s", resp.code, resp.body)
	}
	assertSignedIn(t, "after everywhere was refused", true, here, there)
	if resp := here.signOut("here", csrf); resp.code != http.StatusOK || strings.Contains(resp.body, "not confirmed") {
		t.Errorf("here: %d\n%s", resp.code, resp.body)
	}
	assertSignedIn(t, "after signing out here", false, here)
	assertSignedIn(t, "after signing out here", true, there)
}

// While the store cannot be reached, everywhere ends nothing and says so, and the page shows no
// list and claims nothing. Signing out here works, and says what is not certain.
func TestSignOutWhileTheStoreIsDown(t *testing.T) {
	h, valkey := newRecordedHarness(t)
	alice := person{h.issuer.URL, "alice"}
	here, there := h.as(alice, firefox), h.as(alice, safari)
	csrf := here.csrf()
	if _, s := here.session(); s.SessionsRecorded == nil || !*s.SessionsRecorded {
		t.Error("/auth/session does not say that sessions are recorded")
	}
	valkey.Close()

	page := here.page()
	if page.code != http.StatusServiceUnavailable || !strings.Contains(page.body, "cannot reach its record") ||
		!strings.Contains(page.body, `id="here"`) || strings.Contains(page.body, "<li>") {
		t.Errorf("the page: %d\n%s", page.code, page.body)
	}
	if resp := here.listed(); resp.code != http.StatusServiceUnavailable {
		t.Errorf("the list: %d %s", resp.code, resp.body)
	}
	if resp := here.everywhere(csrf); resp.code != http.StatusServiceUnavailable || !strings.Contains(resp.body, "not confirmed") || resp.header.Get("Retry-After") == "" {
		t.Errorf("everywhere, by code: %d %s", resp.code, resp.body)
	}
	resp := here.signOut("everywhere", csrf)
	if resp.code != http.StatusServiceUnavailable || !strings.Contains(resp.body, "It is not confirmed that you are signed out everywhere") ||
		strings.Contains(resp.body, "<h1>You are signed out") || len(resp.header.Values("Set-Cookie")) != 0 {
		t.Errorf("everywhere, by the page: %d\n%s", resp.code, resp.body)
	}
	assertSignedIn(t, "after everywhere failed", true, here, there)

	cookie := here.cookie(session.CookieName)
	resp = here.signOut("here", csrf)
	if resp.code != http.StatusOK || !strings.Contains(resp.body, "not confirmed everywhere") || here.cookie(session.CookieName) != "" {
		t.Errorf("here: %d\n%s", resp.code, resp.body)
	}
	// Another tab, or a second click: there is no cookie any more, and nothing has changed.
	if again := here.signOut("here", csrf); again.code != http.StatusOK || !strings.Contains(again.body, "not confirmed everywhere") {
		t.Errorf("here, once more: %d\n%s", again.code, again.body)
	}
	here.setSession(cookie)
	assertSignedIn(t, "after signing out here", false, here)

	// Back again: nothing was ended meanwhile but that one, and the other can end them all.
	if err := valkey.Restart(); err != nil {
		t.Fatal(err)
	}
	h.restart(h.keys)
	assertSignedIn(t, "once the store is back", true, there)
	if resp := there.everywhere(there.csrf()); resp.code != http.StatusNoContent {
		t.Errorf("everywhere, once the store is back: %d", resp.code)
	}
	assertSignedIn(t, "once it is done", false, there)
}

// A cookie that this process cannot open may be a session at another, which has the key. So
// nothing is said to have ended, here or everywhere.
func TestSignOutWithACookieThatDoesNotOpen(t *testing.T) {
	h, _ := newRecordedHarness(t)
	here := h.as(person{h.issuer.URL, "alice"}, firefox)
	cookie, csrf := here.cookie(session.CookieName), here.csrf()
	keys := h.keys
	h.restart(testKeys(t, strangerKey))

	resp := here.signOut("everywhere", csrf)
	if resp.code != http.StatusUnauthorized || !strings.Contains(resp.body, "<h1>You are not signed in</h1>") || !strings.Contains(resp.body, "could not tell whose") {
		t.Errorf("everywhere: %d\n%s", resp.code, resp.body)
	}
	here.setSession(cookie)
	resp = here.signOut("here", csrf)
	if resp.code != http.StatusOK || !strings.Contains(resp.body, "not confirmed everywhere") || here.cookie(session.CookieName) != "" {
		t.Errorf("here: %d, cookie %q\n%s", resp.code, here.cookie(session.CookieName), resp.body)
	}
	// Without a cookie there is nothing to end, and the page says no more than that.
	resp = here.signOut("here", csrf)
	if resp.code != http.StatusOK || strings.Contains(resp.body, "not confirmed") || strings.Contains(resp.body, "has ended") ||
		!strings.Contains(resp.body, "no session on this site any more") {
		t.Errorf("without a cookie: %d\n%s", resp.code, resp.body)
	}

	// It was open all along, for who has the key.
	h.restart(keys)
	here.setSession(cookie)
	assertSignedIn(t, "at a process with the key", true, here)
}

// The page after a logout is open to anybody's link. It looks whether it is true, and never
// says that anything ended elsewhere.
func TestALinkToLoggedOutMisleadsNobody(t *testing.T) {
	h, _ := newRecordedHarness(t)
	signedIn := h.as(person{h.issuer.URL, "alice"}, firefox)
	for _, query := range []string{"", "?confirmed=false", "?everywhere=true", "?Everywhere=true&confirmed=true&end=everywhere"} {
		if page := signedIn.get("/auth/logged-out" + query); !strings.Contains(page.body, "You are still signed in") || strings.Contains(page.body, "You are signed out") {
			t.Errorf("signed in, %q:\n%s", query, page.body)
		}
		if page := h.browser().get("/auth/logged-out" + query); !strings.Contains(page.body, "<h1>You are signed out</h1>") || strings.Contains(page.body, "All your sessions") {
			t.Errorf("signed out, %q:\n%s", query, page.body)
		}
	}
}

// "Not confirmed" has causes that the page cannot tell apart: a store that cannot be reached,
// and a cookie that this pod cannot open, about which nobody goes on trying anything. What the
// page says holds for each.
func TestThePageClaimsNoCauseItDoesNotKnow(t *testing.T) {
	h, _ := newRecordedHarness(t)
	page := h.browser().get("/auth/logged-out?confirmed=false")
	for _, claim := range []string{"cannot reach", "could not reach", "It keeps trying", "has ended.", "had already ended"} {
		if strings.Contains(page.body, claim) {
			t.Errorf("it claims %q:\n%s", claim, page.body)
		}
	}
	if !strings.Contains(page.body, "not confirmed everywhere") || !strings.Contains(page.body, "until that session expires") {
		t.Errorf("it does not say what may still be so:\n%s", page.body)
	}
	// Without a store there is nothing that could confirm it, and no such answer either.
	if page := newHarness(t).browser().get("/auth/logged-out?confirmed=false"); strings.Contains(page.body, "not confirmed") {
		t.Errorf("without a store:\n%s", page.body)
	}
}

// Every answer a person can get here is a page that is not kept, not framed, and runs nothing.
func TestTheSessionPagesHeaders(t *testing.T) {
	h, _ := newRecordedHarness(t)
	b := h.as(person{h.issuer.URL, "alice"}, firefox)
	csrf := b.csrf()
	answers := map[string]response{"the page": b.page(), "a refused form": b.signOut("here", "guess"), "no form": b.signOut("nowhere", csrf)}
	answers["signed out"] = b.signOut("everywhere", csrf)
	for name, resp := range answers {
		for k, want := range map[string]string{"Cache-Control": "no-store", "Content-Security-Policy": pages.CSP, "X-Content-Type-Options": "nosniff"} {
			if got := resp.header.Values(k); !slices.Equal(got, []string{want}) {
				t.Errorf("%s: %s = %q, want %q", name, k, got, want)
			}
		}
		if strings.Contains(resp.body, "<script") || strings.Contains(resp.body, "style=") {
			t.Errorf("%s runs or styles something inline", name)
		}
	}
	// With no-referrer, a browser posts the forms with "Origin: null", and both are refused.
	for _, name := range []string{"the page", "a refused form"} {
		if got := answers[name].header.Get("Referrer-Policy"); got != "same-origin" {
			t.Errorf("%s: Referrer-Policy is %q", name, got)
		}
	}
	if !strings.Contains(pages.CSP, "frame-ancestors 'none'") || !strings.Contains(pages.CSP, "form-action 'self'") {
		t.Errorf("the policy is %q", pages.CSP)
	}
}
