package peers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/metrics"
	"github.com/ConfigButler/krm-foyer/internal/session"
)

var (
	self = netip.MustParseAddr("10.0.0.1")
	podB = netip.MustParseAddr("10.0.0.2")
	podC = netip.MustParseAddr("fd00::3")
	podD = netip.MustParseAddr("10.0.0.4")
)

// arrival is a notice as it reached a pod, in a network the test makes up.
type arrival struct {
	at     time.Duration // since the test began
	to     string
	handle string
	sent   time.Time
	body   string
}

// network stands in for DNS and for the pods: what Lookup answers, and how each pod does.
type network struct {
	t       *testing.T
	start   time.Time
	got     recorder[arrival]
	lookups atomic.Int32

	mu     sync.Mutex
	listed func(ctx context.Context) ([]netip.Addr, error)
	pods   map[netip.Addr]func(ctx context.Context) (int, error)
}

func (n *network) list(addrs ...netip.Addr) {
	n.answer(func(context.Context) ([]netip.Addr, error) { return addrs, nil })
}

func (n *network) answer(f func(context.Context) ([]netip.Addr, error)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.listed = f
}

func (n *network) lookup(ctx context.Context, host string) ([]netip.Addr, error) {
	if host != "pods.test" {
		n.t.Errorf("looked up %q", host)
	}
	n.lookups.Add(1)
	n.mu.Lock()
	f := n.listed
	n.mu.Unlock()
	return f(ctx)
}

// RoundTrip is a pod that got a request.
func (n *network) RoundTrip(r *http.Request) (*http.Response, error) {
	to := netip.MustParseAddrPort(r.URL.Host)
	if r.Method != http.MethodPost || r.URL.Scheme != "http" || r.URL.RequestURI() != "/notice" || to.Port() != 9091 {
		n.t.Errorf("sent %s %s", r.Method, r.URL)
	}
	if len(r.Header) > 1 || r.Header.Get("Content-Type") != "application/octet-stream" {
		n.t.Errorf("sent with headers %v", r.Header)
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	n.mu.Lock()
	pod := n.pods[to.Addr()]
	n.mu.Unlock()
	status := http.StatusNoContent
	if pod != nil {
		if status, err = pod(r.Context()); err != nil {
			return nil, err
		}
	}
	plain, err := parseKeys(n.t, keyText).For(session.PodNotice).Open(body, noticeContext)
	var got notice
	if err != nil || json.Unmarshal(plain, &got) != nil {
		n.t.Errorf("sent something that is no notice: %v", err)
	}
	n.got.add(arrival{time.Since(n.start), to.Addr().String(), got.Handle, time.UnixMilli(got.Sent), string(body)})
	return &http.Response{StatusCode: status, Body: http.NoBody, Header: http.Header{}}, nil
}

// never is a pod that accepts a notice and does not answer.
func never(ctx context.Context) (int, error) { <-ctx.Done(); return 0, ctx.Err() }

type sending struct {
	*Sender
	*network
	metrics *metrics.Metrics
	logs    *logs
}

// newSending is a Sender in a made-up network that lists this pod, B and C. Within
// synctest, where its clock is the bubble's.
func newSending(t *testing.T) sending {
	t.Helper()
	n := &network{t: t, start: time.Now(), pods: map[netip.Addr]func(context.Context) (int, error){}}
	n.list(self, podB, podC)
	s := sending{network: n, metrics: metrics.New(), logs: &logs{}}
	s.Sender = NewSender(SenderConfig{
		Sealer: parseKeys(t, keyText).For(session.PodNotice), Service: Service{Host: "pods.test", Port: 9091},
		Lookup: n.lookup, Self: func() ([]netip.Addr, error) { return []netip.Addr{self}, nil },
		Logger: s.logs.logger(), Metrics: s.metrics,
	})
	s.client.Transport = n
	return s
}

// expect checks the two counters.
func (s sending) expect(t *testing.T, delivered, failed int) {
	t.Helper()
	d, f := counted(t, s.metrics, "", "delivered"), counted(t, s.metrics, "", "failed")
	if d != delivered || f != failed {
		t.Errorf("%d delivered and %d failed, want %d and %d", d, f, delivered, failed)
	}
}

// to are the pods that got a notice at this time, in order.
func (s sending) to(at time.Duration) []string {
	var out []string
	for _, a := range s.got.all() {
		if a.at == at {
			out = append(out, a.to)
		}
	}
	slices.Sort(out)
	return out
}

// Every other pod is told at once, and again after exactly 30 seconds, with a new lookup
// and a notice sealed anew, so that one the first lookup did not list is told as well. Then
// it is over.
func TestEveryOtherPodIsToldTwice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSending(t)
		handle := handleOf("alice")
		s.Tell(handle)
		synctest.Wait()
		if got := s.to(0); !slices.Equal(got, []string{podB.String(), podC.String()}) {
			t.Fatalf("at once, told %q", got)
		}
		s.expect(t, 2, 0)
		s.list(podD, self, podB, podC)
		time.Sleep(30*time.Second - time.Nanosecond)
		synctest.Wait()
		if n := len(s.got.all()); n != 2 {
			t.Fatalf("%d notices before 30 seconds were over", n)
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if got := s.to(30 * time.Second); !slices.Equal(got, []string{podB.String(), podD.String(), podC.String()}) {
			t.Fatalf("after 30 seconds, told %q", got)
		}
		s.expect(t, 5, 0)
		all := s.got.all()
		for _, a := range all {
			if a.handle != handle {
				t.Errorf("a notice for %q", a.handle)
			}
			if at := a.sent.Sub(s.start); at != a.at {
				t.Errorf("a notice sent after %v says it was after %v", a.at, at)
			}
		}
		if all[0].body == all[4].body {
			t.Error("the second notice is the first one again")
		}
		time.Sleep(time.Hour)
		if n := len(s.got.all()); n != 5 || s.lookups.Load() != 2 {
			t.Errorf("%d notices and %d lookups in the end, want 5 and 2", n, s.lookups.Load())
		}
		if telling, waiting := s.count(); telling != 0 || waiting != 0 {
			t.Errorf("still telling of %d sessions, %d waiting", telling, waiting)
		}
		if s.logs.String() != "" {
			t.Errorf("logged, with nothing wrong:\n%s", s.logs)
		}
	})
}

