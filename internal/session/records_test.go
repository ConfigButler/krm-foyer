package session

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"

	"github.com/ConfigButler/krm-foyer/internal/metrics"
	"github.com/ConfigButler/krm-foyer/internal/sessionstore"
)

// recorded is a session store, and pods that share it. They share a clock too: it moves the
// expiry of the records with the sessions.
type recorded struct {
	t      *testing.T
	server *miniredis.Miniredis
	clock  *clock
	// lifetime is the TokenLifetime of the pods.
	lifetime time.Duration
}

func newRecorded(t *testing.T) *recorded {
	t.Helper()
	f := &recorded{t: t, server: miniredis.RunT(t), clock: &clock{t: time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)}}
	f.server.SetTime(f.clock.Now())
	f.server.ClockTTL(true)
	return f
}

func (f *recorded) advance(d time.Duration) {
	f.clock.Advance(d)
	f.server.SetTime(f.clock.Now())
}

// pod is one process, with its own way to the store.
type pod struct {
	harness
	way     *way
	metrics *metrics.Metrics
	logs    *syncBuffer
}

// pod starts a process that does not run what Run does.
func (f *recorded) pod() pod {
	f.t.Helper()
	p := pod{way: newWay(f.t, f.server.Addr()), metrics: metrics.New(), logs: &syncBuffer{}}
	store, err := sessionstore.New(sessionstore.Config{Address: p.way.addr, KeyPrefix: "foyer", Now: f.clock.Now,
		Sealer: testKeys().For(SessionRecord), TokenLifetime: f.lifetime})
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = store.Close() })
	m, err := New(Config{Keys: testKeys(), Origin: origin, AbsoluteTimeout: maxAge, Now: f.clock.Now,
		Store: store, TokenLifetime: f.lifetime, Metrics: p.metrics, Logger: slog.New(slog.NewTextHandler(p.logs, nil))})
	if err != nil {
		f.t.Fatal(err)
	}
	p.harness = harness{m: m, clock: f.clock}
	return p
}

// running starts a process with Run, which has reached the store.
func (f *recorded) running() pod {
	f.t.Helper()
	p := f.pod()
	p.run(f.t)
	eventually(f.t, "the process is ready", p.m.Ready)
	return p
}

func (p pod) run(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.m.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

func (p pod) metric(t *testing.T, line string) bool {
	t.Helper()
	return slices.Contains(p.allMetrics(t), line)
}

// value is what the metrics say of series.
func (p pod) value(t *testing.T, series string) float64 {
	t.Helper()
	for _, line := range p.allMetrics(t) {
		if value, ok := strings.CutPrefix(line, series+" "); ok {
			v, err := strconv.ParseFloat(value, 64)
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
	}
	t.Fatalf("there is no %s", series)
	return 0
}

func (p pod) allMetrics(t *testing.T) []string {
	t.Helper()
	w := httptest.NewRecorder()
	p.metrics.Handler().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	return strings.Split(w.Body.String(), "\n")
}

func (p pod) end(cookies ...*http.Cookie) (confirmed bool, w *httptest.ResponseRecorder) {
	w = httptest.NewRecorder()
	return p.m.End(w, request(http.MethodPost, cookies...)), w
}

// live asks as the gate does, with a time to answer in.
func live(t *testing.T, ask func(context.Context) error) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	return ask(ctx) == nil
}

func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !is(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("after 10 seconds it is still not so that %s", what)
		}
	}
}

func wantSession(t *testing.T, who string, p pod, cookie *http.Cookie, want error) {
	t.Helper()
	if _, err := p.lookup(cookie); !errors.Is(err, want) {
		t.Errorf("%s: %v, want %v", who, err, want)
	}
}

// way is the network between one process and the store.
type way struct {
	addr string
	mu   sync.Mutex
	// broken refuses connections and has closed those that were open.
	broken bool
	// held is closed when answers may pass again. Nil passes them. Questions always pass:
	// what is held has been answered by the store.
	held chan struct{}
	// holding is how many answers wait for that.
	holding int
	conns   map[net.Conn]struct{}
}

func newWay(t *testing.T, to string) *way {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	w := &way{addr: ln.Addr().String(), conns: map[net.Conn]struct{}{}}
	t.Cleanup(func() { _ = ln.Close(); w.breakIt() })
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			up, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", to)
			if err != nil || !w.add(client, up) {
				_ = client.Close()
				if up != nil {
					_ = up.Close()
				}
				continue
			}
			go func() { _, _ = io.Copy(up, client); _ = up.Close() }()
			go w.answers(client, up)
		}
	}()
	return w
}

func (w *way) add(conns ...net.Conn) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.broken {
		return false
	}
	for _, c := range conns {
		w.conns[c] = struct{}{}
	}
	return true
}

