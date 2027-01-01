package session

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2/server"
)

// refuseWrites lets the store answer every question and refuse every write, as Valkey does
// it: within a transaction the refusal comes at once, and its EXEC says no more than that
// something was refused. One that is full still removes.
func (f *recorded) refuseWrites(refusal string) {
	writes := []string{"SET", "ZADD", "DEL", "ZREM", "ZREMRANGEBYSCORE", "EXPIRE"}
	if strings.HasPrefix(refusal, "OOM") {
		writes = writes[:2]
	}
	var mu sync.Mutex
	refused := map[*server.Peer]bool{}
	f.server.Server().SetPreHook(func(c *server.Peer, got string, _ ...string) bool {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case slices.Contains(writes, got):
			refused[c] = true
			c.WriteError(refusal)
		case got == "EXEC" && refused[c]:
			// miniredis would keep the connection in that transaction.
			c.WriteError("EXECABORT Transaction discarded because of previous errors.")
			c.Close()
		default:
			return false
		}
		return true
	})
}

func (f *recorded) acceptWrites() { f.server.Server().SetPreHook(nil) }

// A store that answers and takes no writes: a full disk, a primary without its replicas, a
// read-only replica. Nobody signs in or out of it, and everybody who is signed in goes on:
// a write that is refused says nothing about the answers.
func TestAStoreThatRefusesWrites(t *testing.T) {
	for _, refusal := range []string{
		"MISCONF Valkey is configured to save RDB snapshots, but it's currently unable to persist to disk.",
		"READONLY You can't write against a read only replica.",
		"NOREPLICAS Not enough good replicas to write.",
		"OOM command not allowed when used memory > 'maxmemory'.",
	} {
		for how, try := range map[string]func(t *testing.T, p pod, leaves *http.Cookie){
			"a login": func(t *testing.T, p pod, _ *http.Cookie) {
				if err := p.m.Start(httptest.NewRecorder(), request(http.MethodGet), p.user()); !errors.Is(err, ErrUnavailable) {
					t.Errorf("a login: %v, want ErrUnavailable", err)
				}
			},
			"a logout": func(t *testing.T, p pod, leaves *http.Cookie) {
				if confirmed, _ := p.end(leaves); confirmed {
					t.Error("a logout that was refused is confirmed")
				}
				wantSession(t, "the session that signed out", p, leaves, ErrNoSession)
				if !p.metric(t, "krm_foyer_logouts_waiting 1") {
					t.Error("the metric does not show the logout that waits")
				}
			},
			"a logout everywhere": func(t *testing.T, p pod, leaves *http.Cookie) {
				err := p.m.EndEverywhere(httptest.NewRecorder(), request(http.MethodPost, leaves), p.mustLookup(t, leaves))
				if !errors.Is(err, ErrUnavailable) {
					t.Errorf("everywhere: %v, want ErrUnavailable", err)
				}
			},
		} {
			code, _, _ := strings.Cut(refusal, " ")
			if code == "OOM" && how != "a login" {
				continue // it takes those
			}
			t.Run(how+", "+code, func(t *testing.T) {
				t.Parallel()
				f := newRecorded(t)
				p, other := f.running(), f.running()
				seen, leaves := p.start(t, p.bob()), p.start(t, p.user())
				unseen := []*http.Cookie{other.start(t, other.bob()), other.start(t, other.bob())}
				f.refuseWrites(refusal)
				try(t, p, leaves)

				// It is tried again every second. Nobody else notices, then or later, when what
				// this process knew about them no longer counts.
				goOn := func(unseen *http.Cookie) {
					t.Helper()
					for until := time.Now().Add(1500 * time.Millisecond); time.Now().Before(until); time.Sleep(10 * time.Millisecond) {
						wantSession(t, "a session it saw", p, seen, nil)
						wantSession(t, "a session it never saw", p, unseen, nil)
						if t.Failed() {
							t.Fatalf("the log:\n%s", p.logs)
						}
					}
				}
				goOn(unseen[0])
				f.advance(storeGrace + time.Minute)
				goOn(unseen[1])
				if !p.metric(t, "krm_foyer_session_store_reachable 1") || !p.metric(t, "krm_foyer_session_store_writable 0") {
					t.Error("the metrics do not say that it answers, and takes no writes")
				}
				if n := strings.Count(p.logs.String(), code); n != 1 {
					t.Errorf("the log says %d times why, want once:\n%s", n, p.logs)
				}

				f.acceptWrites()
				eventually(t, "the process finds out by itself", func() bool {
					return p.metric(t, "krm_foyer_session_store_writable 1") && p.metric(t, "krm_foyer_logouts_waiting 0")
				})
				if how == "a logout" {
					wantSession(t, "the session that signed out, at another process", other, leaves, ErrNoSession)
				}
				p.start(t, p.user())
			})
		}
	}
}

