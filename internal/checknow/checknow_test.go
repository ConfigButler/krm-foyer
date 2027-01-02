package checknow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/kubeapi"
	"github.com/ConfigButler/krm-foyer/internal/session"
)

// checks remembers what was to be checked.
type checks struct {
	mu  sync.Mutex
	did []string
}

func (c *checks) CheckNow(cluster, user string) { c.add(fmt.Sprintf("%q at %q", user, cluster)) }
func (c *checks) CheckAll()                     { c.add("everything") }

func (c *checks) add(what string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.did = append(c.did, what)
}

// take returns what was to be checked since the last time.
func (c *checks) take() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	did := c.did
	c.did = nil
	return did
}

// valkey passes messages on between the pods of a test, as a Valkey does. What fails is what
// Publish returns, and with slow a message takes that long.
type valkey struct {
	mu        sync.Mutex
	ears      map[string]map[int]func([]byte)
	next      int
	published [][]byte
	fails     error
	slow      time.Duration
	lost      map[int]context.CancelCauseFunc
}

func newValkey() *valkey {
	return &valkey{ears: map[string]map[int]func([]byte){}, lost: map[int]context.CancelCauseFunc{}}
}

type channel struct {
	*valkey
	name string
}

func (c channel) Name() string { return c.name }

func (c channel) Publish(ctx context.Context, m []byte) error {
	c.mu.Lock()
	slow, fails := c.slow, c.fails
	c.mu.Unlock()
	select {
	case <-time.After(slow):
	case <-ctx.Done():
		return ctx.Err()
	}
	if fails != nil {
		return fails
	}
	c.say(c.name, m)
	return nil
}

// say has everybody hear m who listens to the channel name.
func (v *valkey) say(name string, m []byte) {
	v.mu.Lock()
	v.published = append(v.published, m)
	var ears []func([]byte)
	for _, e := range v.ears[name] {
		ears = append(ears, e)
	}
	v.mu.Unlock()
	for _, e := range ears {
		e(m)
	}
}

func (c channel) Listen(ctx context.Context, listening func(), heard func([]byte)) error {
	c.mu.Lock()
	if c.fails != nil {
		defer c.mu.Unlock()
		return c.fails
	}
	ctx, lose := context.WithCancelCause(ctx)
	id := c.next
	c.next++
	if c.ears[c.name] == nil {
		c.ears[c.name] = map[int]func([]byte){}
	}
	c.ears[c.name][id], c.lost[id] = heard, lose
	c.mu.Unlock()
	listening()
	<-ctx.Done()
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.ears[c.name], id)
	return context.Cause(ctx)
}

// set changes how it behaves, and a failing one loses everybody who listens.
func (v *valkey) set(fails error, slow time.Duration) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.fails, v.slow = fails, slow
	for id, lose := range v.lost {
		if fails != nil {
			lose(fails)
			delete(v.lost, id)
		}
	}
}

func keys(t *testing.T, text string) *session.Keys {
	t.Helper()
	ks, err := session.ParseKeys([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return ks
}

const (
	ourKey   = "c2Vzc2lvbi1rZXktZm9yLWtybS1mb3llci10ZXN0cyE="
	otherKey = "YW5vdGhlci1rZXktZm9yLWtybS1mb3llci10ZXN0cyE="
)

// pod is one krm-foyer.
type pod struct {
	*Service
	*checks
	logs *bytes.Buffer
}

func newPod(t *testing.T, server string, change ...func(*Config)) pod {
	t.Helper()
	api, err := kubeapi.New(kubeapi.Config{Server: server})
	if err != nil {
		t.Fatal(err)
	}
	p := pod{checks: &checks{}, logs: &bytes.Buffer{}}
	cfg := Config{API: api, Checks: p.checks, Logger: slog.New(slog.NewTextHandler(p.logs, nil)), Sealer: keys(t, ourKey).For(session.RecheckMessage)}
	for _, c := range change {
		c(&cfg)
	}
	if p.Service, err = New(cfg); err != nil {
		t.Fatal(err)
	}
	return p
}

func (v *valkey) as(name string) func(*Config) {
	return func(c *Config) { c.Channel = channel{v, name} }
}

const (
	one     = "https://api.test"
	several = "https://api.test/clusters/{cluster}"
)

func (p pod) call(t *testing.T, method, path, body string) (int, string) {
	t.Helper()
	w := httptest.NewRecorder()
	p.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body)))
	return w.Code, strings.TrimSpace(w.Body.String())
}