func (w *way) answers(client, up net.Conn) {
	defer func() { _ = client.Close() }()
	buf := make([]byte, 64<<10)
	for first := true; ; first = false {
		n, err := up.Read(buf)
		if err != nil {
			return
		}
		w.mu.Lock()
		held := w.held
		// The first is the greeting of a new connection, and not an answer. The one to WATCH only
		// says that the login may be sent now.
		if held != nil && !first && string(buf[:n]) != "+OK\r\n" {
			w.holding++
			w.mu.Unlock()
			// The rest of this answer with it: otherwise whoever holds the next ones has it.
			_ = up.SetReadDeadline(time.Now().Add(5 * time.Millisecond))
			more, _ := up.Read(buf[n:])
			n += more
			_ = up.SetReadDeadline(time.Time{})
			<-held
			w.mu.Lock()
			w.holding--
		}
		w.mu.Unlock()
		if _, err := client.Write(buf[:n]); err != nil {
			return
		}
	}
}

func (w *way) breakIt() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.broken = true
	if w.held != nil {
		close(w.held)
		w.held = nil
	}
	for c := range w.conns {
		_ = c.Close()
	}
	clear(w.conns)
}

func (w *way) repair() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.broken = false
}

func (w *way) hold() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.held = make(chan struct{})
}

func (w *way) release() { w.part()() }

// part lets new answers pass, and returns what releases those that are held.
func (w *way) part() (release func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	held := w.held
	w.held = nil
	return func() { close(held) }
}

// holdAnew holds new answers apart from those that are held, and returns what releases the old.
func (w *way) holdAnew() (release func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	held := w.held
	w.held = make(chan struct{})
	return func() { close(held) }
}

// holds is how many answers are held.
func (w *way) holds() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.holding
}

// waiting is how many goroutines wait for a call that they joined.
func waiting(t *testing.T) int {
	t.Helper()
	var stacks strings.Builder
	if err := pprof.Lookup("goroutine").WriteTo(&stacks, 2); err != nil {
		t.Fatal(err)
	}
	return strings.Count(stacks.String(), "]).wait(")
}

// syncBuffer is a log several goroutines write to.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// bob is another user than harness.user.
func (h harness) bob() Session {
	s := h.user()
	s.Subject, s.Email = "bob-sub", "bob@example.com"
	return s
}

// Once a logout is answered, no process accepts the cookie, or a copy of it: not the one
// that handled it, not another, and not one that starts later. Open responses end when they
// next ask. Other sessions go on, the same user's too.
func TestALogoutEndsTheSessionEverywhere(t *testing.T) {
	f := newRecorded(t)
	pods := []pod{f.pod(), f.pod()}
	for i, handles := range pods {
		cookie, elsewhere, bobs := handles.start(t, handles.user()), handles.start(t, handles.user()), handles.start(t, handles.bob())
		var mine, others []func(context.Context) error
		for _, p := range pods {
			mine = append(mine, p.m.Watch(t.Context(), p.mustLookup(t, cookie)))
			for _, c := range []*http.Cookie{elsewhere, bobs} {
				others = append(others, p.m.Watch(t.Context(), p.mustLookup(t, c)))
			}
		}
		for _, ask := range slices.Concat(mine, others) {
			if !live(t, ask) {
				t.Fatal("a fresh response is not live")
			}
		}
		confirmed, w := handles.end(cookie)
		if !confirmed {
			t.Error("the logout is not confirmed")
		}
		if c := w.Result().Cookies(); len(c) != 1 || c[0].MaxAge >= 0 {
			t.Errorf("the logout set %v, want the cookie cleared", c)
		}
		for n, p := range append(pods, f.pod()) {
			copied := presented(cookie.Value)
			wantSession(t, "the copy", p, copied, ErrNoSession)
			wantSession(t, "the same user elsewhere", p, elsewhere, nil)
			wantSession(t, "another user", p, bobs, nil)
			if t.Failed() {
				t.Fatalf("at process %d, after a logout at process %d", n, i)
			}
		}
		f.advance(shareFor)
		for n, ask := range mine {
			if live(t, ask) {
				t.Errorf("a response at process %d went on after a logout at process %d", n, i)
			}
		}
		for _, ask := range others {
			if !live(t, ask) {
				t.Error("a response of another session ended")
			}
		}
	}
}

// A login in the same browser ends the session it replaces, for a copy of its cookie too.
func TestALoginEndsTheSessionItReplaces(t *testing.T) {
	f := newRecorded(t)
	one, two := f.pod(), f.pod()
	old := one.start(t, one.user())
	fresh := two.start(t, two.user(), old)
	for _, p := range []pod{one, two} {
		wantSession(t, "the session that was replaced", p, old, ErrNoSession)
		wantSession(t, "the new session", p, fresh, nil)
	}
}

// A request never takes the answer to a question from before it came: one that begins after a
// logout is answered must not hear what was so before. Here that answer is "open", and still
// under way. Those that come meanwhile share the next question.
func TestARequestAsksItsOwnQuestion(t *testing.T) {
	f := newRecorded(t)
	one, two := f.pod(), f.pod()
	cookie := one.start(t, one.user())
	asked := f.asked("GETRANGE")
	two.way.hold()
	ask := func() (answer chan error) {
		answer = make(chan error, 1)
		go func() { _, err := two.lookup(cookie); answer <- err }()
		return answer
	}
	before := ask()
	eventually(t, "the request asked, and its answer is held", func() bool { return asked() == 1 && two.way.holds() == 1 })
	if confirmed, _ := one.end(cookie); !confirmed {
		t.Fatal("the logout is not confirmed")
	}
	var after []chan error
	for range 50 {
		after = append(after, ask())
	}
	eventually(t, "they wait", func() bool { return waiting(t) == 51 })
	two.way.release()
	if err := <-before; err != nil {
		t.Errorf("the request before the logout: %v", err)
	}
	for _, answer := range after {
		if err := <-answer; !errors.Is(err, ErrNoSession) {
			t.Errorf("a request after the logout: %v, want ErrNoSession", err)
		}
	}
	if n := asked(); n != 2 {
		t.Errorf("%d questions, want 2", n)
	}
	// So the session does not go on here when the store goes down.
	two.way.breakIt()
	wantSession(t, "once the store is down", two, cookie, ErrNoSession)
}