// A pod that cannot be reached, one that does not answer and one that refuses are each
// counted and logged, each time. The others get theirs at once, and whoever logs out does
// not wait.
func TestAPodThatDoesNotAnswerDelaysNobody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSending(t)
		podE := netip.MustParseAddr("10.0.0.5")
		s.list(podD, podB, self, podE, podC)
		s.pods[podB] = never
		s.pods[podD] = func(context.Context) (int, error) { return 0, errors.New("connection refused") }
		s.pods[podE] = func(context.Context) (int, error) { return http.StatusNotFound, nil }
		s.Tell(handleOf("alice"))
		if since := time.Since(s.start); since != 0 {
			t.Errorf("Tell took %v", since)
		}
		synctest.Wait()
		if got := s.to(0); !slices.Contains(got, podC.String()) {
			t.Errorf("at once, told %q and not %s", got, podC)
		}
		time.Sleep(sendTimeout)
		synctest.Wait()
		s.expect(t, 1, 3)
		for _, pod := range []netip.Addr{podB, podD, podE} {
			if !strings.Contains(s.logs.String(), pod.String()) {
				t.Errorf("no log line names %s:\n%s", pod, s.logs)
			}
		}
		// By the second one they are all up.
		s.network.mu.Lock()
		clear(s.pods)
		s.network.mu.Unlock()
		time.Sleep(time.Minute)
		s.expect(t, 5, 3)
	})
}

// DNS that fails, lists nobody, or does not answer: Tell returns at once, the failure is
// counted and logged, and the second lookup still gets the pods told.
func TestDNSFails(t *testing.T) {
	for name, answer := range map[string]func(context.Context) ([]netip.Addr, error){
		"an error":  func(context.Context) ([]netip.Addr, error) { return nil, errors.New("no such host") },
		"nobody":    func(context.Context) ([]netip.Addr, error) { return nil, nil },
		"no answer": func(ctx context.Context) ([]netip.Addr, error) { <-ctx.Done(); return nil, ctx.Err() },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newSending(t)
				s.answer(answer)
				s.Tell(handleOf("alice"))
				if since := time.Since(s.start); since != 0 {
					t.Errorf("Tell took %v", since)
				}
				time.Sleep(lookupTimeout)
				synctest.Wait()
				s.expect(t, 0, 1)
				if !strings.Contains(s.logs.String(), "pods.test") {
					t.Errorf("the log does not say what was looked up:\n%s", s.logs)
				}
				s.list(self, podB, podC)
				time.Sleep(time.Minute)
				s.expect(t, 2, 1)
			})
		})
	}
}