// A logout is confirmed if its session was removed from the store or is known to be over,
// and never because there was nothing this process could do.
func TestWhatALogoutConfirms(t *testing.T) {
	f := newRecorded(t)
	p, other := f.pod(), f.pod()
	stranger := f.pod()
	stranger.m.sealer = strangerKeys(t).For(SessionCookie)
	want := func(who string, at pod, want bool, cookies ...*http.Cookie) {
		t.Helper()
		confirmed, w := at.end(cookies...)
		if confirmed != want {
			t.Errorf("%s: confirmed is %v, want %v", who, confirmed, want)
		}
		if c := w.Result().Cookies(); len(c) != 1 || c[0].MaxAge >= 0 {
			t.Errorf("%s: it set %v, want the cookie cleared", who, c)
		}
	}

	want("no cookie", p, true)
	cookie := p.start(t, p.user())
	want("a cookie sealed with a key this process lacks", stranger, false, cookie)
	wantSession(t, "where the key is known", other, cookie, nil)
	want("that one beside another", stranger, false, cookie, stranger.start(t, stranger.user()))
	want("no cookie at all in it", p, false, presented("nonsense"))
	want("a session", p, true, cookie)
	want("one that has ended", p, true, cookie)
	want("one that has ended, elsewhere", other, true, cookie)

	// This process has a lower timeout than the one that handled the login, as in a rollout.
	// For itself the session is over, and for others it is not.
	old := other.start(t, other.user())
	p.m.absolute = time.Hour
	f.advance(2 * time.Hour)
	wantSession(t, "under the lower timeout", p, old, ErrNoSession)
	want("a session that is over here alone", p, true, old)
	wantSession(t, "under the higher timeout", other, old, ErrNoSession)
	p.m.absolute = maxAge

	expired := p.start(t, p.user())
	f.advance(maxAge)
	leaves, more := p.start(t, p.user()), p.start(t, p.user())
	p.way.breakIt()
	want("one that has expired", p, true, expired)
	// Two tabs. The second has no cookie left, and its page must not say that it is over.
	want("a session, store down", p, false, leaves)
	want("no cookie, store down", p, false)
	want("one that ended here and waits", p, false, leaves)
	want("a session and the one that waits", p, false, more, leaves)
	p.way.repair()
	want("no cookie, and the logouts still wait", p, false)
	p.run(t)
	eventually(t, "the logouts are written", func() bool { return p.metric(t, "krm_foyer_logouts_waiting 0") })
	want("no cookie, once they are written", p, true)
	wantSession(t, "a copy", other, leaves, ErrNoSession)

	// Nothing waits, but nobody can know.
	seen := p.start(t, p.user())
	p.way.breakIt()
	wantSession(t, "a session it saw", p, seen, nil)
	want("no cookie, store found down by a request", p, false)
}