// A request is under way while its session ends at the same process. The store said "open" to it
// before the logout, and that is heard only afterwards: the request is refused.
func TestALogoutOvertakesAnAnswer(t *testing.T) {
	f := newRecorded(t)
	p := f.pod()
	cookie := p.start(t, p.user())
	p.way.hold()
	answer := make(chan error, 1)
	go func() { _, err := p.lookup(cookie); answer <- err }()
	eventually(t, "the answer is held", func() bool { return p.way.holds() == 1 })
	release := p.way.part()
	if confirmed, _ := p.end(cookie); !confirmed {
		t.Fatal("the logout is not confirmed")
	}
	release()
	if err := <-answer; !errors.Is(err, ErrNoSession) {
		t.Errorf("the request: %v, want ErrNoSession", err)
	}
}

// asked counts a command the store has run, from now on.
func (f *recorded) asked(command string) func() int {
	var mu sync.Mutex
	n := 0
	f.server.Server().SetPreHook(func(_ *server.Peer, got string, _ ...string) bool {
		if got == command {
			mu.Lock()
			n++
			mu.Unlock()
		}
		return false
	})
	f.t.Cleanup(func() { f.server.Server().SetPreHook(nil) })
	return func() int { mu.Lock(); defer mu.Unlock(); return n }
}

// The open responses of one session ask one question at a time, and use an answer for a moment,
// that of a request too. Another session's ask their own.
func TestOpenResponsesShareAQuestion(t *testing.T) {
	f := newRecorded(t)
	p := f.pod()
	s, bobs := p.mustLookup(t, p.start(t, p.user())), p.mustLookup(t, p.start(t, p.bob()))
	asked := f.asked("GETRANGE")
	ask := func(s Session, n int) chan bool {
		answers := make(chan bool, n)
		for range n {
			watch := p.m.Watch(t.Context(), s)
			go func() { answers <- live(t, watch) }()
		}
		return answers
	}
	if !<-ask(s, 1) || asked() != 0 {
		t.Errorf("a response asked right after a request: %d questions", asked())
	}
	f.advance(shareFor)
	p.way.hold()
	mine, others := ask(s, 50), ask(bobs, 50)
	eventually(t, "both sessions asked", func() bool { return asked() == 2 })
	p.way.release()
	for range 50 {
		if !<-mine || !<-others {
			t.Fatal("a response ended")
		}
	}
	if n := asked(); n != 2 {
		t.Errorf("100 responses of two sessions asked %d questions, want 2", n)
	}
	f.advance(shareFor - time.Millisecond)
	if !<-ask(s, 1) || asked() != 2 {
		t.Errorf("a response asked again at once: %d questions", asked())
	}
	f.advance(time.Millisecond)
	if !<-ask(s, 1) || asked() != 3 {
		t.Errorf("a response did not ask again after %v: %d questions", shareFor, asked())
	}
}

// With a short session check an answer counts for a third of it at most: the next check then
// hears of a logout elsewhere.
func TestAShortCheckTakesNoOldAnswer(t *testing.T) {
	f := newRecorded(t)
	p := f.pod()
	watch := p.m.Watch(t.Context(), p.mustLookup(t, p.start(t, p.user())))
	asked := f.asked("GETRANGE")
	check := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 600*time.Millisecond)
		defer cancel()
		if err := watch(ctx); err != nil {
			t.Error(err)
		}
	}
	f.advance(100 * time.Millisecond)
	if check(); asked() != 0 {
		t.Errorf("an answer of 0.1 seconds ago was not good enough: %d questions", asked())
	}
	f.advance(150 * time.Millisecond)
	if check(); asked() != 1 {
		t.Errorf("an answer of 0.25 seconds ago was good enough for a check of 0.6: %d questions", asked())
	}
}