// A pod alone has nobody to tell, and that is no failure.
func TestAPodAloneTellsNobody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSending(t)
		s.list(netip.AddrFrom16(self.As16())) // the same address, spelled as IPv6
		s.Tell(handleOf("alice"))
		time.Sleep(time.Minute)
		s.expect(t, 0, 0)
		if s.logs.String() != "" {
			t.Errorf("logged:\n%s", s.logs)
		}
	})
}

// Whoever keeps signing out with one cookie causes at most one round of notices a second and
// one that waits, and the last logout still gets its second notice 30 seconds later.
func TestRepeatsDoNotPileUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSending(t)
		handle := handleOf("alice")
		for range 10_000 { // 1000 a second, for ten seconds
			s.Tell(handle)
			if telling, waiting := s.count(); telling != 1 || waiting > 1 {
				t.Fatalf("telling of %d sessions, %d waiting", telling, waiting)
			}
			time.Sleep(time.Millisecond)
		}
		rounds := int(s.lookups.Load())
		if rounds < 5 || rounds > 11 {
			t.Errorf("%d rounds in ten seconds, want about one a second", rounds)
		}
		time.Sleep(time.Hour)
		if n := int(s.lookups.Load()) - rounds; n < 1 || n > 2 {
			t.Errorf("%d rounds after the last logout", n)
		}
		all := s.got.all()
		if last := all[len(all)-1].at; last < 39*time.Second || last > 41*time.Second {
			t.Errorf("the last notice came after %v, want 30 seconds after the last logout, at 10s", last)
		}
		if telling, _ := s.count(); telling != 0 {
			t.Errorf("still telling of %d sessions", telling)
		}
	})
}

// That holds as well when the session cannot wait for a second notice, because too many do or
// because the pod is stopping: it is not forgotten sooner, and told of anew each time.
func TestRepeatsDoNotPileUpUnderLoad(t *testing.T) {
	for name, load := range map[string]func(s sending){
		"too many wait": func(s sending) {
			for i := range maxWaiting {
				s.Tell(handleOf(i))
			}
			synctest.Wait()
		},
		"stopping": func(s sending) { s.Hurry() },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newSending(t)
				load(s)
				before := int(s.lookups.Load())
				for range 3000 { // for three seconds
					s.Tell(handleOf("alice"))
					time.Sleep(time.Millisecond)
				}
				if rounds := int(s.lookups.Load()) - before; rounds < 2 || rounds > 4 {
					t.Errorf("%d rounds in three seconds, want about one a second", rounds)
				}
				began := time.Now()
				s.Close(t.Context())
				if took := time.Since(began); took != 0 {
					t.Errorf("stopping waited %v for nothing", took)
				}
			})
		})
	}
}

// Failures that go on are a few log lines, not one for each logout and pod. Each is counted.
func TestFailuresAreLoggedSeldom(t *testing.T) {
	for name, fail := range map[string]func(s sending){
		"a pod is gone": func(s sending) {
			s.pods[podB] = func(context.Context) (int, error) { return 0, errors.New("connection refused") }
		},
		"DNS fails": func(s sending) {
			s.answer(func(context.Context) ([]netip.Addr, error) { return nil, errors.New("no such host") })
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newSending(t)
				fail(s)
				for i := range 300 { // for thirty seconds
					s.Tell(handleOf(i))
					time.Sleep(100 * time.Millisecond)
				}
				if f := counted(t, s.metrics, "", "failed"); f < 300 {
					t.Errorf("%d failures counted, want all 300", f)
				}
				if n := strings.Count(s.logs.String(), "\n"); n == 0 || n > 4 {
					t.Errorf("%d log lines in thirty seconds, want one in ten", n)
				}
				s.Close(t.Context())
			})
		})
	}
}