func strangerKeys(t *testing.T) *Keys {
	t.Helper()
	keys, err := ParseKeys([]byte("c3RyYW5nZXIgc3RyYW5nZXIgc3RyYW5nZXIgc3RyYW4="))
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

// One request can hold many cookies. Each session is ended once, and no request becomes
// hundreds of writes: what is left over is not confirmed.
func TestALogoutWithManyCookies(t *testing.T) {
	f := newRecorded(t)
	p, other := f.pod(), f.pod()
	cookie := p.start(t, p.user())
	copies := make([]*http.Cookie, 250)
	for i := range copies {
		copies[i] = cookie
	}
	writes := f.asked("EXEC")
	if confirmed, _ := p.end(copies...); !confirmed {
		t.Error("the copies of one cookie are not confirmed")
	}
	if n := writes(); n != 1 {
		t.Errorf("%d writes for one session, want 1", n)
	}
	wantSession(t, "a copy", other, cookie, ErrNoSession)

	var many []*http.Cookie
	for range maxEnded {
		many = append(many, p.start(t, p.user()))
	}
	writes = f.asked("EXEC")
	if confirmed, _ := p.end(many...); !confirmed || writes() != maxEnded {
		t.Errorf("%d sessions: confirmed is %v after %d writes", maxEnded, confirmed, writes())
	}
	many = nil
	for range maxEnded + 1 {
		many = append(many, p.start(t, p.user()))
	}
	writes = f.asked("EXEC")
	if confirmed, _ := p.end(many...); confirmed || writes() > maxEnded {
		t.Errorf("%d sessions: confirmed is %v after %d writes, want no more than %d", len(many), confirmed, writes(), maxEnded)
	}
}

// Somebody broke a person's index. They can sign out and in again, and nobody else notices.
func TestAnIndexOfAnotherTypeKeepsNobody(t *testing.T) {
	f := newRecorded(t)
	p, other := f.running(), f.running()
	mine, victim := p.start(t, p.bob()), p.start(t, p.user())
	index := "foyer:{" + string(recordID(p.mustLookup(t, mine)).Person) + "}:sessions"
	broken := func() {
		f.server.Del(index)
		if err := f.server.Set(index, "x"); err != nil {
			t.Fatal(err)
		}
	}
	broken()
	if confirmed, _ := p.end(mine); !confirmed {
		t.Error("the logout is not confirmed")
	}
	wantSession(t, "the session that signed out", other, mine, ErrNoSession)
	if confirmed, _ := other.end(victim); !confirmed {
		t.Error("somebody else's logout is not confirmed")
	}
	wantSession(t, "somebody else's, at the first process", p, victim, ErrNoSession)
	broken()
	again := p.start(t, p.bob())
	wantSession(t, "after signing in again", other, again, nil)
	broken()
	s, _ := p.m.fromCookie(request(http.MethodPost, again))
	if err := p.m.EndEverywhere(httptest.NewRecorder(), request(http.MethodPost, again), s); err != nil {
		t.Errorf("everywhere: %v", err)
	}
	if !p.metric(t, "krm_foyer_session_store_writable 1") || strings.Contains(p.logs.String(), "WARN") {
		t.Errorf("a key of another type passes for a store that fails:\n%s", p.logs)
	}
}

// A browser that leaves while its request is under way takes nothing with it: not its
// logout, and not what this process thinks of the store.
func TestABrowserThatLeaves(t *testing.T) {
	f := newRecorded(t)
	p, other := f.pod(), f.pod()
	cookie, phone := p.start(t, p.user()), p.start(t, p.user())
	s := p.mustLookup(t, cookie)
	gone, leave := context.WithCancel(t.Context())
	leave()
	with := func(c ...*http.Cookie) *http.Request { return request(http.MethodPost, c...).WithContext(gone) }

	if _, err := p.m.Lookup(with(cookie)); err != nil {
		t.Errorf("a request: %v", err)
	}
	if _, total, err := p.m.Sessions(gone, s); err != nil || total != 2 {
		t.Errorf("the list: %d, %v", total, err)
	}
	w := httptest.NewRecorder()
	if err := p.m.Start(w, with(), p.bob()); err != nil {
		t.Errorf("a login: %v", err)
	} else {
		wantSession(t, "the login", other, w.Result().Cookies()[0], nil)
	}
	if !p.m.End(httptest.NewRecorder(), with(cookie)) {
		t.Error("the logout is not confirmed")
	}
	wantSession(t, "a copy of what signed out", other, cookie, ErrNoSession)
	if err := p.m.EndEverywhere(httptest.NewRecorder(), with(phone), p.mustLookup(t, phone)); err != nil {
		t.Errorf("everywhere: %v", err)
	}
	wantSession(t, "another session of theirs", other, phone, ErrNoSession)
	f.advance(usedEvery)
	bobs := other.start(t, other.bob())
	f.advance(usedEvery)
	if _, err := p.m.Lookup(with(bobs)); err != nil {
		t.Errorf("a request: %v", err)
	}
	open, _, err := p.m.Sessions(t.Context(), p.mustLookup(t, bobs))
	if err != nil || len(open) == 0 || !open[0].Used.Equal(f.clock.Now()) {
		t.Errorf("when it was last used is not written: %+v, %v", open, err)
	}
	if strings.Contains(p.logs.String(), "WARN") {
		t.Errorf("it passes for a store that fails:\n%s", p.logs)
	}
}

// Requests that are under way at once find the same old "last used", and one of them writes.
func TestManyRequestsWriteUsedOnce(t *testing.T) {
	f := newRecorded(t)
	p := f.pod()
	cookie := p.start(t, p.user())
	f.advance(usedEvery)
	writes := f.asked("SET")
	const many = 10
	p.way.hold()
	answers := make(chan error, many)
	for range many {
		go func() { _, err := p.lookup(cookie); answers <- err }()
	}
	// The first has asked, and the others wait for the next question together.
	eventually(t, "an answer is held", func() bool { return p.way.holds() == 1 })
	time.Sleep(50 * time.Millisecond)
	p.way.release()
	for range many {
		if err := <-answers; err != nil {
			t.Error(err)
		}
	}
	if n := writes(); n != 1 {
		t.Errorf("%d requests at once wrote it %d times, want once", many, n)
	}
}

// The metric is true while nobody asks: the process looks by itself.
func TestAProcessLooksByItself(t *testing.T) {
	t.Parallel()
	f := newRecorded(t)
	p := f.running()
	eventually(t, "the store is up", func() bool { return p.metric(t, "krm_foyer_session_store_reachable 1") })
	p.way.breakIt()
	eventually(t, "the metric says that it is down", func() bool { return p.metric(t, "krm_foyer_session_store_reachable 0") })
	p.way.repair()
	eventually(t, "the metric says that it is back", func() bool { return p.metric(t, "krm_foyer_session_store_reachable 1") })
}

// The limit that docs/design.md names: a process that alone cannot reach the store does not
// hear of a logout elsewhere. It goes on for the ten minutes since it last heard, and no
// longer.
func TestAProcessCutOffByItself(t *testing.T) {
	f := newRecorded(t)
	one, cut := f.running(), f.running()
	cookie := one.start(t, one.user())
	cut.mustLookup(t, cookie)
	cut.way.breakIt()
	if confirmed, _ := one.end(cookie); !confirmed {
		t.Fatal("the logout is not confirmed")
	}
	f.advance(storeGrace - time.Second)
	wantSession(t, "a copy, almost ten minutes later", cut, cookie, nil)
	f.advance(time.Second)
	wantSession(t, "a copy, after ten minutes", cut, cookie, ErrUnavailable)
	cut.way.repair()
	eventually(t, "it hears of the logout", func() bool { _, err := cut.lookup(cookie); return errors.Is(err, ErrNoSession) })
}

// More requests at once than there are connections for. They wait for each other, and that is
// not a store that fails.
func TestACrowdIsNoOutage(t *testing.T) {
	f := newRecorded(t)
	p, other := f.running(), f.running()
	seen, unseen := p.start(t, p.user()), other.start(t, other.bob())
	// Every question that can be asked is under way, and takes its time.
	for range cap(p.m.records.asking) {
		p.m.records.asking <- struct{}{}
	}
	start := time.Now()
	// Not even one it saw: a crowd must not keep a session open that ended elsewhere.
	wantSession(t, "a session it saw", p, seen, ErrUnavailable)
	wantSession(t, "a session it never saw", p, unseen, ErrUnavailable)
	if took := time.Since(start); took > 3*askTimeout+500*time.Millisecond {
		t.Errorf("two requests waited %v", took)
	}
	for range cap(p.m.records.asking) {
		<-p.m.records.asking
	}
	wantSession(t, "a session it saw", p, seen, nil)
	wantSession(t, "a session it never saw", p, unseen, nil)
	if strings.Contains(p.logs.String(), "WARN") || !p.metric(t, "krm_foyer_session_store_reachable 1") {
		t.Errorf("a crowd passes for a store that fails:\n%s", p.logs)
	}
	if !p.metric(t, `krm_foyer_session_store_questions_total{result="busy"} 2`) {
		t.Error("the metric does not show who waited too long")
	}
}

// A store that hangs, and more requests than it can be asked for. Those that wait go on as
// soon as it is known that it is down.
func TestACrowdAtAStoreThatHangs(t *testing.T) {
	f := newRecorded(t)
	p := f.running()
	var cookies []*http.Cookie
	for range 4 * cap(p.m.records.asking) {
		cookies = append(cookies, p.start(t, p.user()))
	}
	p.way.hold()
	defer p.way.release()
	var refused atomic.Int32
	var wg sync.WaitGroup
	for _, cookie := range cookies {
		wg.Go(func() {
			if _, err := p.lookup(cookie); err != nil {
				refused.Add(1)
			}
		})
	}
	wg.Wait()
	if n := refused.Load(); n != 0 {
		t.Errorf("%d requests of sessions it saw were refused", n)
	}
}