// The table "When Valkey is down" in docs/design.md, row by row.
func TestWhileTheStoreIsDown(t *testing.T) {
	f := newRecorded(t)
	p, other := f.running(), f.running()
	seen, leaves := p.start(t, p.user()), p.start(t, p.bob())
	unseen := other.start(t, other.user())
	watch := p.m.Watch(t.Context(), p.mustLookup(t, seen))
	leaving := p.m.Watch(t.Context(), p.mustLookup(t, leaves))
	if !p.metric(t, "krm_foyer_session_store_reachable 1") {
		t.Error("the metric does not say that the store can be reached")
	}

	p.way.breakIt()
	fresh := f.pod() // a pod that starts now, and cannot reach it either
	fresh.way.breakIt()
	fresh.run(t)

	wantSession(t, "a session this process saw", p, seen, nil)
	wantSession(t, "a session it never saw", p, unseen, ErrUnavailable)
	if !live(t, watch) {
		t.Error("the stream of a session it saw ended")
	}

	// Signing in is refused, and changes nothing for the browser that tries.
	w := httptest.NewRecorder()
	if err := p.m.Start(w, request(http.MethodGet, seen), p.user()); !errors.Is(err, ErrUnavailable) {
		t.Errorf("a login: %v, want ErrUnavailable", err)
	}
	if c := w.Result().Cookies(); len(c) != 0 {
		t.Errorf("a login that was refused set %v", c)
	}
	wantSession(t, "the session in that browser", p, seen, nil)

	// Signing out everywhere is not confirmed, and the cookie stays to try again.
	w = httptest.NewRecorder()
	if err := p.m.EndEverywhere(w, request(http.MethodPost, seen), p.mustLookup(t, seen)); !errors.Is(err, ErrUnavailable) {
		t.Errorf("signing out everywhere: %v, want ErrUnavailable", err)
	}
	if c := w.Result().Cookies(); len(c) != 0 {
		t.Errorf("signing out everywhere set %v, and is not confirmed", c)
	}
	if _, _, err := p.m.Sessions(t.Context(), p.mustLookup(t, seen)); !errors.Is(err, ErrUnavailable) {
		t.Errorf("the list of sessions: %v, want ErrUnavailable", err)
	}

	// Signing out here: this process refuses the session at once, and says that it is not
	// confirmed. Another one does not know.
	confirmed, rec := p.end(leaves)
	if confirmed {
		t.Error("a logout that the store has not heard of is confirmed")
	}
	if c := rec.Result().Cookies(); len(c) != 1 || c[0].MaxAge >= 0 {
		t.Errorf("the logout set %v, want the cookie cleared", c)
	}
	wantSession(t, "the session that signed out", p, leaves, ErrNoSession)
	if live(t, leaving) {
		t.Error("its stream went on")
	}
	wantSession(t, "at another process", other, leaves, nil)
	if !p.metric(t, "krm_foyer_logouts_waiting 1") || !p.metric(t, "krm_foyer_session_store_reachable 0") {
		t.Error("the metrics do not show the logout that waits and the store that is down")
	}
	if fresh.m.Ready() {
		t.Error("a process is ready that has never reached the store")
	}

	// Ten minutes, and no longer. Streams too.
	f.advance(storeGrace - time.Second)
	wantSession(t, "almost ten minutes later", p, seen, nil)
	if !live(t, watch) {
		t.Error("the stream ended before its ten minutes")
	}
	f.advance(time.Second)
	wantSession(t, "after ten minutes", p, seen, ErrUnavailable)
	if live(t, watch) {
		t.Error("the stream went on after ten minutes")
	}
	if !p.m.Ready() {
		t.Error("a process that was ready no longer is: all of them would be out of service")
	}

	// Back. Nobody does anything for it.
	p.way.repair()
	fresh.way.repair()
	eventually(t, "the other process refuses the session that signed out", func() bool {
		_, err := other.lookup(leaves)
		return errors.Is(err, ErrNoSession)
	})
	eventually(t, "the new process is ready", fresh.m.Ready)
	for _, c := range []*http.Cookie{seen, unseen} {
		wantSession(t, "once the store is back", p, c, nil)
	}
	wantSession(t, "the session that signed out", p, leaves, ErrNoSession)
	if !p.metric(t, "krm_foyer_logouts_waiting 0") || !p.metric(t, "krm_foyer_session_store_reachable 1") {
		t.Error("the metrics do not show that it is over")
	}
	for _, secret := range []string{idToken, seen.Value, leaves.Value, "alice", "bob"} {
		if strings.Contains(p.logs.String(), secret) {
			t.Errorf("the log holds %q", secret)
		}
	}
	if n := strings.Count(p.logs.String(), "cannot be reached"); n != 1 {
		t.Errorf("the log says %d times that the store cannot be reached, want once:\n%s", n, p.logs)
	}
}

// A store that hangs costs a request a second, and the ones after it nothing. A stream that
// is asked about meanwhile goes on.
func TestAStoreThatHangs(t *testing.T) {
	f := newRecorded(t)
	p := f.running()
	cookie := p.start(t, p.user())
	watch := p.m.Watch(t.Context(), p.mustLookup(t, cookie))
	f.advance(shareFor)
	p.way.hold()
	defer p.way.release()
	start := time.Now()
	if !live(t, watch) {
		t.Error("the stream ended")
	}
	wantSession(t, "a request", p, cookie, nil)
	if took := time.Since(start); took > 2*askTimeout+500*time.Millisecond {
		t.Errorf("a stream and a request took %v", took)
	}
	start = time.Now()
	for range 200 {
		wantSession(t, "a request", p, cookie, nil)
	}
	if took := time.Since(start); took > askTimeout/2 {
		t.Errorf("200 requests took %v while the store hangs", took)
	}
	// Asked with little time, a stream has its answer in time.
	quick := f.running()
	s := quick.mustLookup(t, cookie)
	f.advance(shareFor)
	quick.way.hold()
	defer quick.way.release()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if quick.m.Watch(t.Context(), s)(ctx) != nil || ctx.Err() != nil {
		t.Error("a stream that has to answer soon waited too long for the store, and ended")
	}
}