// What a call says is what is checked, and what cannot be understood checks nothing and says so.
func TestWhatACallSays(t *testing.T) {
	const checking = `{"thisPod":"checking","otherPods":"none"}`
	for _, tc := range []struct {
		server, body string
		code         int
		want         string
	}{
		{one, `{"user": "alice"}`, 200, `"alice" at ""`},
		{one, `{}`, 200, `"" at ""`},
		{one, `{"user": "oidc:Jos\u00e9 <a@b> \"x\""}`, 200, `"oidc:José <a@b> \"x\"" at ""`},
		{several, `{"user": "alice", "cluster": "team-a"}`, 200, `"alice" at "team-a"`},
		{several, `{"cluster": "team-a"}`, 200, `"" at "team-a"`},

		{one, `{"user": "alice", "cluster": "team-a"}`, 400, ""},
		{several, `{"user": "alice"}`, 400, ""},
		{several, `{}`, 400, ""},
		{several, `{"cluster": "../team-a"}`, 404, ""},
		{several, `{"cluster": "Team-A"}`, 404, ""},
		// Somebody who lost the name does not mean everybody.
		{one, `{"user": ""}`, 400, ""},
		{one, `{"user": null}`, 400, ""},
		{several, `{"user": "alice", "cluster": null}`, 400, ""},
		{one, `{"users": "alice"}`, 400, ""},
		{one, `{"User": "alice"}`, 400, ""},
		{one, `{"user": ["alice"]}`, 400, ""},
		{one, `{"user": "alice"} {}`, 400, ""},
		{one, `["alice"]`, 400, ""},
		{one, `null`, 400, ""},
		{one, `alice`, 400, ""},
		{one, ``, 400, ""},
		{one, "{\"user\": \"al\xffice\"}", 400, ""},
		// JSON that Go reads as another name than it says, or as one of two.
		{one, `{"user": "\ud800alice"}`, 400, ""},
		{several, `{"user": "alice", "cluster": "team-a\udfff"}`, 400, ""},
		{one, `{"user": "alice", "user": "bob"}`, 400, ""},
		{one, `{"user": "alice", "\u0075ser": "alice"}`, 400, ""},
		{several, `{"cluster": "team-a", "user": "alice", "cluster": "team-b"}`, 400, ""},
		{one, `{"user": "alice"`, 400, ""},
		{one, `{"user": {"user": "alice"}}`, 400, ""},
		{one, `{"user": "` + strings.Repeat("a", 1025) + `"}`, 400, ""},
		{one, `{"user": "alice"` + strings.Repeat(" ", 9<<10) + `}`, 400, ""},
	} {
		p := newPod(t, tc.server)
		code, said := p.call(t, http.MethodPost, Path, tc.body)
		did := strings.Join(p.take(), ", ")
		if code != tc.code || did != tc.want || (code == 200) != (said == checking) {
			t.Errorf("%.60s: %d %s, and checks %s; want %d and %s", tc.body, code, said, did, tc.code, tc.want)
		}
		if code != 200 && !strings.HasPrefix(said, `{"error":"`) {
			t.Errorf("%.60s: %s does not say why", tc.body, said)
		}
	}
	p := newPod(t, one)
	for _, tc := range []struct {
		method, path string
		code         int
	}{{http.MethodGet, Path, 405}, {http.MethodPut, Path, 405}, {http.MethodPost, "/", 404}, {http.MethodPost, Path + "/", 404}, {http.MethodPost, "/recheck", 404}} {
		if code, _ := p.call(t, tc.method, tc.path, `{"user": "alice"}`); code != tc.code {
			t.Errorf("%s %s = %d, want %d", tc.method, tc.path, code, tc.code)
		}
	}
	if did := p.take(); len(did) != 0 {
		t.Errorf("they check %q", did)
	}
}

// A caller that sends half a call and no more does not hold its connection for long.
func TestACallThatDoesNotComeIn(t *testing.T) {
	p := newPod(t, one)
	s := httptest.NewServer(p.Service)
	defer s.Close()
	c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", s.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if _, err := io.WriteString(c, "POST /check HTTP/1.1\r\nHost: foyer\r\nContent-Length: 17\r\n\r\n{\"user\""); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(answerWithin + 2*time.Second))
	if said, err := io.ReadAll(c); err != nil || !strings.HasPrefix(string(said), "HTTP/1.1 400 ") {
		t.Errorf("after %v: %q, %v", answerWithin, said, err)
	}
	if did := p.take(); len(did) != 0 {
		t.Errorf("it checks %q", did)
	}
}

// pods runs two pods of one deployment until the test ends.
func pods(t *testing.T, v *valkey) (here, there pod) {
	t.Helper()
	here, there = newPod(t, several, v.as("foyer:recheck")), newPod(t, several, v.as("foyer:recheck"))
	ctx, cancel := context.WithCancel(t.Context())
	for _, p := range []pod{here, there} {
		go p.Run(ctx)
		synctest.Wait()
		if did := p.take(); !slices.Equal(did, []string{"everything"}) {
			t.Errorf("a pod that begins to listen checks %q, want everything", did)
		}
	}
	t.Cleanup(func() { cancel(); synctest.Wait() })
	return here, there
}

