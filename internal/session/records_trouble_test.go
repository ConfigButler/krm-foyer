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

	// The number itself: raising the limit is a decision, and not a side effect.
	if maxEnded != 4 {
		t.Errorf("one request may end %d sessions in the store, want 4", maxEnded)
	}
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

// Many sessions are due at the same moment. They write with the same turns as everybody else, and
// nobody waits for one: who finds none writes it with a later request. That is not a store that
// takes no writes.
func TestManySessionsWriteUsedAtOnce(t *testing.T) {
	const many = 300
	f := newRecorded(t)
	p := f.running()
	var cookies []*http.Cookie
	for range many {
		cookies = append(cookies, p.start(t, p.user()))
	}
	f.advance(usedEvery)
	var under, most, written atomic.Int64
	f.server.Server().SetPreHook(func(_ *server.Peer, got string, _ ...string) bool {
		if got == "SET" {
			now := under.Add(1)
			for m := most.Load(); now > m && !most.CompareAndSwap(m, now); m = most.Load() {
			}
			time.Sleep(200 * time.Millisecond)
			under.Add(-1)
			written.Add(1)
		}
		return false
	})
	eventually(t, "every session has written it", func() bool {
		var wg sync.WaitGroup
		for _, cookie := range cookies {
			wg.Go(func() { wantSession(t, "a request", p, cookie, nil) })
		}
		wg.Wait()
		return written.Load() >= many
	})
	if n := most.Load(); n > int64(cap(p.m.records.writing)) {
		t.Errorf("%d writes at once", n)
	}
	if n := written.Load(); n != many {
		t.Errorf("%d writes for %d sessions", n, many)
	}
	if strings.Contains(p.logs.String(), "WARN") {
		t.Errorf("a crowd passes for a store that takes no writes:\n%s", p.logs)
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
	var wg sync.WaitGroup
	// Not even one it saw: a crowd must not keep a session open that ended elsewhere.
	wg.Go(func() { wantSession(t, "a session it saw", p, seen, ErrUnavailable) })
	wg.Go(func() { wantSession(t, "a session it never saw", p, unseen, ErrUnavailable) })
	wg.Wait()
	if took := time.Since(start); took > patience+500*time.Millisecond {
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

// A store hangs, and far more requests wait than it can be asked for, each of a session of its
// own. As soon as it is known that it is down, all go on whose session it saw, and nobody else is
// asked about. Only those who were asked about right before that have a second of their own. Who
// cannot go on without an answer waits for the store to come back, for no longer than their patience.
func TestACrowdAtAStoreThatHangs(t *testing.T) {
	const many = 1800
	for name, late := range map[string]time.Duration{"from the start": 0, "while they wait": 500 * time.Millisecond} {
		t.Run(name, func(t *testing.T) {
			f := newRecorded(t)
			p, other := f.running(), f.running()
			var seen, unseen []*http.Cookie
			for range many / 2 {
				seen, unseen = append(seen, p.start(t, p.user())), append(unseen, other.start(t, other.bob()))
			}
			if late > 0 {
				f.slow(50 * time.Millisecond) // so the queue takes nearly three seconds
			} else {
				p.way.hold()
			}
			defer p.way.release()
			hangs := time.Now().Add(late)
			var wrong atomic.Int32
			var wg, known sync.WaitGroup
			ask := func(cookie *http.Cookie, seen bool) {
				_, err := p.lookup(cookie)
				if err != nil && (seen || !errors.Is(err, ErrUnavailable)) {
					wrong.Add(1)
				}
			}
			for i := range many / 2 {
				known.Go(func() { ask(seen[i], true) })
				wg.Go(func() { ask(unseen[i], false) })
			}
			if late > 0 {
				time.Sleep(time.Until(hangs))
				p.way.hold()
			}
			known.Wait()
			if took := time.Since(hangs); took > 2*askTimeout+500*time.Millisecond {
				t.Errorf("the last one it saw waited %v after it hung", took)
			}
			wg.Wait()
			if took := time.Since(hangs.Add(-late)); took > patience+500*time.Millisecond {
				t.Errorf("the last one it never saw waited %v", took)
			}
			if n := int(p.value(t, `krm_foyer_session_store_questions_total{result="failed"}`)); n == 0 || n > 2*cap(p.m.records.asking) {
				t.Errorf("%d questions were asked in vain", n)
			}
			if n := wrong.Load(); n != 0 {
				t.Errorf("%d requests were refused whose session it saw, or for another reason", n)
			}
			if !p.metric(t, `krm_foyer_session_store_questions_total{result="busy"} 0`) {
				t.Error("somebody waited until their patience ended")
			}
		})
	}
}

// No answer comes for a moment, to anybody: the process or the store is short of CPU. Nobody asked
// later and was answered, so the store counts as down. Who comes with a session that this process
// never saw waits until it is back, and then the store decides.
func TestAStoreThatIsSilentForAMoment(t *testing.T) {
	type pods struct{ p, other pod }
	for name, test := range map[string]struct {
		next func(s pods, unseen *http.Cookie, leave func())
		want error
		most time.Duration
	}{
		"it comes back": {func(s pods, _ *http.Cookie, _ func()) { s.p.way.release() }, nil, 2 * tryEvery},
		"and the session ended meanwhile": {func(s pods, unseen *http.Cookie, _ func()) {
			s.other.end(unseen)
			s.p.way.release()
		}, ErrNoSession, 2 * tryEvery},
		"then it refuses":   {func(s pods, _ *http.Cookie, _ func()) { s.p.way.breakIt() }, ErrUnavailable, 2 * tryEvery},
		"the client leaves": {func(_ pods, _ *http.Cookie, leave func()) { leave() }, ErrUnavailable, 200 * time.Millisecond},
		"it stays away":     {func(pods, *http.Cookie, func()) {}, ErrUnavailable, patience - askTimeout/2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRecorded(t)
			s := pods{f.running(), f.running()}
			seen, unseen := s.p.start(t, s.p.user()), s.other.start(t, s.other.bob())
			newcomer := s.other.start(t, s.other.user())
			s.p.way.hold()
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			start, answer := time.Now(), make(chan error, 1)
			go func() {
				_, err := s.p.m.Lookup(request(http.MethodGet, unseen).WithContext(ctx))
				answer <- err
			}()
			eventually(t, "the store is down", func() bool { return s.p.metric(t, "krm_foyer_session_store_reachable 0") })
			select {
			case err := <-answer:
				t.Fatalf("it did not wait: %v", err)
			case <-time.After(200 * time.Millisecond):
			}
			wantSession(t, "a session it saw, meanwhile", s.p, seen, nil)
			// Somebody who comes only now has not asked, and waits all the same.
			comes := make(chan error, 1)
			go func() {
				_, err := s.p.m.Lookup(request(http.MethodGet, newcomer).WithContext(ctx))
				comes <- err
			}()
			select {
			case err := <-comes:
				t.Fatalf("who came during the silence did not wait: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			then := time.Now()
			test.next(s, unseen, leave)
			if err := <-answer; !errors.Is(err, test.want) {
				t.Errorf("it got %v, want %v", err, test.want)
			}
			if took := time.Since(then); took > test.most {
				t.Errorf("that took %v, want at most %v", took, test.most)
			}
			if took := time.Since(start); took > patience+500*time.Millisecond {
				t.Errorf("it waited %v in all", took)
			}
			want := test.want
			if errors.Is(want, ErrNoSession) {
				want = nil // that was the other's session
			}
			if err := <-comes; !errors.Is(err, want) {
				t.Errorf("who came during the silence got %v, want %v", err, want)
			}
			if name != "it stays away" {
				return
			}
			// Only the first moments are like that.
			time.Sleep(askTimeout + 200*time.Millisecond)
			start = time.Now()
			wantSession(t, "a session it never saw, later", s.p, unseen, ErrUnavailable)
			if took := time.Since(start); took > 200*time.Millisecond {
				t.Errorf("who comes later waits %v", took)
			}
		})
	}
}

// The store comes back at any moment of a request, over and over: that is no reason to refuse it.
func TestTheMomentTheStoreIsBack(t *testing.T) {
	f := newRecorded(t)
	p, other := f.running(), f.pod()
	s := other.mustLookup(t, other.start(t, other.user()))
	rs, until := p.m.records, time.Now().Add(time.Second)
	var refused, rounds atomic.Int32
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for time.Now().Before(until) {
				if _, err := rs.withoutAskingYet(t.Context(), s, until.Add(patience)); err != nil {
					refused.Add(1)
				}
			}
		})
	}
	for time.Now().Before(until) {
		rs.mu.Lock()
		rs.failed(context.DeadlineExceeded, time.Now())
		rs.mu.Unlock()
		if !rs.probe(t.Context()) {
			t.Fatal("the store is not back")
		}
		rounds.Add(1)
	}
	wg.Wait()
	if n := refused.Load(); n != 0 {
		t.Errorf("%d requests were refused in %d returns of the store", n, rounds.Load())
	}
}

// A session ends at another process while a request of it waits for its turn. The question is
// asked after the wait, so the request does not get through.
func TestASessionThatEndsInTheQueue(t *testing.T) {
	f := newRecorded(t)
	p, other := f.running(), f.running()
	cookie := p.start(t, p.user())
	wantSession(t, "before", p, cookie, nil)
	turns := p.m.records.asking
	for range cap(turns) {
		turns <- struct{}{}
	}
	got := make(chan error, 1)
	go func() { _, err := p.lookup(cookie); got <- err }()
	eventually(t, "the request waits", func() bool {
		p.m.records.mu.Lock()
		defer p.m.records.mu.Unlock()
		for _, k := range p.m.records.sessions {
			if k.question.next != nil {
				return true
			}
		}
		return false
	})
	if confirmed, _ := other.end(cookie); !confirmed {
		t.Fatal("the logout is not confirmed")
	}
	for range cap(turns) {
		<-turns
	}
	if err := <-got; !errors.Is(err, ErrNoSession) {
		t.Errorf("the request that waited: %v, want %v", err, ErrNoSession)
	}
}

// A store that is slow is still a store: what it answers within a second counts, and a login or
// a logout has two.
func TestASlowStore(t *testing.T) {
	f := newRecorded(t)
	p, other := f.running(), f.running()
	cookie := other.start(t, other.user())
	s := other.mustLookup(t, cookie)
	f.slow(700 * time.Millisecond)
	wantSession(t, "a question answered after 0.7 s", p, cookie, nil)
	// The wait for a turn does not take from that time.
	for _, turns := range []chan struct{}{p.m.records.asking, p.m.records.writing} {
		for range cap(turns) {
			turns <- struct{}{}
		}
		time.AfterFunc(askTimeout, func() {
			for range cap(turns) {
				<-turns
			}
		})
	}
	listed := make(chan error, 1)
	go func() { _, _, err := p.m.Sessions(t.Context(), s); listed <- err }()
	wantSession(t, "a question answered after 0.7 s, and a second in the queue", p, cookie, nil)
	if err := <-listed; err != nil {
		t.Errorf("a list answered after 0.7 s, and a second in the queue: %v", err)
	}
	f.slow(1200 * time.Millisecond)
	w := httptest.NewRecorder()
	if err := p.m.Start(w, request(http.MethodGet), p.bob()); err != nil {
		t.Errorf("a login answered after 1.2 s: %v", err)
	}
	if confirmed, _ := p.end(cookie); !confirmed {
		t.Error("a logout answered after 1.2 s is not confirmed")
	}
	if strings.Contains(p.logs.String(), "WARN") {
		t.Errorf("a slow store passes for one that fails:\n%s", p.logs)
	}
}

// One question runs out of time, and somebody who asked later has their answer, whatever it says.
// That is one answer lost, and not a store that is down. Where the session was seen it goes on, and
// where it was not, the request asks once more: with several pods, people come to one that never
// saw them all the time.
func TestOneLostAnswer(t *testing.T) {
	for name, later := range map[string]func(t *testing.T, p pod, open, ended *http.Cookie){
		"somebody with a session":       func(t *testing.T, p pod, open, _ *http.Cookie) { wantSession(t, "the other", p, open, nil) },
		"somebody whose session ended":  func(t *testing.T, p pod, _, ended *http.Cookie) { wantSession(t, "the other", p, ended, ErrNoSession) },
		"the process, to see how it is": func(t *testing.T, p pod, _, _ *http.Cookie) { p.m.records.probe(t.Context()) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newRecorded(t)
			p, other := f.pod(), f.running()
			p.m.records.reached.Store(true)
			seen, unseen, gone := p.start(t, p.user()), other.start(t, other.user()), other.start(t, other.user())
			open, ended := p.start(t, p.bob()), other.start(t, other.bob())
			other.end(ended)
			other.end(gone)
			p.way.hold()
			got := map[string]chan error{}
			for who, cookie := range map[string]*http.Cookie{"seen": seen, "unseen": unseen, "gone": gone} {
				answer := make(chan error, 1)
				got[who] = answer
				go func() { _, err := p.lookup(cookie); answer <- err }()
			}
			// The second attempts are held too.
			eventually(t, "each is asked twice", func() bool { return p.way.holds() >= 6 })
			release := p.way.part()
			defer release()
			later(t, p, open, ended)
			if err := <-got["seen"]; err != nil {
				t.Errorf("a session it saw: %v", err)
			}
			if err := <-got["unseen"]; err != nil {
				t.Errorf("a session it never saw: %v", err)
			}
			if err := <-got["gone"]; !errors.Is(err, ErrNoSession) {
				t.Errorf("one it never saw, which ended elsewhere: %v, want %v", err, ErrNoSession)
			}
			if p.m.records.down || strings.Contains(p.logs.String(), "WARN") {
				t.Errorf("a lost answer passes for a store that is down:\n%s", p.logs)
			}
		})
	}
}