// What another process ended does not go on here because the store goes down afterwards.
func TestEndedElsewhereAndThenDown(t *testing.T) {
	f := newRecorded(t)
	one, two := f.pod(), f.pod()
	cookie := one.start(t, one.user())
	wantSession(t, "before", two, cookie, nil)
	one.end(cookie)
	wantSession(t, "after the logout", two, cookie, ErrNoSession)
	two.way.breakIt()
	wantSession(t, "once the store is down", two, cookie, ErrNoSession)
	one.way.breakIt()
	wantSession(t, "where the logout was", one, cookie, ErrNoSession)
}

// A login's record was written, and the answer did not come. The user is told that it
// failed, so the record must not stay in the list of their sessions.
func TestALoginThatFailedLeavesNoRecord(t *testing.T) {
	f := newRecorded(t)
	p, other := f.running(), f.pod()
	own := other.start(t, other.user())
	p.way.hold()
	w := httptest.NewRecorder()
	if err := p.m.Start(w, request(http.MethodGet), p.user()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("a login without an answer: %v, want ErrUnavailable", err)
	}
	if p.metric(t, "krm_foyer_logouts_waiting 1") {
		t.Error("a login that failed counts as a logout that waits")
	}
	s := other.mustLookup(t, own)
	if _, total, err := other.m.Sessions(t.Context(), s); err != nil || total != 2 {
		t.Fatalf("%d sessions, %v: the record was not written, so this tests nothing", total, err)
	}
	p.way.release()
	eventually(t, "only the real session is in the list", func() bool {
		open, total, err := other.m.Sessions(t.Context(), s)
		return err == nil && total == 1 && len(open) == 1 && open[0].Handle == s.Handle()
	})
}

// A process that stops keeps trying to write its logouts for as long as it may, and counts
// what it has to give up.
func TestFinish(t *testing.T) {
	f := newRecorded(t)
	p, other := f.pod(), f.pod()
	late, lost := p.start(t, p.user()), p.start(t, p.bob())
	p.way.breakIt()
	if confirmed, _ := p.end(late); confirmed {
		t.Fatal("confirmed")
	}
	time.AfterFunc(500*time.Millisecond, p.way.repair)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	p.m.Finish(ctx)
	if ctx.Err() != nil {
		t.Error("Finish went on after everything was written")
	}
	wantSession(t, "a logout written at the last moment", other, late, ErrNoSession)
	if !p.metric(t, "krm_foyer_logouts_lost_total 0") {
		t.Error("a logout that was written counts as lost")
	}

	p.way.breakIt()
	p.end(lost)
	ctx, cancel = context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	p.m.Finish(ctx)
	if !p.metric(t, "krm_foyer_logouts_lost_total 1") || !strings.Contains(p.logs.String(), "logouts=1") {
		t.Error("a logout that was given up is not counted, or not in the log")
	}
	// What is lost: this is the limit docs/design.md names.
	wantSession(t, "a logout that was given up", other, lost, nil)
}

// The store loses everything: everyone signs in again, and no session that ended is back.
func TestTheStoreLosesItsData(t *testing.T) {
	f := newRecorded(t)
	p := f.pod()
	open, ended := p.start(t, p.user()), p.start(t, p.user())
	p.end(ended)
	f.server.FlushAll()
	wantSession(t, "an open session", p, open, ErrNoSession)
	wantSession(t, "an ended session", p, ended, ErrNoSession)
	fresh := p.start(t, p.user(), open)
	for _, p := range []pod{p, f.pod()} { // one that remembers, and one that has to ask
		wantSession(t, "after signing in again", p, fresh, nil)
		wantSession(t, "an open session", p, open, ErrNoSession)
		wantSession(t, "an ended session", p, ended, ErrNoSession)
	}
}

// A cookie from before there was a store has no record, so it is no session.
func TestACookieWithoutARecord(t *testing.T) {
	f := newRecorded(t)
	before := newHarnessWith(t, f.clock, testKeys(), maxAge)
	wantSession(t, "a cookie from before the store", f.pod(), before.start(t, before.user()), ErrNoSession)
}

