package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/metrics"
	"github.com/ConfigButler/krm-foyer/internal/peers"
	"github.com/ConfigButler/krm-foyer/internal/session"
)

// freePort is a port that is free at 127.0.0.1 and 127.0.0.2. The second stands for another
// pod: this process's interfaces have the first address alone, so krm-foyer's own check of
// which pod is itself tells them apart.
func freePort(t *testing.T) string {
	t.Helper()
	for range 20 {
		a, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		_, port, _ := net.SplitHostPort(a.Addr().String())
		b, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.2:"+port)
		_ = a.Close()
		if err == nil {
			_ = b.Close()
			return port
		}
	}
	t.Fatal("no port is free at both addresses")
	return ""
}

// signedIn is a browser with a session, as the keys of loginArgs seal one.
type signedIn struct {
	cookie       *http.Cookie
	csrf, handle string
}

func signIn(t *testing.T) signedIn {
	t.Helper()
	keys, err := session.ParseKeys([]byte(testSessionKeys))
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := session.New(session.Config{Keys: keys, Origin: "https://foyer.example.test", AbsoluteTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	w, r := httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	if err := sessions.Start(w, r, session.Session{IDToken: "the-id-token", TokenExpiry: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	r.AddCookie(w.Result().Cookies()[0])
	s, err := sessions.Lookup(r)
	if err != nil {
		t.Fatal(err)
	}
	return signedIn{w.Result().Cookies()[0], s.CSRFToken, s.Handle()}
}

func (s signedIn) request(t *testing.T, method, url string) *http.Request {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.AddCookie(s.cookie)
	r.Header.Set("Origin", "https://foyer.example.test")
	r.Header.Set(session.CSRFHeader, s.csrf)
	return r
}

// logout signs s out at a krm-foyer, which must not take long about it.
func (s signedIn) logout(t *testing.T, origin string) {
	t.Helper()
	start := time.Now()
	resp, err := http.DefaultClient.Do(s.request(t, http.MethodPost, origin+"/auth/logout"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if took := time.Since(start); resp.StatusCode != http.StatusNoContent || took > time.Second {
		t.Errorf("the logout got %d after %v", resp.StatusCode, took)
	}
}

// Two krm-foyers as their command lines make them. A logout at one aborts the native watch
// that the same session has open at the other, and cancels it at the API server. Another
// session's goes on. The origin has no route for notices, and the listener has nothing of
// the origin's.
func TestALogoutReachesAnotherPod(t *testing.T) {
	cancelled := make(chan string, 2)
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"type":"BOOKMARK"}`+"\n")
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
		cancelled <- r.URL.Query().Get("labelSelector")
	}))
	t.Cleanup(api.Close) // not deferred: the watches, closed by later cleanups, would block it
	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: api.Certificate().Raw}))
	port := freePort(t)
	pod := func(peer string) (http.Handler, *notices, *metrics.Metrics) {
		args := append(slices.Clone(loginArgs), "-kubernetes-server", api.URL, "-kubernetes-ca-file", "/ca", "-session-check-interval", "50ms",
			"-recheck-interval", "0", "-notice-listen", ":"+port, "-notice-peers", peer+":"+port)
		cfg, err := parseConfig(args, files(map[string]string{"/secret": "s", "/keys": testSessionKeys, "/ca": ca}), io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		m := metrics.New()
		s, err := build(cfg, slog.New(slog.DiscardHandler), m)
		if err != nil {
			t.Fatal(err)
		}
		if s.others == nil {
			t.Fatal("no notices")
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			s.others.out.Close(ctx)
		})
		return s.handler, s.others, m
	}
	first, _, _ := pod("127.0.0.2")
	second, others, m := pod("127.0.0.1")
	origin1, origin2 := httptest.NewServer(first), httptest.NewServer(second)
	t.Cleanup(origin1.Close)
	t.Cleanup(origin2.Close)
	srv := others.in.Server("127.0.0.2:" + port)
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", srv.Addr)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	alice, bob := signIn(t), signIn(t)
	watch := func(s signedIn, who string) *bufio.Reader {
		resp, err := http.DefaultClient.Do(s.request(t, http.MethodGet, origin2.URL+"/k8s/api/v1/configmaps?watch=true&labelSelector="+who))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		b := bufio.NewReader(resp.Body)
		if line, err := b.ReadString('\n'); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("%s's watch: %d %q, %v", who, resp.StatusCode, line, err)
		}
		return b
	}
	alices := watch(alice, "alice")
	watch(bob, "bob")
	alice.logout(t, origin1.URL)
	select {
	case who := <-cancelled:
		if who != "alice" {
			t.Errorf("%s's watch was cancelled", who)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the watch at the other pod goes on")
	}
	if _, err := alices.ReadString('\n'); err == nil || err == io.EOF {
		t.Errorf("the watch ended with %v, want it aborted", err)
	}
	select {
	case who := <-cancelled:
		t.Errorf("%s's watch was cancelled too", who)
	case <-time.After(300 * time.Millisecond):
	}

	// A genuine notice, at the origin.
	keys, err := session.ParseKeys([]byte(testSessionKeys))
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := json.Marshal(map[string]any{"v": 1, "handle": bob.handle, "sent": time.Now().UnixMilli()})
	notice := keys.For(session.PodNotice).Seal(plain, "logout notice")
	post := func(url string) int {
		r, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(notice))
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	for _, path := range []string{peers.Path, "/auth" + peers.Path, "/_foyer" + peers.Path, "/k8s" + peers.Path} {
		if got := post(origin2.URL + path); got < 400 {
			t.Errorf("the origin answered a notice at %s with %d", path, got)
		}
	}
	select {
	case who := <-cancelled:
		t.Errorf("a notice at the origin ended %s's watch", who)
	case <-time.After(300 * time.Millisecond):
	}
	// The same one is genuine: at the listener it does end bob's.
	if got := post("http://" + srv.Addr + peers.Path); got != http.StatusNoContent {
		t.Errorf("the listener answered a genuine notice with %d", got)
	}
	if who := <-cancelled; who != "bob" {
		t.Errorf("%s's watch was cancelled", who)
	}

	for _, path := range []string{"/", "/healthz", "/readyz", "/metrics", "/auth/session", "/auth/login", "/auth/logged-out", "/k8s/api", "/stream/v1", "/_foyer/foyer.js"} {
		resp, err := http.DefaultClient.Do(alice.request(t, http.MethodGet, "http://"+srv.Addr+path))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound || len(body) != 0 {
			t.Errorf("the notice listener serves %s: %d %q", path, resp.StatusCode, body)
		}
	}
	w := httptest.NewRecorder()
	metricsHandler(m).ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	if want := `krm_foyer_logout_notices_received_total{result="accepted"} 2`; !strings.Contains(w.Body.String(), want) {
		t.Errorf("the pod's metrics lack %q", want)
	}
}

// runConfig is the sign-in flags and args, with files on disk, for run.
func runConfig(t *testing.T, args ...string) config {
	t.Helper()
	dir := t.TempDir()
	for name, text := range map[string]string{"secret": "s", "keys": testSessionKeys} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	args = append(append(slices.Clone(loginArgs), "-oidc-client-secret-file", filepath.Join(dir, "secret"),
		"-session-keys-file", filepath.Join(dir, "keys"), "-oidc-issuer", "https://127.0.0.1:1"), args...)
	cfg, err := parseConfig(args, os.ReadFile, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// A notice listener that cannot start stops krm-foyer: running without it would leave
// streams open after a logout at another pod, and nobody would know.
func TestRunFailsWhenNoticesCannotListen(t *testing.T) {
	taken, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()
	cfg := runConfig(t, "-listen", "127.0.0.1:0", "-metrics-listen", "", "-notice-listen", taken.Addr().String(), "-notice-peers", "127.0.0.2:1")
	done := make(chan error, 1)
	go func() { done <- run(cfg, slog.New(slog.DiscardHandler)) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "notice") {
			t.Fatalf("run = %v, want an error naming the notice listener", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("krm-foyer kept running without its notice listener")
	}
}

// krm-foyer as it runs: it hears notices until it stops, and when told to stop, sends the
// second notice that waits rather than taking it along, well within the grace period.
func TestRunSendsTheSecondNoticeWhenItStops(t *testing.T) {
	// Should run not listen for it, SIGTERM must not end the tests.
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	defer signal.Stop(term)

	port := freePort(t)
	arrived := make(chan struct{}, 10)
	var answered, slow atomic.Int32
	other := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		arrived <- struct{}{}
		time.Sleep(time.Duration(slow.Load()) * time.Millisecond)
		answered.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.2:"+port)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = other.Serve(ln) }()
	defer func() { _ = other.Close() }()

	origin := "127.0.0.1:" + freePort(t)
	cfg := runConfig(t, "-listen", origin, "-metrics-listen", "", "-notice-listen", "127.0.0.1:"+port, "-notice-peers", "127.0.0.2:"+port)
	done := make(chan error, 1)
	go func() { done <- run(cfg, slog.New(slog.DiscardHandler)) }()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if resp, err := get("http://" + origin + "/healthz"); err == nil {
			_ = resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("krm-foyer does not run")
		}
	}
	resp, err := get("http://127.0.0.1:" + port + peers.Path)
	if err != nil {
		t.Fatalf("nothing listens for notices: %v", err)
	}
	_ = resp.Body.Close()

	signIn(t).logout(t, "http://"+origin)
	wait := func(what string) {
		t.Helper()
		select {
		case <-arrived:
		case <-time.After(shutdownDrain / 2):
			t.Fatalf("the other pod did not get %s", what)
		}
	}
	wait("the first notice")
	// A connection that sends nothing holds the origin up for its whole drain. The notice
	// does not wait for that.
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", origin)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	time.Sleep(50 * time.Millisecond) // accepted by now
	slow.Store(1000)
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	wait("the second notice")
	// The pod still has requests to answer, and streams that may be somebody's who signs out
	// elsewhere: it goes on hearing of logouts.
	if resp, err := get("http://127.0.0.1:" + port + peers.Path); err != nil {
		t.Errorf("it stopped listening for notices before the origin stopped: %v", err)
	} else {
		_ = resp.Body.Close()
	}
	// With the origin done, it still waits for the answer.
	_ = conn.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("run = %v", err)
		}
	case <-time.After(shutdownDrain + shutdownTimeout):
		t.Fatal("krm-foyer does not stop")
	}
	if n := answered.Load(); n != 2 {
		t.Errorf("krm-foyer stopped while a notice was being sent: %d of 2 were answered", n)
	}
	if resp, err := get("http://127.0.0.1:" + port + peers.Path); err == nil {
		_ = resp.Body.Close()
		t.Error("the notice listener outlived krm-foyer")
	}
}