// The answers about one session get lost each time, while the store answers about everybody else. Who
// comes with that session hears so within their patience, after as many questions as fit in it.
func TestAnswersThatAreAlwaysLost(t *testing.T) {
	for name, lose := range map[string]func(c *server.Peer){
		"at once":  func(c *server.Peer) { c.Close() },
		"too late": func(c *server.Peer) { time.Sleep(askTimeout + 200*time.Millisecond); c.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRecorded(t)
			p, other := f.running(), f.running()
			unseen, fine := other.start(t, other.user()), other.start(t, other.bob())
			handle := other.mustLookup(t, unseen).Handle()
			f.server.Server().SetPreHook(func(c *server.Peer, command string, args ...string) bool {
				if command != "GETRANGE" || !strings.HasSuffix(args[0], handle) {
					return false
				}
				lose(c)
				return true
			})
			start, done := time.Now(), make(chan struct{})
			go func() {
				defer close(done)
				wantSession(t, "a session it never saw", p, unseen, ErrUnavailable)
			}()
			for waits := true; waits; {
				wantSession(t, "another meanwhile", p, fine, nil)
				select {
				case <-done:
					waits = false
				case <-time.After(5 * time.Millisecond):
				}
			}
			if took := time.Since(start); took > patience+500*time.Millisecond {
				t.Errorf("it waited %v", took)
			}
			if n := int(p.value(t, `krm_foyer_session_store_questions_total{result="failed"}`)); n < 2 || n > int(patience/askTimeout) {
				t.Errorf("it was asked about %d times", n)
			}
			if strings.Contains(p.logs.String(), "WARN") {
				t.Errorf("lost answers pass for a store that is down:\n%s", p.logs)
			}
		})
	}
}