// A request says that its session is used, and so does an open stream: once every few minutes,
// however many there are.
func TestWhenASessionWasLastUsed(t *testing.T) {
	f := newRecorded(t)
	p, other := f.pod(), f.pod()
	cookie := p.start(t, p.user())
	began := f.clock.Now()
	s := p.mustLookup(t, cookie)
	watch := p.m.Watch(t.Context(), s)
	used := func() time.Time {
		t.Helper()
		open, _, err := p.m.Sessions(t.Context(), s)
		if err != nil || len(open) != 1 {
			t.Fatalf("%+v, %v", open, err)
		}
		return open[0].Used
	}
	f.advance(usedEvery - time.Second)
	p.mustLookup(t, cookie)
	if got := used(); !got.Equal(began) {
		t.Errorf("used %v after it began, and written already", got.Sub(began))
	}
	f.advance(time.Hour)
	writes := f.asked("SET")
	for range 20 {
		if !live(t, watch) {
			t.Fatal("the stream ended")
		}
	}
	for range 200 { // it is written once the stream has its answer
		if used().Equal(f.clock.Now()) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := used(); !got.Equal(f.clock.Now()) {
		t.Errorf("last used %v ago, and a stream of it is open", f.clock.Now().Sub(got))
	}
	if n := writes(); n != 1 {
		t.Errorf("20 checks of a stream wrote it %d times, want once", n)
	}
	f.advance(time.Hour)
	writes = f.asked("SET")
	for range 20 {
		p.mustLookup(t, cookie)
		other.mustLookup(t, cookie)
	}
	if got := used(); !got.Equal(f.clock.Now()) {
		t.Errorf("last used %v ago, and it is in use", f.clock.Now().Sub(got))
	}
	if n := writes(); n != 1 {
		t.Errorf("40 requests wrote it %d times, want once", n)
	}
}

// The list: the latest login first, this session always in it, how many there are, and the
// end as this deployment has it.
func TestSessions(t *testing.T) {
	f := newRecorded(t)
	p := f.pod()
	r := request(http.MethodGet)
	r.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64; rv:146.0) Gecko/20100101 Firefox/146.0")
	w := httptest.NewRecorder()
	if err := p.m.Start(w, r, p.user()); err != nil {
		t.Fatal(err)
	}
	s := p.mustLookup(t, w.Result().Cookies()[0])
	p.start(t, p.bob())
	f.advance(time.Minute)
	phone := p.mustLookup(t, p.start(t, p.user()))
	open, total, err := p.m.Sessions(t.Context(), s)
	if err != nil || total != 2 || len(open) != 2 || open[0].Handle != phone.Handle() || open[1].Handle != s.Handle() {
		t.Fatalf("%d of %d sessions, %v: %+v", len(open), total, err, open)
	}
	if got := open[1]; got.Device != "Firefox on Linux" || !got.Began.Equal(s.Issued) || !got.Ends.Equal(s.Expires) {
		t.Errorf("the session is listed as %+v", got)
	}
	if open[0].Device != "Unknown browser" {
		t.Errorf("a client without a User-Agent is %q", open[0].Device)
	}
	p.m.absolute = time.Hour
	if open, _, _ := p.m.Sessions(t.Context(), s); !open[1].Ends.Equal(s.Issued.Add(time.Hour)) {
		t.Errorf("under a lower timeout the session ends at %v, want %v", open[1].Ends, s.Issued.Add(time.Hour))
	}
	p.m.absolute = maxAge

	f.advance(time.Minute)
	const many = maxListed + 50
	for range many {
		p.start(t, p.user())
	}
	open, total, err = p.m.Sessions(t.Context(), s)
	if err != nil || len(open) != maxListed || total != many+2 {
		t.Fatalf("%d of %d sessions, %v, want %d of %d", len(open), total, err, maxListed, many+2)
	}
	if !slices.ContainsFunc(open, func(o sessionstore.Open) bool { return o.Handle == s.Handle() }) {
		t.Error("the list leaves out the session that asks for it")
	}
}

// A session that ended here while the store was down is not in this process's list, though
// its record is still there: the logout waits to be written.
func TestTheListLeavesOutALogoutThatWaits(t *testing.T) {
	f := newRecorded(t)
	p, other := f.pod(), f.pod()
	cookie, phone := p.start(t, p.user()), p.start(t, p.user())
	p.way.breakIt()
	if confirmed, _ := p.end(phone); confirmed {
		t.Fatal("confirmed")
	}
	p.way.repair()
	s := p.mustLookup(t, cookie)
	if _, total, err := other.m.Sessions(t.Context(), s); err != nil || total != 2 {
		t.Fatalf("%d sessions, %v: the logout is written already, so this tests nothing", total, err)
	}
	open, total, err := p.m.Sessions(t.Context(), s)
	if err != nil || total != 1 || len(open) != 1 || open[0].Handle != s.Handle() {
		t.Errorf("%d of %d sessions, %v: %+v, want only the one that is open", len(open), total, err, open)
	}
}

// Ending everywhere ends every session of this person, and of nobody else. A login after it
// is a new session.
func TestEndEverywhere(t *testing.T) {
	f := newRecorded(t)
	one, two := f.pod(), f.pod()
	var cookies []*http.Cookie
	for range maxListed + 20 {
		cookies = append(cookies, one.start(t, one.user()))
	}
	bobs := two.start(t, two.bob())
	elsewhere := two.m.Watch(t.Context(), two.mustLookup(t, cookies[7]))
	r, w := request(http.MethodPost, cookies[0]), httptest.NewRecorder()
	if err := one.m.EndEverywhere(w, r, one.mustLookup(t, cookies[0])); err != nil {
		t.Fatal(err)
	}
	if c := w.Result().Cookies(); len(c) != 1 || c[0].MaxAge >= 0 {
		t.Errorf("it set %v, want the cookie cleared", c)
	}
	fresh := two.start(t, two.user())
	const unasked = 3
	for _, p := range []pod{one, two, f.pod()} {
		for i, c := range cookies {
			if i == unasked && p.m == one.m {
				continue
			}
			wantSession(t, "a session that was ended", p, c, ErrNoSession)
		}
		wantSession(t, "another user", p, bobs, nil)
		wantSession(t, "a login afterwards", p, fresh, nil)
	}
	if live(t, elsewhere) {
		t.Error("a stream at another process went on")
	}
	// Where it was handled, they stay ended also if the store goes down now: those too that
	// nobody has asked about since.
	one.way.breakIt()
	wantSession(t, "once the store is down", one, cookies[unasked], ErrNoSession)
}

