package session

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2/server"
)

// slow has every question and every write of the store take this long.
func (f *recorded) slow(d time.Duration) {
	f.server.Server().SetPreHook(func(_ *server.Peer, got string, _ ...string) bool {
		if got == "GETRANGE" || got == "MULTI" {
			time.Sleep(d)
		}
		return false
	})
	f.t.Cleanup(func() { f.server.Server().SetPreHook(nil) })
}

// crowd calls do many times at once, over and over, until the test or stop ends it.
func crowd(t *testing.T, many int, do func()) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	for range many {
		wg.Go(func() {
			for ctx.Err() == nil {
				do()
			}
		})
	}
	stop = func() { cancel(); wg.Wait() }
	t.Cleanup(stop)
	return stop
}

// One session sends as much as it likes, of every kind, at a store that is slow. It is not
// refused, and nobody else notices.
func TestOneSessionsCrowd(t *testing.T) {
	const many, others = 1000, 50
	for name, do := range map[string]func(p pod, cookie *http.Cookie, s Session) error{
		"requests": func(p pod, cookie *http.Cookie, _ Session) error { _, err := p.lookup(cookie); return err },
		"streams": func(p pod, _ *http.Cookie, s Session) error {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			return p.m.records.stream(ctx, s)
		},
		"lists": func(p pod, _ *http.Cookie, s Session) error {
			_, _, err := p.m.Sessions(context.Background(), s)
			return err
		},
		"logouts": func(p pod, cookie *http.Cookie, _ Session) error {
			if confirmed, _ := p.end(cookie); !confirmed {
				return errors.New("a logout is not confirmed")
			}
			return nil
		},
		"logouts everywhere": func(p pod, cookie *http.Cookie, s Session) error {
			return p.m.EndEverywhere(httptest.NewRecorder(), request(http.MethodPost, cookie), s)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRecorded(t)
			p, other := f.running(), f.running()
			cookie := p.start(t, p.user())
			s := p.mustLookup(t, cookie)
			var cookies []*http.Cookie
			var streams []func(context.Context) error
			for range others {
				c := other.start(t, other.bob())
				cookies = append(cookies, c)
				streams = append(streams, p.m.Watch(t.Context(), p.mustLookup(t, c)))
			}
			f.slow(100 * time.Millisecond)
			var refused atomic.Int32
			stop := crowd(t, many, func() {
				if do(p, cookie, s) != nil {
					refused.Add(1)
				}
			})
			time.Sleep(2 * time.Second)
			f.advance(shareFor)
			var wg sync.WaitGroup
			for i := range others {
				wg.Go(func() { wantSession(t, "somebody else's request", p, cookies[i], nil) })
				wg.Go(func() {
					ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
					defer cancel()
					if err := streams[i](ctx); err != nil {
						t.Errorf("somebody else's stream: %v", err)
					}
				})
			}
			for range 4 {
				wg.Go(func() { p.start(t, p.bob()) })
				wg.Go(func() {
					if confirmed, _ := p.end(other.start(t, other.bob())); !confirmed {
						t.Error("somebody else's logout is not confirmed")
					}
				})
			}
			wg.Wait()
			stop()
			if n := refused.Load(); n != 0 {
				t.Errorf("%d of its own calls failed", n)
			}
			if !p.metric(t, `krm_foyer_session_store_questions_total{result="busy"} 0`) || strings.Contains(p.logs.String(), "WARN") {
				t.Errorf("somebody waited too long:\n%s", p.logs)
			}
		})
	}
}

// More sessions are checked at once than the store answers in time. None of them is cut, and
// each has its answer a moment later: one that ended meanwhile does not go on.
func TestManyStreamsCheckedAtOnce(t *testing.T) {
	const many = 1000
	f := newRecorded(t)
	p, other := f.running(), f.running()
	var streams []func(context.Context) error
	var cookies []*http.Cookie
	for range many {
		c := other.start(t, other.user())
		cookies = append(cookies, c)
		streams = append(streams, p.m.Watch(t.Context(), p.mustLookup(t, c)))
	}
	f.slow(100 * time.Millisecond)
	check := func() (goOn int) {
		f.advance(5 * time.Second)
		var n atomic.Int32
		var wg sync.WaitGroup
		for _, live := range streams {
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				if live(ctx) == nil {
					n.Add(1)
				}
			})
		}
		wg.Wait()
		return int(n.Load())
	}
	if n := check(); n != many {
		t.Errorf("%d of %d go on", n, many)
	}
	if p.metric(t, `krm_foyer_session_store_questions_total{result="busy"} 0`) {
		t.Error("the metric does not show who got no answer in time, or the store was fast enough and this tests nothing")
	}
	f.server.Server().SetPreHook(nil)
	for _, c := range cookies[:many/2] {
		other.end(c)
	}
	f.slow(100 * time.Millisecond)
	check()
	time.Sleep(2 * time.Second) // what was asked then is answered now
	f.server.Server().SetPreHook(nil)
	if n := check(); n != many/2 {
		t.Errorf("%d go on, want the %d that did not end", n, many/2)
	}
}