// The first answer gets lost, and then the queue does not move. Who waits has one patience for
// both, and nothing is asked again for somebody who has left.
func TestAQueueAfterALostAnswer(t *testing.T) {
	t.Run("who waits", func(t *testing.T) { queueAfterALostAnswer(t, false, patience) })
	t.Run("who has left", func(t *testing.T) { queueAfterALostAnswer(t, true, askTimeout) })
}

func queueAfterALostAnswer(t *testing.T, leaves bool, want time.Duration) {
	t.Parallel()
	f := newRecorded(t)
	p, other := f.running(), f.running()
	unseen, fine := other.start(t, other.user()), other.start(t, other.bob())
	handle := other.mustLookup(t, unseen).Handle()
	asked, never := make(chan struct{}, 9), make(chan struct{})
	defer close(never)
	f.server.Server().SetPreHook(func(c *server.Peer, command string, args ...string) bool {
		if command != "GETRANGE" || !strings.HasSuffix(args[0], handle) {
			return false
		}
		asked <- struct{}{}
		<-never
		c.Close()
		return true
	})
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	start, answer := time.Now(), make(chan error, 1)
	go func() {
		_, err := p.m.Lookup(request(http.MethodGet, unseen).WithContext(ctx))
		answer <- err
	}()
	<-asked
	wantSession(t, "another meanwhile", p, fine, nil)
	if leaves {
		leave()
	}
	turns := p.m.records.asking
	go func() {
		for range cap(turns) {
			turns <- struct{}{} // the last one waits for the question that gets lost
		}
	}()
	err, took := <-answer, time.Since(start)
	if !errors.Is(err, ErrUnavailable) {
		t.Errorf("a session it never saw: %v, want %v", err, ErrUnavailable)
	}
	if took < want-100*time.Millisecond || took > want+500*time.Millisecond {
		t.Errorf("it waited %s, want %s", took, want)
	}
	for range cap(turns) {
		<-turns
	}
}

