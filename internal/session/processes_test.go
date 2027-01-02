package session_test

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/metrics"
	"github.com/ConfigButler/krm-foyer/internal/peers"
	"github.com/ConfigButler/krm-foyer/internal/session"
)

const sharedKey = "c2Vzc2lvbi1rZXktZm9yLWtybS1mb3llci10ZXN0cyE=" //nolint:gosec // a test key

// process is one krm-foyer of a deployment: its own sessions, listener and sender, with the
// keys they all have.
type process struct {
	*session.Manager
	metrics *metrics.Metrics
}

// processes are n of them, each at an address of its own behind one name, as a headless
// Service lists the pods.
func processes(t *testing.T, n int) []process {
	t.Helper()
	keys, err := session.ParseKeys([]byte(sharedKey))
	if err != nil {
		t.Fatal(err)
	}
	listeners, port := listeners(t, n)
	var all []netip.Addr
	for _, l := range listeners {
		all = append(all, l.Addr().(*net.TCPAddr).AddrPort().Addr())
	}
	logger := slog.New(slog.DiscardHandler)
	out := make([]process, n)
	for i := range out {
		m := metrics.New()
		sender := peers.NewSender(peers.SenderConfig{
			Sealer: keys.For(session.PodNotice), Service: peers.Service{Host: "pods.test", Port: port},
			Lookup: func(context.Context, string) ([]netip.Addr, error) { return all, nil },
			Self:   func() ([]netip.Addr, error) { return all[i : i+1], nil },
			Logger: logger, Metrics: m,
		})
		sessions, err := session.New(session.Config{Keys: keys, Origin: "https://foyer.example.test",
			AbsoluteTimeout: time.Hour, Ended: sender.Tell})
		if err != nil {
			t.Fatal(err)
		}
		srv := peers.NewReceiver(peers.ReceiverConfig{
			Sealer: keys.For(session.PodNotice), End: sessions.EndResponses, Logger: logger, Metrics: m,
		}).Server("")
		go func() { _ = srv.Serve(listeners[i]) }()
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			sender.Close(ctx)
			_ = srv.Close()
		})
		out[i] = process{Manager: sessions, metrics: m}
	}
	return out
}

// listeners are n on one port, at 127.0.0.1, 127.0.0.2 and so on.
func listeners(t *testing.T, n int) ([]net.Listener, uint16) {
	t.Helper()
	for range 20 {
		var out []net.Listener
		address := netip.MustParseAddrPort("127.0.0.1:0")
		for range n {
			l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", address.String())
			if err != nil {
				break // taken at that address: try another port
			}
			out = append(out, l)
			address = netip.AddrPortFrom(address.Addr().Next(), l.Addr().(*net.TCPAddr).AddrPort().Port())
		}
		if len(out) == n {
			return out, address.Port()
		}
		for _, l := range out {
			_ = l.Close()
		}
	}
	t.Fatal("no port is free at every address")
	return nil, 0
}

// login signs somebody in on p, in a browser that holds cookies, and returns their cookie.
func (p process) login(t *testing.T, cookies ...*http.Cookie) *http.Cookie {
	t.Helper()
	w := httptest.NewRecorder()
	if err := p.Start(w, carrying(cookies...), session.Session{IDToken: "token", TokenExpiry: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	return w.Result().Cookies()[0]
}

// stream opens a response on p with cookie, and returns whether it may go on.
func (p process) stream(t *testing.T, cookie *http.Cookie) func(context.Context) error {
	t.Helper()
	s, err := p.Lookup(carrying(cookie))
	if err != nil {
		t.Fatalf("the cookie is no session here: %v", err)
	}
	return p.Watch(t.Context(), s)
}

func carrying(cookies ...*http.Cookie) *http.Request {
	r := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "https://foyer.example.test/", nil)
	for _, c := range cookies {
		r.AddCookie(c)
	}
	return r
}

func (p process) scrape() string {
	w := httptest.NewRecorder()
	p.metrics.Handler().ServeHTTP(w, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/metrics", nil))
	return w.Body.String()
}

// A logout, and a login in the same browser, end the session's responses in every process
// that has the keys, whichever handles it. Another user's go on. Nothing is revoked: a copy
// of the cookie stays a session in all of them, and may open new ones. This test records
// that limit.
func TestEndReachesEveryProcess(t *testing.T) {
	pods := processes(t, 2)
	for name, end := range map[string]func(p process, c *http.Cookie){
		"a logout":                    func(p process, c *http.Cookie) { p.End(httptest.NewRecorder(), carrying(c)) },
		"a login in the same browser": func(p process, c *http.Cookie) { p.login(t, c) },
	} {
		for handles := range pods {
			t.Run(name+" on "+[]string{"the first", "the second"}[handles], func(t *testing.T) {
				cookie, other := pods[0].login(t), pods[1].login(t)
				var mine, theirs []func(context.Context) error
				for _, p := range pods {
					mine = append(mine, p.stream(t, cookie), p.stream(t, cookie))
					theirs = append(theirs, p.stream(t, other))
				}
				end(pods[handles], cookie)
				deadline := time.Now().Add(3 * time.Second)
				for i, live := range mine {
					for live(t.Context()) == nil {
						if time.Now().After(deadline) {
							t.Fatalf("a response on process %d went on", i/2)
						}
						time.Sleep(time.Millisecond)
					}
				}
				for i, live := range theirs {
					if live(t.Context()) != nil {
						t.Errorf("another user's response on process %d ended", i)
					}
				}
				for i, p := range pods {
					if p.stream(t, cookie)(t.Context()) != nil {
						t.Errorf("a copy of the cookie is no session on process %d", i)
					}
				}
			})
		}
	}
	// Each of the four was told once to the one other process, which passed nothing on.
	for i, p := range pods {
		for _, want := range []string{
			`krm_foyer_logout_notices_total{result="delivered"} 2`,
			`krm_foyer_logout_notices_total{result="failed"} 0`,
			`krm_foyer_logout_notices_received_total{result="accepted"} 2`,
			`krm_foyer_logout_notices_received_total{result="refused"} 0`,
		} {
			deadline := time.Now().Add(time.Second) // delivered is counted once the answer is in
			for !strings.Contains(p.scrape(), want) {
				if time.Now().After(deadline) {
					t.Errorf("process %d lacks %s", i, want)
					break
				}
				time.Sleep(time.Millisecond)
			}
		}
	}
}