// More people sign in and out at once than the store can take in time. Some hear that it did not
// work, or is not confirmed yet. But that is no store that refuses writes, and every logout is
// written a moment later.
func TestManyLogoutsAtOnce(t *testing.T) {
	const many = 500
	f := newRecorded(t)
	p, other := f.running(), f.running()
	var cookies []*http.Cookie
	for range many {
		cookies = append(cookies, other.start(t, other.user()))
	}
	f.slow(100 * time.Millisecond)
	var late atomic.Int32
	var wg sync.WaitGroup
	for _, c := range cookies {
		wg.Go(func() {
			if confirmed, _ := p.end(c); !confirmed {
				late.Add(1)
			}
		})
		for range 6 {
			wg.Go(func() { _ = p.m.Start(httptest.NewRecorder(), request(http.MethodGet), p.bob()) })
		}
	}
	wg.Wait()
	if late.Load() == 0 {
		t.Error("every logout was written in time, so this tests nothing")
	}
	eventually(t, "every logout is written", func() bool { return p.metric(t, "krm_foyer_logouts_waiting 0") })
	if strings.Contains(p.logs.String(), "WARN") || !p.metric(t, "krm_foyer_session_store_writable 1") {
		t.Errorf("a crowd passes for a store that takes no writes:\n%s", p.logs)
	}
	f.server.Server().SetPreHook(nil)
	for _, c := range cookies {
		wantSession(t, "a copy", other, c, ErrNoSession)
	}
}

// Somebody keeps every turn for a question taken, on purpose. A stream of a session that ended
// elsewhere goes on no longer than with a store that is down, and ends as soon as the store
// is asked. No request of it gets through at all.
func TestACrowdKeepsNoEndedSession(t *testing.T) {
	f := newRecorded(t)
	p, other := f.pod(), f.pod()
	cookie, unseen, ends := p.start(t, p.user()), other.start(t, other.user()), other.start(t, other.bob())
	stream, endsSoon := p.m.Watch(t.Context(), p.mustLookup(t, cookie)), p.m.Watch(t.Context(), p.mustLookup(t, ends))
	s, err := p.m.fromCookie(request(http.MethodGet, unseen))
	if err != nil {
		t.Fatal(err)
	}
	neverSeen := p.m.Watch(t.Context(), s)
	for range cap(p.m.records.asking) {
		p.m.records.asking <- struct{}{}
	}
	for _, c := range []*http.Cookie{cookie, ends} {
		if confirmed, _ := other.end(c); !confirmed {
			t.Fatal("the logout is not confirmed")
		}
	}
	check := func(what string, live func(context.Context) error, want error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		if err := live(ctx); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", what, err, want)
		}
		if ctx.Err() != nil {
			t.Errorf("%s: it answered too late", what)
		}
	}
	check("a stream of a session this process never saw", neverSeen, ErrUnavailable)
	// Asked all the time, and that makes it no longer.
	for range 9 {
		f.advance(time.Minute)
		check("a stream", stream, nil)
	}
	f.advance(time.Minute - time.Second)
	check("a stream, almost ten minutes after the last answer", stream, nil)
	wantSession(t, "a request meanwhile", p, cookie, ErrUnavailable)
	f.advance(time.Second)
	check("a stream, ten minutes after the last answer", stream, ErrUnavailable)
	check("another", endsSoon, ErrUnavailable)

	for range cap(p.m.records.asking) {
		<-p.m.records.asking
	}
	eventually(t, "the store has said that it ended", func() bool {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		return errors.Is(endsSoon(ctx), ErrNoSession)
	})
}

// What a process keeps per session is for sessions: a cookie that does not open leaves nothing
// behind, however many there are.
func TestACookieThatDoesNotOpenLeavesNothing(t *testing.T) {
	f := newRecorded(t)
	p := f.pod()
	stranger := f.pod()
	stranger.m.sealer = strangerKeys(t).For(SessionCookie)
	for range 50 {
		c := stranger.start(t, stranger.user())
		_, _ = p.lookup(c)
		p.end(c)
		p.end(presented("nonsense"))
	}
	if n := len(p.m.records.sessions); n != 0 {
		t.Errorf("%d entries", n)
	}
}