// An answer says how things were when it was asked for. However late it comes, the ten minutes
// without a store begin there.
func TestALateAnswerIsAsOldAsItsQuestion(t *testing.T) {
	f := newRecorded(t)
	p, other := f.running(), f.running()
	cookie := other.start(t, other.user())
	p.way.hold()
	got := make(chan error, 1)
	go func() { _, err := p.lookup(cookie); got <- err }()
	eventually(t, "it is asked", func() bool { return p.way.holds() > 0 })
	f.advance(storeGrace - time.Minute)
	p.way.release()
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	p.way.breakIt()
	wantSession(t, "after nine minutes", p, cookie, nil)
	f.advance(time.Minute)
	wantSession(t, "after ten", p, cookie, ErrUnavailable)
}

// An end everywhere does not always know which sessions it ended. What was asked for before it,
// and comes after it, does not count as seen: without the store, no such session goes on.
func TestEverywhereOvertakesAnAnswer(t *testing.T) {
	for name, ask := range map[string]func(p pod, phone *http.Cookie) *http.Cookie{
		"a request": func(p pod, phone *http.Cookie) *http.Cookie {
			_, _ = p.lookup(phone)
			return phone
		},
		"a login": func(p pod, _ *http.Cookie) *http.Cookie {
			w := httptest.NewRecorder()
			_ = p.m.Start(w, request(http.MethodGet), p.user())
			cookies := w.Result().Cookies()
			return cookies[len(cookies)-1]
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRecorded(t)
			p, other := f.running(), f.pod()
			cookie, phone := p.start(t, p.user()), p.start(t, p.user())
			s := p.mustLookup(t, cookie)
			p.mustLookup(t, phone)
			p.way.hold()
			done := make(chan *http.Cookie, 1)
			go func() { done <- ask(p, phone) }()
			eventually(t, "it is asked", func() bool { return p.way.holds() > 0 })
			release := p.way.part()
			// The other process ends them, so this one does not hear which.
			for _, at := range []pod{other, p} {
				if err := at.m.EndEverywhere(httptest.NewRecorder(), request(http.MethodPost, cookie), s); err != nil {
					t.Fatal(err)
				}
			}
			release()
			late := <-done
			p.way.breakIt()
			wantSession(t, "without the store", p, late, ErrUnavailable)
			// It is not for ever: who signs in after that is seen.
			p.way.repair()
			eventually(t, "the store is back", func() bool { _, err := p.lookup(late); return errors.Is(err, ErrNoSession) })
			again := p.start(t, p.user())
			p.way.breakIt()
			wantSession(t, "a new login, without the store", p, again, nil)
		})
	}
}

