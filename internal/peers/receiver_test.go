package peers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/metrics"
	"github.com/ConfigButler/krm-foyer/internal/session"
)

const (
	keyText      = "c2Vzc2lvbi1rZXktZm9yLWtybS1mb3llci10ZXN0cyE=" //nolint:gosec // a test key
	otherKeyText = "YW5vdGhlci1kZXBsb3ltZW50LXRlc3Qta2V5LTMyYnk=" //nolint:gosec // a test key
)

func parseKeys(t testing.TB, text string) *session.Keys {
	t.Helper()
	keys, err := session.ParseKeys([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

// handleOf is the handle of the session with this ID: what a pod sends.
func handleOf(id any) string { return session.Session{ID: fmt.Sprint(id)}.Handle() }

// noticeOf is a genuine notice for handle, of a pod whose clock says at.
func noticeOf(t testing.TB, handle string, at time.Time) []byte {
	t.Helper()
	plain, err := json.Marshal(notice{Version: 1, Handle: handle, Sent: at.UnixMilli()})
	if err != nil {
		t.Fatal(err)
	}
	return parseKeys(t, keyText).For(session.PodNotice).Seal(plain, noticeContext)
}

// recorder is a list that several goroutines write to.
type recorder[T any] struct {
	mu   sync.Mutex
	list []T
}

func (r *recorder[T]) add(v T) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.list = append(r.list, v)
}

func (r *recorder[T]) all() []T {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.list)
}

// logs is a log that several goroutines write to.
type logs struct{ recorder[string] }

func (l *logs) Write(p []byte) (int, error) { l.add(string(p)); return len(p), nil }
func (l *logs) String() string              { return strings.Join(l.all(), "") }
func (l *logs) logger() *slog.Logger        { return slog.New(slog.NewJSONHandler(l, nil)) }

func scrape(m *metrics.Metrics) string {
	w := httptest.NewRecorder()
	m.Handler().ServeHTTP(w, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/metrics", nil))
	return w.Body.String()
}

// counted is the value of one of the two counters.
func counted(t testing.TB, m *metrics.Metrics, name, result string) int {
	t.Helper()
	prefix := fmt.Sprintf("krm_foyer_logout_notices%s_total{result=%q} ", name, result)
	for line := range strings.Lines(scrape(m)) {
		if rest, ok := strings.CutPrefix(line, prefix); ok {
			var n int
			if _, err := fmt.Sscan(rest, &n); err != nil {
				t.Fatal(err)
			}
			return n
		}
	}
	t.Fatalf("no %s", prefix)
	return 0
}

// listener is a Receiver as krm-foyer serves it, on a local port, and what it ended.
type listener struct {
	url, addr string
	ended     recorder[string]
	metrics   *metrics.Metrics
	logs      logs
}

func listen(t *testing.T, change ...func(*http.Server)) *listener {
	t.Helper()
	l := &listener{metrics: metrics.New()}
	srv := NewReceiver(ReceiverConfig{
		Sealer: parseKeys(t, keyText).For(session.PodNotice), End: l.ended.add, Logger: l.logs.logger(), Metrics: l.metrics,
	}).Server("")
	for _, c := range change {
		c(srv)
	}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	l.addr = ln.Addr().String()
	l.url = "http://" + l.addr
	return l
}

// answer is everything a caller learns.
type answer struct {
	status int
	header http.Header
	body   string
}

func (l *listener) request(t *testing.T, method, path string, body []byte) answer {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), method, l.url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	target, err := url.ParseRequestURI(path)
	if err != nil {
		t.Fatal(err)
	}
	target.Scheme, target.Host = "http", l.addr
	r.URL = target
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	resp.Header.Del("Date")
	return answer{resp.StatusCode, resp.Header, string(b)}
}

// refuses checks that a request ends nothing, is counted, and learns nothing.
func (l *listener) refuses(t *testing.T, method, path string, body []byte) {
	t.Helper()
	before, ended := counted(t, l.metrics, "_received", "refused"), len(l.ended.all())
	got := l.request(t, method, path, body)
	if got.status != http.StatusNotFound || got.body != "" {
		t.Errorf("answered %d %q, want an empty 404", got.status, got.body)
	}
	for name := range got.header {
		if name != "Content-Length" && name != "Connection" {
			t.Errorf("the refusal has a %s header: %q", name, got.header[name])
		}
	}
	if n := len(l.ended.all()); n != ended {
		t.Errorf("it ended the responses of %q", l.ended.all()[ended:])
	}
	if n := counted(t, l.metrics, "_received", "refused"); n != before+1 {
		t.Errorf("%d refusals counted, want 1", n-before)
	}
}

// A genuine notice ends its session's responses, and no more: also one as old, or as far
// ahead, as two pods' clocks may differ.
func TestANoticeEndsItsSession(t *testing.T) {
	l := listen(t)
	for name, age := range map[string]time.Duration{"new": 0, "almost too old": 50 * time.Second, "a clock ahead": -50 * time.Second} {
		t.Run(name, func(t *testing.T) {
			ended, accepted := len(l.ended.all()), counted(t, l.metrics, "_received", "accepted")
			handle := handleOf(name)
			if got := l.request(t, http.MethodPost, Path, noticeOf(t, handle, time.Now().Add(-age))); got.status != http.StatusNoContent {
				t.Errorf("answered %d", got.status)
			}
			if got := l.ended.all()[ended:]; !slices.Equal(got, []string{handle}) {
				t.Errorf("ended %q, want %q", got, handle)
			}
			if n := counted(t, l.metrics, "_received", "accepted"); n != accepted+1 {
				t.Errorf("%d counted as accepted, want 1", n-accepted)
			}
		})
	}
	if n := counted(t, l.metrics, "_received", "refused"); n != 0 {
		t.Errorf("%d refused", n)
	}
}

// What an attacker who reaches the listener can try: each ends nothing, and they all get
// the same answer.
func TestForgedNoticesEndNothing(t *testing.T) {
	l := listen(t)
	keys := parseKeys(t, keyText)
	ours := keys.For(session.PodNotice)
	handle, now := handleOf("alice"), time.Now()
	good := notice{Version: 1, Handle: handle, Sent: now.UnixMilli()}
	plain := func(change func(*notice)) []byte {
		n := good
		change(&n)
		b, _ := json.Marshal(n)
		return b
	}
	same := plain(func(*notice) {})
	sealed := func(change func(*notice)) []byte { return ours.Seal(plain(change), noticeContext) }

	// A real session cookie: the same keys made it, and whoever holds a browser has one.
	sessions, err := session.New(session.Config{Keys: keys, Origin: "https://foyer.example.test", AbsoluteTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	if err := sessions.Start(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil),
		session.Session{IDToken: "token", TokenExpiry: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	cookie := w.Result().Cookies()[0].Value
	rawCookie, err := base64.RawURLEncoding.DecodeString(cookie)
	if err != nil {
		t.Fatal(err)
	}
	genuine := sealed(func(*notice) {})

	for name, body := range map[string][]byte{
		"empty":                          {},
		"garbage":                        []byte("not a notice"),
		"not sealed":                     same,
		"only the handle":                []byte(handle),
		"base64 of a genuine one":        []byte(base64.StdEncoding.EncodeToString(genuine)),
		"another deployment's key":       parseKeys(t, otherKeyText).For(session.PodNotice).Seal(same, noticeContext),
		"a session cookie":               []byte(cookie),
		"a session cookie, decoded":      rawCookie,
		"the payload as session cookie":  keys.For(session.SessionCookie).Seal(same, session.CookieName),
		"the payload as login cookie":    keys.For(session.LoginCookie).Seal(same, "__Host-krm-foyer-login"),
		"sealed for a session, as ours":  keys.For(session.SessionCookie).Seal(same, noticeContext),
		"sealed for a login, as ours":    keys.For(session.LoginCookie).Seal(same, noticeContext),
		"ours, for something else":       ours.Seal(same, "something else"),
		"older than a minute":            sealed(func(n *notice) { n.Sent = now.Add(-61 * time.Second).UnixMilli() }),
		"from the future":                sealed(func(n *notice) { n.Sent = now.Add(70 * time.Second).UnixMilli() }),
		"without a time":                 sealed(func(n *notice) { n.Sent = 0 }),
		"a time before all":              sealed(func(n *notice) { n.Sent = -1 << 63 }),
		"a time after all":               sealed(func(n *notice) { n.Sent = 1<<63 - 1 }),
		"another version":                sealed(func(n *notice) { n.Version = 2 }),
		"no handle":                      sealed(func(n *notice) { n.Handle = "" }),
		"a short handle":                 sealed(func(n *notice) { n.Handle = handle[:42] }),
		"a long handle":                  sealed(func(n *notice) { n.Handle = handle + "A" }),
		"a handle that is not base64url": sealed(func(n *notice) { n.Handle = handle[:42] + "+" }),
		"sealed, not JSON":               ours.Seal([]byte("not JSON"), noticeContext),
		"sealed, empty":                  ours.Seal(nil, noticeContext),
		"an unknown field":               ours.Seal(append([]byte(`{"everyone":true,`), same[1:]...), noticeContext),
		"two documents":                  ours.Seal(append(slices.Clone(same), same...), noticeContext),
		// Genuine in everything but its size.
		"too large":          ours.Seal(append(slices.Clone(same), bytes.Repeat([]byte(" "), maxNotice)...), noticeContext),
		"far too large":      append(slices.Clone(genuine), make([]byte, 1<<20)...),
		"a byte more":        append(slices.Clone(genuine), 0),
		"two notices":        append(slices.Clone(genuine), genuine...),
		"cut short":          genuine[:len(genuine)-1],
		"only the header":    genuine[:9],
		"a genuine one late": genuine[len(genuine)/2:],
	} {
		t.Run(name, func(t *testing.T) { l.refuses(t, http.MethodPost, Path, body) })
	}
	t.Run("tampered at every byte", func(t *testing.T) {
		for i := range genuine {
			for _, bit := range []byte{0x01, 0x80} {
				changed := slices.Clone(genuine)
				changed[i] ^= bit
				l.refuses(t, http.MethodPost, Path, changed)
			}
		}
	})
	// The same one, left alone, is accepted: what was refused was refused for its change.
	if got := l.request(t, http.MethodPost, Path, genuine); got.status != http.StatusNoContent || len(l.ended.all()) != 1 {
		t.Errorf("the genuine notice got %d and ended %q", got.status, l.ended.all())
	}
	// Anyone who reaches the port can cause refusals. They are counted each, and logged as a
	// few lines.
	if n := strings.Count(l.logs.String(), "\n"); n == 0 || n > 3 {
		t.Errorf("%d log lines about them, want a few", n)
	}
}

// A notice may be 512 bytes, as docs/design.md says, and not one more.
func TestTheSizeOfANotice(t *testing.T) {
	l := listen(t)
	ofSize := func(size int) []byte {
		plain, _ := json.Marshal(notice{Version: 1, Handle: handleOf("alice"), Sent: time.Now().UnixMilli()})
		sealer := parseKeys(t, keyText).For(session.PodNotice)
		spaces := size - len(sealer.Seal(plain, noticeContext))
		sealed := sealer.Seal(append(plain, bytes.Repeat([]byte(" "), spaces)...), noticeContext)
		if len(sealed) != size {
			t.Fatalf("%d bytes, want %d", len(sealed), size)
		}
		return sealed
	}
	if got := l.request(t, http.MethodPost, Path, ofSize(512)); got.status != http.StatusNoContent {
		t.Errorf("512 bytes got %d", got.status)
	}
	l.refuses(t, http.MethodPost, Path, ofSize(513))
}

// In a rollout, pods of two releases tell each other. A notice as the first release sealed it
// still opens, and this one writes the same. Changing a label or the format fails here, and
// takes two releases.
func TestTheFormatOfANotice(t *testing.T) {
	const (
		sealed = "AQCNvGw+of58hHu1fMpNdla+PuqoUfG+AjZElGkUnOO6NSmHhcG9rej/OIcwvoYkmJau0tv58HbOLQaPKxVXhFiBsflePy3MG8sfOg8oZCLWfwZeloY83nB6ATTaTQGOR20NHHSwBgz/ano3gjV7AQYXVvMgTAx9"
		plain  = `{"v":1,"handle":"Qm37uBd9gMBCQheyS0yaux0ghyPEwBJwnvF4e8ktJEM","sent":1798804800000}`
	)
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := parseKeys(t, keyText).For(session.PodNotice).Open(raw, noticeContext); err != nil || string(got) != plain {
		t.Errorf("it opens as %q, %v", got, err)
	}
	if got, _ := json.Marshal(notice{Version: noticeVersion, Handle: handleOf("alice"), Sent: 1798804800000}); string(got) != plain {
		t.Errorf("this release writes %s, and the first wrote %s", got, plain)
	}
	// Whole and genuine: its age is all that is wrong with it.
	l := listen(t)
	l.refuses(t, http.MethodPost, Path, raw)
	if !strings.Contains(l.logs.String(), "older than a minute") {
		t.Errorf("it was refused for another reason:\n%s", &l.logs)
	}
}

// The listener has one method and one path, also for a genuine notice.
func TestOnlyOneRoute(t *testing.T) {
	l := listen(t)
	genuine := noticeOf(t, handleOf("alice"), time.Now())
	for _, route := range []string{
		"OPTIONS *", "GET /notice", "HEAD /notice", "PUT /notice", "PATCH /notice", "DELETE /notice", "OPTIONS /notice", "NOTICE /notice",
		"POST /", "POST /notice/", "POST //notice", "POST /./notice", "POST /%6eotice", "POST /Notice", "POST /notice?all=true", "POST /notice?",
		"GET /", "GET /healthz", "GET /readyz", "GET /metrics", "GET /auth/session", "POST /auth/logout", "GET /k8s/api",
		"GET /stream/v1", "GET /_foyer/foyer.js", "GET /debug/pprof/",
	} {
		t.Run(route, func(t *testing.T) {
			method, path, _ := strings.Cut(route, " ")
			l.refuses(t, method, path, genuine)
		})
	}
}

// A caller that sends slowly, or nothing more, is cut off and ends nothing, also when
// what it sent would have become a genuine notice.
func TestASlowNoticeIsCutOff(t *testing.T) {
	const timeout = 300 * time.Millisecond
	l := listen(t, func(srv *http.Server) {
		for name, d := range map[string]time.Duration{"read header": srv.ReadHeaderTimeout, "read": srv.ReadTimeout,
			"write": srv.WriteTimeout, "idle": srv.IdleTimeout} {
			if d <= 0 || d > time.Minute {
				t.Errorf("the %s timeout is %v", name, d)
			}
		}
		if srv.ReadHeaderTimeout != 5*time.Second || srv.ReadTimeout != 5*time.Second { // docs/design.md says so
			t.Errorf("a notice may take %v, its headers %v", srv.ReadTimeout, srv.ReadHeaderTimeout)
		}
		if srv.MaxHeaderBytes <= 0 || srv.MaxHeaderBytes > 16<<10 {
			t.Errorf("headers may be %d bytes", srv.MaxHeaderBytes)
		}
		srv.ReadHeaderTimeout, srv.ReadTimeout = timeout, timeout
	})
	genuine := noticeOf(t, handleOf("alice"), time.Now())
	head := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: pod\r\nContent-Length: %d\r\n\r\n", Path, len(genuine))
	for name, sent := range map[string][]byte{
		"half a header": []byte(head[:20]),
		"no body":       []byte(head),
		"half a body":   append([]byte(head), genuine[:len(genuine)/2]...),
		"a byte short":  append([]byte(head), genuine[:len(genuine)-1]...),
	} {
		t.Run(name, func(t *testing.T) {
			conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", l.addr)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			if _, err := conn.Write(sent); err != nil {
				t.Fatal(err)
			}
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			if _, err := io.Copy(io.Discard, conn); errors.Is(err, context.DeadlineExceeded) || isTimeout(err) {
				t.Error("the connection is still open")
			}
		})
	}
	if ended := l.ended.all(); len(ended) != 0 {
		t.Errorf("a notice that never arrived whole ended %q", ended)
	}
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// A notice is worth nothing in a browser: its value is no session and no login.
func TestANoticeIsNoCookie(t *testing.T) {
	keys := parseKeys(t, keyText)
	sessions, err := session.New(session.Config{Keys: keys, Origin: "https://foyer.example.test", AbsoluteTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	genuine := noticeOf(t, handleOf("alice"), time.Now())
	if _, err := keys.For(session.PodNotice).Open(genuine, noticeContext); err != nil {
		t.Fatalf("the notice is not genuine: %v", err)
	}
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	r.AddCookie(&http.Cookie{Name: session.CookieName, Value: base64.RawURLEncoding.EncodeToString(genuine)}) //nolint:gosec // a request cookie has no attributes
	if s, err := sessions.Lookup(r); !errors.Is(err, session.ErrNoSession) {
		t.Errorf("as a session cookie it is %+v, %v", s, err)
	}
	for _, purpose := range []session.Purpose{session.SessionCookie, session.LoginCookie} {
		for _, name := range []string{session.CookieName, "__Host-krm-foyer-login", noticeContext} {
			if _, err := keys.For(purpose).Open(genuine, name); err == nil {
				t.Errorf("it opens as a %s named %s", purpose, name)
			}
		}
	}
}

// A notice sent again within its minute ends what its session has open by then, which a
// copy of the cookie may have opened since, and nothing of anybody else's.
func TestAReplayEndsOnlyThatSession(t *testing.T) {
	sessions, err := session.New(session.Config{Keys: parseKeys(t, keyText), Origin: "https://foyer.example.test", AbsoluteTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	r := NewReceiver(ReceiverConfig{Sealer: parseKeys(t, keyText).For(session.PodNotice), End: sessions.EndResponses,
		Logger: slog.New(slog.DiscardHandler)})
	alice := session.Session{ID: "alice", Expires: time.Now().Add(time.Hour)}
	bob := session.Session{ID: "bob", Expires: time.Now().Add(time.Hour)}
	genuine, bobs := noticeOf(t, alice.Handle(), time.Now()), sessions.Watch(t.Context(), bob)
	for range 3 {
		open := sessions.Watch(t.Context(), alice)
		if open(t.Context()) != nil {
			t.Fatal("a response opened after the notice is not live")
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, Path, bytes.NewReader(genuine)))
		if w.Code != http.StatusNoContent || open(t.Context()) == nil {
			t.Errorf("answered %d, and the session's response is live: %v", w.Code, open(t.Context()) == nil)
		}
		if bobs(t.Context()) != nil {
			t.Fatal("another session's response ended")
		}
	}
}

// FuzzNotice states the boundary from the attacker's side. What they make up ends nothing.
// A genuine notice ends its session unchanged, at the one route, and nothing after any
// change. And even what a pod with the keys seals ends one session at most, named in full,
// and only within a minute of its time.
func FuzzNotice(f *testing.F) {
	const (
		madeUp  = iota // the bytes as they are
		changed        // a genuine notice with the bytes XORed over it, and appended past its end
		sealed         // the bytes, sealed by a pod
		kinds
	)
	ours := parseKeys(f, keyText).For(session.PodNotice)
	plain, _ := json.Marshal(notice{Version: 1, Handle: handleOf("alice"), Sent: time.Now().UnixMilli()})
	f.Add(uint8(madeUp), http.MethodPost, Path, plain)
	f.Add(uint8(madeUp), http.MethodPost, Path, parseKeys(f, otherKeyText).For(session.PodNotice).Seal(plain, noticeContext))
	f.Add(uint8(changed), http.MethodPost, Path, []byte{})
	f.Add(uint8(changed), http.MethodPost, Path, []byte{0, 1})
	f.Add(uint8(changed), http.MethodPost, Path, make([]byte, 200))
	f.Add(uint8(changed), http.MethodGet, Path, []byte{})
	f.Add(uint8(changed), http.MethodPost, "/", []byte{})
	f.Add(uint8(sealed), http.MethodPost, Path, plain)
	f.Add(uint8(sealed), http.MethodPost, Path, []byte(`{"v":1,"handle":"*","sent":1}`))
	f.Fuzz(func(t *testing.T, kind uint8, method, path string, body []byte) {
		kind %= kinds
		genuine := noticeOf(t, handleOf("alice"), time.Now())
		sent := body
		switch kind {
		case changed:
			sent = slices.Clone(genuine)
			for i, b := range body {
				if i < len(genuine) {
					sent[i] ^= b
				} else {
					sent = append(sent, b)
				}
			}
		case sealed:
			sent = ours.Seal(body, noticeContext)
		}
		var ended []string
		r := NewReceiver(ReceiverConfig{Sealer: ours, End: func(h string) { ended = append(ended, h) }, Logger: slog.New(slog.DiscardHandler)})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, &http.Request{Method: method, URL: &url.URL{Path: path}, RequestURI: path, Header: http.Header{},
			Body: io.NopCloser(bytes.NewReader(sent)), ContentLength: int64(len(sent))})
		route := method == "POST" && path == "/notice"
		if (w.Code == http.StatusNoContent) != (len(ended) == 1) || len(ended) > 1 || (!route && len(ended) != 0) {
			t.Fatalf("%q %q answered %d and ended %q", method, path, w.Code, ended)
		}
		switch kind {
		case madeUp:
			if len(ended) != 0 {
				t.Fatalf("made-up bytes ended %q", ended)
			}
		case changed:
			if same := bytes.Equal(sent, genuine); route && same != (len(ended) == 1) {
				t.Fatalf("a genuine notice, unchanged: %v, ended %q", same, ended)
			}
		case sealed:
			if len(ended) == 0 {
				return
			}
			var said struct {
				Handle string
				Sent   int64
			}
			if err := json.Unmarshal(body, &said); err != nil || said.Handle != ended[0] || len(ended[0]) != 43 ||
				time.Since(time.UnixMilli(said.Sent)).Abs() > 61*time.Second {
				t.Fatalf("the payload %q (%v) ended %q", body, err, ended)
			}
		}
	})
}