// A pod that answers with a redirect is not followed: it would take the notice elsewhere.
// Nor does the environment's proxy get it, and a pod gets a bounded number of connections.
func TestNoticesGoToThePodAlone(t *testing.T) {
	ls, port := addresses(t, 2)
	elsewhere := make(chan string, 10)
	for i, h := range []http.HandlerFunc{
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "http://"+ls[1].Addr().String()+Path)
			w.WriteHeader(http.StatusTemporaryRedirect)
		},
		func(w http.ResponseWriter, r *http.Request) {
			elsewhere <- r.RequestURI
			w.WriteHeader(http.StatusNoContent)
		},
	} {
		srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: h}
		go func() { _ = srv.Serve(ls[i]) }()
		defer func() { _ = srv.Close() }()
	}
	m := metrics.New()
	s := NewSender(SenderConfig{
		Sealer: parseKeys(t, keyText).For(session.PodNotice), Service: Service{Host: "pods.test", Port: port},
		Lookup: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		},
		Self:   func() ([]netip.Addr, error) { return nil, nil },
		Logger: (&logs{}).logger(), Metrics: m,
	})
	s.Tell(handleOf("alice"))
	s.Close(t.Context())
	if d, f := counted(t, m, "", "delivered"), counted(t, m, "", "failed"); d != 0 || f == 0 {
		t.Errorf("%d delivered and %d failed, want a redirect to be a failure", d, f)
	}
	if len(elsewhere) != 0 {
		t.Error("the redirect was followed")
	}
	// The environment's proxy is read once per process, so a test cannot set it.
	if tr := s.client.Transport.(*http.Transport); tr.Proxy != nil || tr.MaxConnsPerHost != maxConnections {
		t.Errorf("a proxy is asked for: %v, and a pod gets %d connections", tr.Proxy != nil, tr.MaxConnsPerHost)
	}
}

// By its real interfaces a pod knows itself among the addresses DNS lists.
func TestAPodKnowsItself(t *testing.T) {
	m, log := metrics.New(), &logs{}
	s := NewSender(SenderConfig{
		Sealer: parseKeys(t, keyText).For(session.PodNotice), Service: Service{Host: "pods.test", Port: 1},
		Lookup: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("::ffff:127.0.0.1")}, nil
		},
		Logger: log.logger(), Metrics: m,
	})
	s.Tell(handleOf("alice"))
	s.Close(t.Context())
	if d, f := counted(t, m, "", "delivered"), counted(t, m, "", "failed"); d != 0 || f != 0 {
		t.Errorf("it told itself: %d delivered and %d failed\n%s", d, f, log)
	}
}

// A logout repeated while a round is under way may be for responses opened since, so it gets
// a round of its own: also during the second, which is otherwise the last.
func TestARepeatDuringARoundIsNotLost(t *testing.T) {
	for name, tc := range map[string]struct {
		repeat time.Duration
		before int // rounds begun by then
	}{"the first": {time.Second, 1}, "the second": {secondAfter + time.Second, 2}} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newSending(t)
				s.pods[podB] = never
				s.Tell(handleOf("alice"))
				time.Sleep(tc.repeat)
				s.Tell(handleOf("alice"))
				time.Sleep(5 * time.Second)
				var c []time.Duration
				for _, a := range s.got.all() {
					if a.to == podC.String() {
						c = append(c, a.at)
					}
				}
				if len(c) != tc.before+1 || c[tc.before] < tc.repeat || c[tc.before] > tc.repeat+sendTimeout {
					t.Errorf("the other pod was told after %v, want once more soon after %v", c, tc.repeat)
				}
				time.Sleep(time.Hour)
				if telling, _ := s.count(); telling != 0 {
					t.Errorf("still telling of %d sessions", telling)
				}
			})
		})
	}
}