// The store does not always say which sessions it ended: here they had ended before, and after a
// lost answer it is the same. This process must not take one for open when the store goes down.
func TestEndEverywhereThatNamesNoSession(t *testing.T) {
	f := newRecorded(t)
	p, other := f.pod(), f.pod()
	cookie, phone, bobs := p.start(t, p.user()), p.start(t, p.user()), p.start(t, p.bob())
	s := p.mustLookup(t, cookie)
	for _, at := range []pod{other, p} {
		if err := at.m.EndEverywhere(httptest.NewRecorder(), request(http.MethodPost, cookie), s); err != nil {
			t.Fatal(err)
		}
	}
	p.way.breakIt()
	wantSession(t, "this session", p, cookie, ErrNoSession)
	wantSession(t, "another of theirs", p, phone, ErrUnavailable)
	wantSession(t, "somebody else's", p, bobs, nil)
}

// A lower timeout ends sessions that the store still has. They are in no list.
func TestSessionsUnderALowerTimeout(t *testing.T) {
	f := newRecorded(t)
	p := f.pod()
	p.start(t, p.user())
	f.advance(2 * time.Hour)
	p.m.absolute = time.Hour
	s := p.mustLookup(t, p.start(t, p.user()))
	open, total, err := p.m.Sessions(t.Context(), s)
	if err != nil || total != 1 || len(open) != 1 || open[0].Handle != s.Handle() {
		t.Errorf("%d of %d sessions, %v, want only the one that is open", len(open), total, err)
	}
}

// Requests that come together share what the store said, and each has a list of its own.
func TestListsAreNotShared(t *testing.T) {
	f := newRecorded(t)
	p := f.pod()
	s := p.mustLookup(t, p.start(t, p.user()))
	asked := f.asked("ZRANGE")
	p.way.hold()
	lists := make(chan []sessionstore.Open)
	ask := func() {
		go func() {
			open, _, err := p.m.Sessions(t.Context(), s)
			if err != nil {
				t.Error(err)
			}
			lists <- open
		}()
	}
	ask()
	eventually(t, "the first has asked", func() bool { return p.way.holds() == 1 })
	ask()
	ask()
	eventually(t, "they wait", func() bool { return waiting(t) == 3 })
	p.way.release()
	var all [][]sessionstore.Open
	for range 3 {
		open := <-lists
		if len(open) != 1 || open[0].Handle != s.Handle() {
			t.Fatalf("%+v", open)
		}
		open[0].Handle = "changed by its caller"
		all = append(all, open)
	}
	if n := asked(); n != 2 {
		t.Errorf("%d questions for %d lists, want 2", n, len(all))
	}
}

// A person has more sessions than a list names, and the older ones ask for one while every
// question waits. Their lists take the turn of no login, and name only what is still open by
// the time that they are complete.
func TestListsThatWaitKeepNoLoginOut(t *testing.T) {
	f := newRecorded(t)
	p, other := f.pod(), f.pod()
	var olds []Session
	var cookies []*http.Cookie
	for range sessionstore.Writes + 4 {
		cookies = append(cookies, p.start(t, p.user()))
		olds = append(olds, p.mustLookup(t, cookies[len(cookies)-1]))
	}
	f.advance(time.Minute)
	young := p.start(t, p.user())
	ended := p.mustLookup(t, young).Handle()
	for range maxListed - 1 {
		p.start(t, p.user())
	}
	rs := p.m.records
	for range cap(rs.asking) {
		rs.asking <- struct{}{}
	}
	type answer struct {
		s    Session
		open []sessionstore.Open
		err  error
	}
	lists := make(chan answer)
	// Each asks twice, and both complete the same list: the race detector sees it if one changes it.
	for _, s := range slices.Concat(olds, olds) {
		go func() {
			open, _, err := p.m.Sessions(t.Context(), s)
			lists <- answer{s, open, err}
		}()
	}
	eventually(t, "the lists wait for a question", func() bool {
		rs.mu.Lock()
		defer rs.mu.Unlock()
		n := 0
		for _, k := range rs.sessions {
			if k.question.next != nil {
				n++
			}
		}
		return n >= sessionstore.Writes
	})
	if err := p.m.Start(httptest.NewRecorder(), request(http.MethodGet), p.bob()); err != nil {
		t.Errorf("a login of somebody else: %v", err)
	}
	// Meanwhile one that they have read about ends here, and one that asks for a list elsewhere.
	if confirmed, _ := p.end(young); !confirmed {
		t.Error("the logout here is not confirmed")
	}
	if confirmed, _ := other.end(cookies[0]); !confirmed {
		t.Error("the logout elsewhere is not confirmed")
	}
	for range cap(rs.asking) {
		<-rs.asking
	}
	names := func(open []sessionstore.Open, handle string) bool {
		return slices.ContainsFunc(open, func(o sessionstore.Open) bool { return o.Handle == handle })
	}
	for range 2 * len(olds) {
		l := <-lists
		switch {
		case l.err != nil:
			t.Errorf("a list: %v", l.err)
		case len(l.open) == 0 || len(l.open) > maxListed:
			t.Errorf("a list of %d", len(l.open))
		case names(l.open, ended):
			t.Error("a list names a session that ended here")
		case names(l.open, l.s.Handle()) != (l.s.Handle() != olds[0].Handle()):
			t.Error("a list leaves out the session that asks for it, or names it after it ended")
		}
	}
}