// The store stops answering for good, while requests keep coming. That is found out within a
// second, as without them. Answers to what was asked before it stopped still come in
// meanwhile, and change nothing.
func TestAStoreThatStopsUnderACrowd(t *testing.T) {
	f := newRecorded(t)
	p := f.running()
	var cookies []*http.Cookie
	for range 500 {
		cookies = append(cookies, p.start(t, p.user()))
	}
	// Enough connections are open, so that what is held below is answers, and not greetings.
	var wg sync.WaitGroup
	f.slow(50 * time.Millisecond)
	for i := range cap(p.m.records.asking) {
		wg.Go(func() { wantSession(t, "before", p, cookies[i], nil) })
	}
	wg.Wait()
	f.server.Server().SetPreHook(nil)
	// Somebody new comes every 20 ms, whether the others have their answer or not.
	ctx, leave := context.WithCancel(t.Context())
	wg.Go(func() {
		for next := 0; sleep(ctx, 20*time.Millisecond); next++ {
			wg.Go(func() { _, _ = p.lookup(cookies[next%len(cookies)]) })
		}
	})
	defer wg.Wait()
	defer leave()
	time.Sleep(200 * time.Millisecond)
	// What is asked now is answered late.
	p.way.hold()
	eventually(t, "some answers are late", func() bool { return p.way.holds() >= 5 })
	late := p.way.holdAnew()
	const answers = `krm_foyer_session_store_questions_total{result="open"}`
	stopped, before := time.Now(), p.value(t, answers)
	defer p.way.release()
	time.AfterFunc(8*askTimeout/10, late)
	eventually(t, "the store is down", func() bool {
		p.m.records.mu.Lock()
		defer p.m.records.mu.Unlock()
		return p.m.records.down
	})
	if took := time.Since(stopped); took > askTimeout+300*time.Millisecond {
		t.Errorf("that took %v", took)
	}
	if n := p.value(t, answers) - before; n < 5 {
		t.Errorf("%v late answers came, so this does not show what they change", n)
	}
	if !p.metric(t, "krm_foyer_session_store_reachable 0") {
		t.Error("the metric does not show it")
	}
}