// Past the bounds nothing piles up: what is not sent is counted and logged, in a few lines.
// The first notice has priority: with many waiting, a logout loses only its second.
func TestTheBoundUnderAStorm(t *testing.T) {
	t.Run("nobody answers", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := newSending(t)
			s.pods[podB], s.pods[podC] = never, never
			before := runtime.NumGoroutine()
			for i := range maxTelling + 500 {
				s.Tell(handleOf(i))
			}
			synctest.Wait()
			if telling, _ := s.count(); telling != maxTelling {
				t.Errorf("telling of %d sessions, want %d", telling, maxTelling)
			}
			s.expect(t, 0, 500)
			if n := runtime.NumGoroutine() - before; n > 3*maxTelling+10 {
				t.Errorf("%d goroutines for %d sessions and two pods", n, maxTelling)
			}
			if n := strings.Count(s.logs.String(), "\n"); n == 0 || n > 3 {
				t.Errorf("%d log lines about the 500 left out, want a few", n)
			}
			time.Sleep(sendTimeout)
			synctest.Wait()
			if _, waiting := s.count(); waiting != maxWaiting {
				t.Errorf("%d waiting for their second notice, want %d", waiting, maxWaiting)
			}
			time.Sleep(time.Hour)
			if telling, waiting := s.count(); telling != 0 || waiting != 0 {
				t.Errorf("still telling of %d sessions, %d waiting", telling, waiting)
			}
		})
	})
	t.Run("everybody answers", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := newSending(t)
			for i := range 2 * maxWaiting {
				s.Tell(handleOf(i))
				synctest.Wait()
			}
			s.expect(t, 4*maxWaiting, maxWaiting) // each was sent once, and half lose their second
			if s.logs.String() == "" {
				t.Error("that is not logged")
			}
			time.Sleep(time.Hour)
			s.expect(t, 6*maxWaiting, maxWaiting)
		})
	})
}

// A DNS answer longer than any deployment has pods does not become that many connections.
func TestTheBoundOnPods(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSending(t)
		var many []netip.Addr
		for a := podB; len(many) < maxPeers+10; a = a.Next() {
			many = append(many, a)
		}
		s.list(many...)
		s.Tell(handleOf("alice"))
		synctest.Wait()
		s.expect(t, maxPeers, 10)
		if s.logs.String() == "" {
			t.Error("that is not logged")
		}
		s.Close(t.Context())
	})
}

// When the pod stops, the second notices that wait are sent at once and not dropped, a
// logout during the stop is sent once, and Close returns when they are out.
func TestStoppingSendsWhatWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSending(t)
		s.list(self, podB)
		s.Tell(handleOf("alice"))
		time.Sleep(5 * time.Second)
		s.Hurry()
		s.Hurry() // twice is once
		synctest.Wait()
		if got := s.to(5 * time.Second); !slices.Equal(got, []string{podB.String()}) {
			t.Fatalf("on stopping, told %q", got)
		}
		time.Sleep(time.Second)
		s.Tell(handleOf("bob"))
		s.Close(t.Context())
		if since := time.Since(s.start); since != 6*time.Second {
			t.Errorf("stopped after %v", since)
		}
		if n := len(s.got.all()); n != 3 || s.got.all()[2].handle != handleOf("bob") {
			t.Errorf("%d notices, want alice's two and bob's one", n)
		}
		s.Tell(handleOf("carol")) // too late, and not silent
		s.expect(t, 3, 1)
		if s.logs.String() == "" {
			t.Error("the one that came too late is not logged")
		}
	})
}

// A pod that does not answer keeps krm-foyer from stopping for a few seconds at most, and
// never past the time Close is given.
func TestStoppingIsBounded(t *testing.T) {
	for name, tc := range map[string]struct{ given, want time.Duration }{
		"plenty of time": {time.Minute, lookupTimeout + sendTimeout},
		"little time":    {time.Second, time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newSending(t)
				s.pods[podB], s.pods[podC] = never, never
				for i := range 200 {
					s.Tell(handleOf(i))
				}
				time.Sleep(10 * time.Second) // the first round has failed
				s.answer(func(ctx context.Context) ([]netip.Addr, error) {
					select {
					case <-time.After(lookupTimeout - time.Nanosecond):
						return []netip.Addr{podB, podC}, nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				})
				began := time.Now()
				ctx, cancel := context.WithTimeout(t.Context(), tc.given)
				defer cancel()
				s.Close(ctx)
				if took := time.Since(began); took > tc.want || took == 0 {
					t.Errorf("stopping took %v, want at most %v", took, tc.want)
				}
				synctest.Wait()
				if f := counted(t, s.metrics, "", "failed"); f < 600 {
					t.Errorf("%d failures counted, want the 400 of the first round and every session's second", f)
				}
			})
		})
	}
}