// Only the answer got lost. So it may have happened, and trying again succeeds.
func TestEndEverywhereWhoseAnswerIsLost(t *testing.T) {
	f := newRecorded(t)
	p, other := f.running(), f.pod()
	cookie, phone := p.start(t, p.user()), p.start(t, p.user())
	s := p.mustLookup(t, cookie)
	// The answer to what ends the sessions, and everything after it.
	var once sync.Once
	f.server.Server().SetPreHook(func(_ *server.Peer, command string, _ ...string) bool {
		if command == "EXEC" {
			once.Do(p.way.hold)
		}
		return false
	})
	w := httptest.NewRecorder()
	if err := p.m.EndEverywhere(w, request(http.MethodPost, cookie), s); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("without an answer: %v, want ErrUnavailable", err)
	}
	if len(w.Result().Cookies()) != 0 {
		t.Error("the cookie is cleared, and nothing is confirmed")
	}
	wantSession(t, "it did happen", other, phone, ErrNoSession)
	f.server.Server().SetPreHook(nil)
	p.way.release()
	if err := p.m.EndEverywhere(w, request(http.MethodPost, cookie), s); err != nil {
		t.Errorf("trying again: %v", err)
	}
	wantSession(t, "a session of theirs", p, phone, ErrNoSession)
}

// A logout needs the proof any mutation needs, and the store is not asked for it. Only a
// session that has ended needs no token, since its page cannot get one any more; and nothing
// takes away that it has to come from krm-foyer's own origin.
func TestCheckEnd(t *testing.T) {
	f := newRecorded(t)
	p := f.pod()
	cookie := p.start(t, p.user())
	s := p.mustLookup(t, cookie)
	with := func(change func(http.Header)) *http.Request {
		r := request(http.MethodPost, cookie)
		r.Header.Set("Origin", origin)
		r.Header.Set(CSRFHeader, s.CSRFToken)
		change(r.Header)
		return r
	}
	genuine := with(func(http.Header) {})
	noProof := with(func(h http.Header) { h.Del(CSRFHeader) })
	elsewhere := with(func(h http.Header) { h.Set("Origin", "https://evil.example.test") })
	check := func(when string, r *http.Request, want error) {
		t.Helper()
		if err := p.m.CheckEnd(r); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", when, err, want)
		}
	}
	check("with the proof", genuine, nil)
	check("without the proof", noProof, ErrNoCSRFProof)
	check("from another site", elsewhere, ErrCrossOrigin)
	none := request(http.MethodPost)
	none.Header.Set("Origin", origin)
	check("without a session", none, nil)
	none.Header.Set("Origin", "https://evil.example.test")
	check("without a session, from another site", none, ErrCrossOrigin)
	p.way.breakIt()
	check("with the proof, store down", genuine, nil)
	check("without the proof, store down", noProof, ErrNoCSRFProof)
	p = f.pod()
	p.end(cookie)
	check("without the proof, already ended", noProof, nil)
	check("from another site, already ended", elsewhere, ErrCrossOrigin)
}

// What a process remembers goes when the sessions it is about expire.
func TestRecordsForgetExpiredSessions(t *testing.T) {
	f := newRecorded(t)
	p := f.pod()
	for range 50 {
		p.end(p.start(t, p.user()))
	}
	if n := len(p.m.records.sessions); n != 50 {
		t.Fatalf("it remembers %d sessions, want 50", n)
	}
	f.advance(maxAge)
	p.start(t, p.user())
	if n := len(p.m.records.sessions); n != 1 {
		t.Errorf("it still remembers %d sessions, want the one that is open", n)
	}
}

// Without a store nothing of this is there, and a logout says that it reaches no copies.
func TestWithoutAStore(t *testing.T) {
	h := newHarness(t)
	c := h.start(t, h.user())
	s := h.mustLookup(t, c)
	if h.m.Recorded() || !h.m.Ready() {
		t.Error("a process without a store waits for one")
	}
	h.m.Run(t.Context())
	h.m.Finish(t.Context())
	if _, _, err := h.m.Sessions(t.Context(), s); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Sessions: %v", err)
	}
	if err := h.m.EndEverywhere(httptest.NewRecorder(), request(http.MethodPost, c), s); !errors.Is(err, ErrUnavailable) {
		t.Errorf("EndEverywhere: %v", err)
	}
	if h.m.End(httptest.NewRecorder(), request(http.MethodPost, c)) {
		t.Error("End says that the session has ended everywhere")
	}
}