const alice = `{"user": "alice", "cluster": "team-a"}`

// The pod that is called tells the others, and each checks once. Nobody else can read whom it is
// about.
func TestEveryPodHears(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := newValkey()
		here, there := pods(t, v)
		if code, said := here.call(t, http.MethodPost, Path, alice); code != 200 || said != `{"thisPod":"checking","otherPods":"told"}` {
			t.Errorf("%d %s", code, said)
		}
		for name, p := range map[string]pod{"the pod that was called": here, "the other pod": there} {
			if did := p.take(); !slices.Equal(did, []string{`"alice" at "team-a"`}) {
				t.Errorf("%s checks %q", name, did)
			}
		}
		if m := v.published[0]; bytes.Contains(m, []byte("alice")) || bytes.Contains(m, []byte("team-a")) {
			t.Errorf("the message can be read: %q", m)
		}
		there.call(t, http.MethodPost, Path, `{"cluster": "team-b"}`)
		if did := here.take(); !slices.Equal(did, []string{`"" at "team-b"`}) {
			t.Errorf("the other way round: %q", did)
		}
	})
}

// Whoever can write to the Valkey has nothing checked with it: nothing they made up, nothing that
// was said before, nothing from another deployment, and nothing of another kind.
func TestMessagesThatNoPodSent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := newValkey()
		here, there := pods(t, v)
		here.call(t, http.MethodPost, Path, alice)
		heard := v.published[0]
		here.take()
		there.take()
		ours, theirs := keys(t, ourKey), keys(t, otherKey)
		made := func(s *session.Sealer, context string, change func(*message)) []byte {
			m := message{From: "a pod", Number: 1, At: time.Now().Unix(), Check: []target{{"team-a", "alice"}}}
			change(&m)
			plain, _ := json.Marshal(m)
			return s.Seal(plain, context)
		}
		same := func(*message) {}
		flipped := slices.Clone(heard)
		flipped[len(flipped)-1] ^= 1
		plain, _ := json.Marshal(message{From: "a pod", Number: 1, At: time.Now().Unix(), Check: []target{{"team-a", "alice"}}})
		good := made(ours.For(session.RecheckMessage), "foyer:recheck", same)
		for name, m := range map[string][]byte{
			"nothing": nil, "text": []byte("check alice"), "one that is not sealed": plain,
			"the one that was heard":      heard,
			"one that was changed":        flipped,
			"one with other keys":         made(theirs.For(session.RecheckMessage), "foyer:recheck", same),
			"one of another prefix":       made(ours.For(session.RecheckMessage), "other:recheck", same),
			"a record of a session":       made(ours.For(session.SessionRecord), "foyer:recheck", same),
			"one that is two minutes old": made(ours.For(session.RecheckMessage), "foyer:recheck", func(m *message) { m.At -= 120 }),
			"one from the future":         made(ours.For(session.RecheckMessage), "foyer:recheck", func(m *message) { m.At += 120 }),
			"one of nobody":               made(ours.For(session.RecheckMessage), "foyer:recheck", func(m *message) { m.From = "" }),
			"one without a number":        made(ours.For(session.RecheckMessage), "foyer:recheck", func(m *message) { m.Number = 0 }),
			"no message, and sealed":      ours.For(session.RecheckMessage).Seal([]byte("{"), "foyer:recheck"),
		} {
			v.say("foyer:recheck", m)
			if did := slices.Concat(here.take(), there.take()); len(did) != 0 {
				t.Errorf("%s: a pod checks %q", name, did)
			}
		}
		// The clock of the pod that sent this one is ahead, so it can be taken for new for longer.
		ahead := made(ours.For(session.RecheckMessage), "foyer:recheck", func(m *message) { m.From = "a pod ahead"; m.At += 50 })
		v.say("foyer:recheck", ahead)
		if did := there.take(); len(did) != 1 {
			t.Errorf("one from a clock that is ahead has %q checked", did)
		}
		v.say("foyer:recheck", good) // so it was for the reasons above
		if did := there.take(); len(did) != 1 {
			t.Errorf("a good one has %q checked", did)
		}
		// Again, as long as it could still be taken for a new one, and after that.
		for range 200 {
			v.say("foyer:recheck", good)
			v.say("foyer:recheck", ahead)
			v.say("foyer:recheck", heard)
			time.Sleep(time.Second)
			if here.call(t, http.MethodPost, Path, `{"cluster": "team-b"}`); slices.ContainsFunc(there.take(), func(did string) bool { return strings.Contains(did, "alice") }) {
				t.Fatal("a message is taken twice")
			}
		}
		if n := len(there.relay.heard); n != 1 {
			t.Errorf("it remembers %d pods, want the one that it still hears", n)
		}
		if logs := there.logs.String(); strings.Contains(logs, "alice") || !strings.Contains(logs, "refused") || strings.Count(logs, "\n") > 5 {
			t.Errorf("the log:\n%s", logs)
		}
	})
}