// addresses are n listeners on one port, at 127.0.0.1, 127.0.0.2 and so on.
func addresses(t *testing.T, n int) ([]net.Listener, uint16) {
	t.Helper()
	for range 20 {
		var out []net.Listener
		next := netip.MustParseAddrPort("127.0.0.1:0")
		for range n {
			l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", next.String())
			if err != nil {
				break
			}
			out = append(out, l)
			next = netip.AddrPortFrom(next.Addr().Next(), l.Addr().(*net.TCPAddr).AddrPort().Port())
		}
		if len(out) == n {
			return out, next.Port()
		}
		for _, l := range out {
			_ = l.Close()
		}
	}
	t.Fatal("no port is free at every address")
	return nil, 0
}

// The rehearsal signs 200 people out at once. Over real connections, with one pod that
// accepts them and never answers and one that is gone, both others are told of all 200 at
// once, and when it is over nothing is left running.
func TestTwoHundredLogoutsAtOnce(t *testing.T) {
	const people = 200
	before := runtime.NumGoroutine()
	func() {
		ls, port := addresses(t, 4)
		var addrs []netip.Addr
		for _, l := range ls {
			addrs = append(addrs, l.Addr().(*net.TCPAddr).AddrPort().Addr())
		}
		m, log := metrics.New(), &logs{}
		var ended [2]recorder[string]
		for i := range ended {
			srv := NewReceiver(ReceiverConfig{Sealer: parseKeys(t, keyText).For(session.PodNotice), End: ended[i].add, Logger: log.logger()}).Server("")
			go func() { _ = srv.Serve(ls[i]) }()
			defer func() { _ = srv.Close() }()
		}
		silent := &http.Server{ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		})}
		go func() { _ = silent.Serve(ls[2]) }()
		defer func() { _ = silent.Close() }()
		_ = ls[3].Close()

		s := NewSender(SenderConfig{
			Sealer: parseKeys(t, keyText).For(session.PodNotice), Service: Service{Host: "pods.test", Port: port},
			Lookup: func(context.Context, string) ([]netip.Addr, error) {
				return []netip.Addr{addrs[2], addrs[3], addrs[0], addrs[1]}, nil
			},
			Self:   func() ([]netip.Addr, error) { return nil, nil },
			Logger: log.logger(), Metrics: m,
		})
		start := time.Now()
		var want []string
		for i := range people {
			want = append(want, handleOf(i))
			s.Tell(want[i])
		}
		if took := time.Since(start); took > time.Second {
			t.Errorf("200 logouts waited %v", took)
		}
		slices.Sort(want)
		for i := range ended {
			for len(ended[i].all()) < people && time.Since(start) < sendTimeout {
				time.Sleep(time.Millisecond)
			}
			got := ended[i].all()
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Errorf("pod %d was told of %d in %v, want each of the %d once", i, len(got), time.Since(start), people)
			}
		}
		t.Logf("told of within %v", time.Since(start))
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		s.Close(ctx) // the second round, now
		if d, f := counted(t, m, "", "delivered"), counted(t, m, "", "failed"); d != 4*people || f != 4*people {
			t.Errorf("%d delivered and %d failed, want %d each", d, f, 4*people)
		}
	}()
	deadline := time.Now().Add(10 * time.Second)
	for runtime.NumGoroutine() > before+2 {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			t.Fatalf("%d goroutines, %d before:\n%s", runtime.NumGoroutine(), before, buf[:runtime.Stack(buf, true)])
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// No notice, log line or metric holds what would sign anybody in, or names their session to
// whoever reads it: not when all goes well, and not when everything fails.
func TestNothingLeaks(t *testing.T) {
	const token = "eyJ-the-id-token" //nolint:gosec // a marker to search for
	keys, log, m := parseKeys(t, keyText), &logs{}, metrics.New()
	var wire recorder[string]
	ls, port := addresses(t, 2)
	srv := NewReceiver(ReceiverConfig{Sealer: keys.For(session.PodNotice), End: func(string) {}, Logger: log.logger(), Metrics: m}).Server("")
	receive := srv.Handler
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var whole strings.Builder
		_ = r.Header.Write(&whole)
		body, _ := io.ReadAll(r.Body)
		wire.add(r.RequestURI + whole.String() + string(body))
		r.Body = io.NopCloser(bytes.NewReader(body))
		receive.ServeHTTP(w, r)
	})
	go func() { _ = srv.Serve(ls[0]) }()
	defer func() { _ = srv.Close() }()
	_ = ls[1].Close() // gone

	s := NewSender(SenderConfig{
		Sealer: keys.For(session.PodNotice), Service: Service{Host: "pods.test", Port: port},
		Lookup: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("127.0.0.2")}, nil
		},
		Self:   func() ([]netip.Addr, error) { return nil, nil },
		Logger: log.logger(), Metrics: m,
	})
	sessions, err := session.New(session.Config{Keys: keys, Origin: "https://foyer.example.test", AbsoluteTimeout: time.Hour, Ended: s.Tell})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
	if err := sessions.Start(w, r, session.Session{IDToken: token, Email: "alice@example.com", TokenExpiry: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	cookie := w.Result().Cookies()[0]
	r.AddCookie(cookie)
	alice, err := sessions.Lookup(r)
	if err != nil {
		t.Fatal(err)
	}
	sessions.End(httptest.NewRecorder(), r)
	for deadline := time.Now().Add(5 * time.Second); len(wire.all()) == 0 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	s.Close(t.Context())   // sends the second one
	s.Tell(alice.Handle()) // too late: counted and logged

	// What a pod refuses is not logged either: here a notice too old, and the cookie itself.
	rcv := NewReceiver(ReceiverConfig{Sealer: keys.For(session.PodNotice), End: func(string) {}, Logger: log.logger(), Metrics: m})
	for _, body := range [][]byte{noticeOf(t, alice.Handle(), time.Now().Add(-time.Hour)), []byte(cookie.Value), []byte(alice.Handle())} {
		rcv.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodPost, Path, bytes.NewReader(body)))
		NewReceiver(ReceiverConfig{Sealer: keys.For(session.PodNotice), End: func(string) {}, Logger: log.logger(), Metrics: m}).
			ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodPost, Path, bytes.NewReader(body)))
	}

	said := wire.all()
	if len(said) != 2 || log.String() == "" || counted(t, m, "", "failed") == 0 || counted(t, m, "_received", "refused") == 0 {
		t.Fatalf("nothing to scan: %d notices, %d failures, log:\n%s", len(said), counted(t, m, "", "failed"), log)
	}
	key, _ := base64.StdEncoding.DecodeString(keyText)
	rawHandle, _ := base64.RawURLEncoding.DecodeString(alice.Handle())
	for where, text := range map[string]string{"a notice": strings.Join(said, "\n"), "the log": log.String(), "the metrics": scrape(m)} {
		for what, secret := range map[string]string{
			"token": token, "cookie": cookie.Value, "session ID": alice.ID, "CSRF token": alice.CSRFToken, "email": "alice@",
			"handle": alice.Handle(), "handle, decoded": string(rawHandle), "key": keyText, "key, decoded": string(key),
		} {
			if strings.Contains(text, secret) {
				t.Errorf("%s holds the %s", where, what)
			}
		}
	}
}

func TestParseService(t *testing.T) {
	for in, want := range map[string]Service{
		"krm-foyer-pods.krm-foyer.svc:9091": {"krm-foyer-pods.krm-foyer.svc", 9091},
		"127.0.0.2:1":                       {"127.0.0.2", 1},
		"[fd00::3]:9091":                    {"fd00::3", 9091},
	} {
		if got, err := ParseService(in); err != nil || got != want {
			t.Errorf("ParseService(%q) = %+v, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "pods", "pods:", ":9091", "pods:http", "pods:0", "pods:65536", "http://pods:9091", "pods:9091/notice", "po ds:9091"} {
		if got, err := ParseService(bad); err == nil {
			t.Errorf("ParseService(%q) = %+v", bad, got)
		}
	}
}