// A crowd of calls is a few messages, every call among them, and each caller hears when its own
// was told.
func TestACrowdOfCallsIsFewMessages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := newValkey()
		here, there := pods(t, v)
		v.set(nil, 100*time.Millisecond)
		const calls = 200
		var wg sync.WaitGroup
		// One is under way when the crowd comes, so that all of it goes together in the next round.
		wg.Go(func() { here.call(t, http.MethodPost, Path, `{"cluster": "team-b"}`) })
		synctest.Wait()
		for i := range calls {
			wg.Go(func() {
				body := fmt.Sprintf(`{"user": "%s %d", "cluster": "team-a"}`, strings.Repeat("<", 1000), i%100)
				if code, said := here.call(t, http.MethodPost, Path, body); code != 200 {
					t.Errorf("%d %s", code, said)
				}
			})
		}
		wg.Wait()
		did := there.take()
		slices.Sort(did)
		if got := len(slices.Compact(did)); got != 1+100 {
			t.Errorf("the other pod heard of %d, want the first one and all 100 people", got)
		}
		if n, want := len(v.published), 1+(100+perMessage-1)/perMessage; n != want {
			t.Errorf("a call, and then %d about 100 people, are %d messages, want %d", calls, n, want)
		}
		for _, m := range v.published {
			if len(m) > 256<<10 { // as much as sessionstore.Channel takes
				t.Errorf("a message of %d KiB", len(m)>>10)
			}
		}
	})
}

// When the Valkey does not take it, this pod has done its part, and the caller hears that the
// others may not know. It waits no longer than answerWithin, however many others call.
func TestTheOthersAreNotReached(t *testing.T) {
	for name, how := range map[string]struct {
		fails error
		slow  time.Duration
	}{"down": {errors.New("refused"), 0}, "silent": {nil, time.Hour}} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				v := newValkey()
				here, there := pods(t, v)
				v.set(how.fails, how.slow)
				var wg sync.WaitGroup
				for i := range 20 {
					time.Sleep(50 * time.Millisecond)
					wg.Go(func() {
						start := time.Now()
						code, said := here.call(t, http.MethodPost, Path, fmt.Sprintf(`{"user": "user %d", "cluster": "team-a"}`, i))
						if code != 503 || said != `{"thisPod":"checking","otherPods":"not told"}` {
							t.Errorf("%d %s", code, said)
						}
						if took := time.Since(start); took > answerWithin {
							t.Errorf("it took %v", took)
						}
					})
				}
				// How long the Valkey takes is nothing to the pod itself.
				if synctest.Wait(); len(here.did) != 20 {
					t.Errorf("the pod that was called checks %q before it hears of the others", here.did)
				}
				wg.Wait()
				if did := here.take(); len(did) != 20 {
					t.Errorf("the pod that was called checks %q", did)
				}
				if did := there.take(); len(did) != 0 {
					t.Errorf("the other one checks %q", did)
				}
				if n := len(v.published); n != 0 {
					t.Errorf("%d messages", n)
				}
			})
		})
	}
}

// A pod that did not listen for a while checks everything as soon as it does again, and says in
// the log when it stops and when it begins: once, however often it tries.
func TestAPodThatDidNotHear(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := newValkey()
		here, there := pods(t, v)
		v.set(errors.New("refused"), 0)
		time.Sleep(time.Minute)
		here.call(t, http.MethodPost, Path, alice)
		here.take()
		if did := there.take(); len(did) != 0 {
			t.Errorf("while it does not hear, it checks %q", did)
		}
		v.set(nil, 0)
		time.Sleep(againAfter)
		synctest.Wait()
		if did := there.take(); !slices.Equal(did, []string{"everything"}) {
			t.Errorf("when it hears again, it checks %q", did)
		}
		logs := there.logs.String()
		if strings.Count(logs, "does not hear") != 1 || strings.Count(logs, "hears of calls to other pods again") != 1 {
			t.Errorf("the log:\n%s", logs)
		}
	})
}

// It is not built without what it needs.
func TestNewRefuses(t *testing.T) {
	api, err := kubeapi.New(kubeapi.Config{Server: one})
	if err != nil {
		t.Fatal(err)
	}
	for name, cfg := range map[string]Config{
		"no API":    {Checks: &checks{}},
		"no checks": {API: api},
		"no sealer": {API: api, Checks: &checks{}, Channel: channel{newValkey(), "x"}},
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
