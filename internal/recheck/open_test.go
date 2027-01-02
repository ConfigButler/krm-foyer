package recheck

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/gate"
	"github.com/ConfigButler/krm-foyer/internal/kubeapi"
	"github.com/ConfigButler/krm-foyer/internal/recheck/rechecktest"
)

// names is a WhoIs: a token is the name of its user, as the cluster writes it.
func names(_ context.Context, cluster kubeapi.Cluster, cred gate.Credential) (string, error) {
	if cred.Token == "nobody-knows" {
		return "", errors.New("no answer")
	}
	return cluster.Name + ":" + cred.Token, nil
}

// calling is a Checker that takes calls, and whose answers only say when they were woken.
func calling(t *testing.T, whoIs WhoIs) *Checker {
	t.Helper()
	c, err := New(Config{Interval: time.Hour, DecisionTTL: time.Hour, WhoIs: whoIs})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// woken is when one open answer was asked about, since the start.
type woken struct {
	*Open
	start time.Time
	mu    sync.Mutex
	at    []time.Duration
}

func (w *woken) times() []time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.at)
}

func open(c *Checker, cluster, token string) *woken {
	w := &woken{start: time.Now()}
	w.Open = c.Opened(kubeapi.Cluster{Name: cluster}, gate.Credential{Token: token, User: token + "@example.test"}, OpenOptions{Wake: func(time.Time) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.at = append(w.at, time.Since(w.start))
	}})
	return w
}

// A call is about whom it names, as Kubernetes calls them there, and about whoever nobody knows
// the name of. Never about somebody else, however much the names are alike, nor another cluster.
func TestWhomACallIsAbout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := calling(t, names)
		who := map[string]*woken{
			"alice": open(c, "a", "alice"), "alice in another tab": open(c, "a", "alice"), "bob": open(c, "a", "bob"),
			"Alice": open(c, "a", "Alice"), "alice2": open(c, "a", "alice2"), "alice elsewhere": open(c, "b", "alice"),
			"no name": open(c, "a", "nobody-knows"),
		}
		defer func() {
			for _, w := range who {
				w.Close()
			}
			time.Sleep(time.Minute)
			if len(c.calls.open)+len(c.calls.queue) != 0 || c.calls.running {
				t.Errorf("after they all closed there is something left: %+v", &c.calls)
			}
		}()
		time.Sleep(time.Minute)
		for _, tc := range []struct {
			cluster, user string
			all           bool
			want          []string
		}{
			{"a", "a:alice", false, []string{"alice", "alice in another tab", "no name"}},
			{"a", "", false, []string{"Alice", "alice", "alice in another tab", "alice2", "bob", "no name"}},
			{"b", "b:alice", false, []string{"alice elsewhere"}},
			// What krm-foyer itself calls them is not their name.
			{"a", "alice@example.test", false, []string{"no name"}},
			{"a", "alice", false, []string{"no name"}},
			{"a", "a:alice ", false, []string{"no name"}},
			{"", "a:alice", false, nil},
			{"c", "", false, nil},
			{"", "", false, nil},
			{"", "", true, []string{"Alice", "alice", "alice elsewhere", "alice in another tab", "alice2", "bob", "no name"}},
		} {
			before := map[string]int{}
			for name, w := range who {
				before[name] = len(w.times())
			}
			if tc.all {
				c.CheckAll()
			} else {
				c.CheckNow(tc.cluster, tc.user)
			}
			time.Sleep(time.Minute)
			var got []string
			for name, w := range who {
				if n := len(w.times()) - before[name]; n == checksPerCall {
					got = append(got, name)
				} else if n != 0 {
					t.Errorf("%q at %q: %s was asked about %d times", tc.user, tc.cluster, name, n)
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("a call about %q at %q is about %q, want %q", tc.user, tc.cluster, got, tc.want)
			}
		}
	})
}

// An answer that has only just been opened has no name yet, and every call about its cluster is
// about it: also one that comes while the API server still says whose it is.
func TestACallAboutWhatWasJustOpened(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		asked := 0
		c := calling(t, func(ctx context.Context, cluster kubeapi.Cluster, cred gate.Credential) (string, error) {
			asked++
			time.Sleep(3 * time.Second)
			return names(ctx, cluster, cred)
		})
		short := open(c, "", "alice")
		short.Close()
		for i, after := range []time.Duration{0, learnAfter + time.Second, time.Minute} {
			w := open(c, "", "alice")
			time.Sleep(after)
			c.CheckNow("", "somebody else")
			time.Sleep(5 * time.Second)
			if got := len(w.times()) > 0; got != (i < 2) {
				t.Errorf("a call about somebody else, %v after it was opened: asked about it: %v", after, got)
			}
			w.Close()
		}
		if asked != 3 {
			t.Errorf("the API server was asked %d times whose it is, want once for each that stayed open", asked)
		}
	})
}

// The check is at once, and there is another one a second later, for an API server that hears of
// the change later than the caller. Whoever calls again and again gets no more than one a second,
// and still one after the last call.
func TestHowOftenCallsHaveSomethingChecked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := calling(t, names)
		w := open(c, "", "alice")
		defer w.Close()
		c.CheckNow("", ":alice")
		time.Sleep(time.Minute)
		if got := w.times(); len(got) != 2 || got[0] > round || got[1] < pause || got[1] > pause+2*round {
			t.Errorf("after one call: checked at %v", got)
		}

		w = open(c, "", "alice")
		defer w.Close()
		var last time.Duration
		for start := time.Now(); last < 5*time.Second; last = time.Since(start) {
			c.CheckNow("", ":alice")
			time.Sleep(time.Millisecond)
		}
		time.Sleep(time.Minute)
		got := w.times()
		if len(got) > 8 {
			t.Errorf("calls for 5 seconds had it checked %d times: %v", len(got), got)
		}
		for i := 1; i < len(got); i++ {
			if got[i]-got[i-1] < pause {
				t.Errorf("checked at %v: less than %v apart", got, pause)
			}
		}
		if end := got[len(got)-1]; end < last || end > last+2*pause+2*round {
			t.Errorf("the last call was at %v, and the last check at %v", last, end)
		}
	})
}

// A call about everybody is spread, so that the API server gets no flood, and a call about one
// person does not wait for that.
func TestACrowdIsSpread(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := calling(t, names)
		crowd := make([]*woken, 3*PerSecond)
		for i := range crowd {
			crowd[i] = open(c, "", fmt.Sprint("one of them ", i))
			defer crowd[i].Close()
		}
		alice := open(c, "", "alice")
		defer alice.Close()
		time.Sleep(time.Minute)
		start := time.Minute
		c.CheckNow("", "")
		time.Sleep(500 * time.Millisecond)
		c.CheckNow("", ":alice")
		time.Sleep(time.Minute)

		perRoundOf := map[time.Duration]int{}
		var firsts, all int
		for _, w := range crowd {
			got := w.times()
			if len(got) != checksPerCall {
				t.Fatalf("one was checked %d times", len(got))
			}
			if got[0] <= start+3*time.Second+round {
				firsts++
			}
			for _, at := range got {
				perRoundOf[at]++
				all++
			}
		}
		for at, n := range perRoundOf {
			if n > perRound {
				t.Errorf("%d checks at once, %v after the call", n, at-start)
			}
		}
		if firsts != len(crowd) {
			t.Errorf("%d of %d had their first check in 3 seconds", firsts, len(crowd))
		}
		got := alice.times()
		if at := got[0] - start; at > 500*time.Millisecond+2*round {
			t.Errorf("the one who was named is checked first at %v", at)
		}
		if at := got[1] - start; at > 1500*time.Millisecond+4*round {
			t.Errorf("the one who was named is checked again at %v", at)
		}
	})
}

// Nobody waits for their first check until others have had their second.
func TestTheFirstCheckGoesBeforeAnySecond(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := calling(t, names)
		var early, late []*woken
		for i := range 2 * PerSecond {
			early = append(early, open(c, "a", fmt.Sprint("one of them ", i)))
			defer early[i].Close()
		}
		for i := range PerSecond / 2 {
			late = append(late, open(c, "b", fmt.Sprint("another ", i)))
			defer late[i].Close()
		}
		time.Sleep(time.Minute)
		c.CheckNow("a", "")
		time.Sleep(2500 * time.Millisecond) // every one of them had the first, and some the second
		called := time.Since(early[0].start)
		c.CheckNow("b", "")
		time.Sleep(time.Minute)
		for _, w := range late {
			if at := w.times()[0] - called; at > 500*time.Millisecond+2*round {
				t.Fatalf("checked first %v after the call, behind the second checks of others", at)
			}
		}
	})
}

// An answer that has ended is not asked about any more.
func TestACheckThatIsNoLongerNeeded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := calling(t, names)
		w := open(c, "", "alice")
		c.CheckNow("", "")
		time.Sleep(pause / 2)
		w.Close()
		time.Sleep(time.Minute)
		if got := w.times(); len(got) != 1 {
			t.Errorf("checked at %v, and it ended after %v", got, pause/2)
		}
	})
}

// With nothing to take calls, a call does nothing and nobody is asked who anybody is.
func TestWithoutCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := calling(t, nil)
		w := open(c, "", "alice")
		c.CheckNow("", "")
		c.CheckAll()
		time.Sleep(time.Minute)
		if len(w.times()) != 0 || len(c.calls.open) != 0 {
			t.Error("a call was taken")
		}
		w.Close()
		var none *Checker
		none.Opened(kubeapi.Cluster{}, gate.Credential{}, OpenOptions{}).Close()
	})
}

// An answer from before the call does not stand in after it: not one that is there, nor one that
// is still being waited for. Whoever the call is not about goes on with theirs.
func TestACallForgetsWhatWasAnswered(t *testing.T) {
	f := newFixture(t)
	f.whoIs = func(_ context.Context, _ kubeapi.Cluster, cred gate.Credential) (string, error) {
		return cred.Token, nil
	}
	opened := func(token string) *Open {
		o := f.Opened(f.server, gate.Credential{Token: token}, OpenOptions{Wake: func(time.Time) {}})
		o.user = token
		t.Cleanup(o.Close)
		return o
	}
	alice, bob := opened(aliceToken), opened(bobToken)
	ask := func(o *Open, want error, reviews int) {
		t.Helper()
		before := len(f.Asked())
		if err := o.Ask(t.Context(), Question{Verbs: []string{"list"}, Attributes: pods().Attributes}); !errors.Is(err, want) {
			t.Errorf("%v, want %v", err, want)
		}
		if n := len(f.Asked()) - before; n != reviews {
			t.Errorf("%d reviews, want %d", n, reviews)
		}
	}
	ask(alice, nil, 1)
	ask(bob, nil, 1)
	ask(alice, nil, 0)
	f.Allow(func(rechecktest.Review) bool { return false })
	f.clock.advance(time.Millisecond)
	f.CheckNow("", aliceToken)
	f.clock.advance(time.Millisecond)
	ask(bob, nil, 0)
	ask(alice, ErrDenied, 1)
	ask(opened(aliceToken), ErrDenied, 0) // the answer from after the call serves the next

	// One that is being waited for: it said yes, and comes late.
	f.Allow(func(rechecktest.Review) bool { return true })
	f.clock.advance(DefaultDecisionTTL)
	arrived, release := make(chan struct{}), make(chan struct{})
	f.Instead(func(w http.ResponseWriter, _ *http.Request) {
		close(arrived)
		<-release
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"kind":"SelfSubjectAccessReview","apiVersion":"authorization.k8s.io/v1","spec":{},"status":{"allowed":true}}`))
	})
	early := make(chan error, 1)
	go func() {
		early <- alice.Ask(t.Context(), Question{Verbs: []string{"list"}, Attributes: pods().Attributes})
	}()
	<-arrived
	f.Instead(nil)
	f.Allow(func(rechecktest.Review) bool { return false })
	f.clock.advance(time.Millisecond)
	f.CheckNow("", aliceToken)
	f.clock.advance(time.Millisecond)
	ask(alice, ErrDenied, 1)
	close(release)
	if err := <-early; err != nil {
		t.Errorf("who asked before the call got %v", err)
	}
	ask(alice, ErrDenied, 0) // and the late yes did not replace it

	// Nobody can say which was first of an answer and a call at the same instant.
	f.clock.advance(DefaultDecisionTTL)
	ask(bob, ErrDenied, 1)
	f.CheckNow("", bobToken)
	ask(bob, ErrDenied, 1)
}

// The second check asks anew too, or it would only hear the first one's answer again.
func TestTheSecondCheckAsksAgain(t *testing.T) {
	f := newFixture(t)
	f.now = time.Now
	f.answers.now = time.Now
	f.whoIs = func(context.Context, kubeapi.Cluster, gate.Credential) (string, error) { return "alice", nil }
	errs := make(chan error, 10)
	opened := make([]*Open, 2) // two tabs with one question
	for i := range opened {
		opened[i] = f.Opened(f.server, gate.Credential{Token: aliceToken}, OpenOptions{Wake: func(time.Time) {
			go func() {
				errs <- opened[i].Ask(t.Context(), Question{Verbs: []string{"list"}, Attributes: pods().Attributes})
			}()
		}})
		defer opened[i].Close()
	}
	f.CheckNow("", "alice")
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	// The API server hears of the change only now.
	f.Allow(func(rechecktest.Review) bool { return false })
	for range 2 {
		if err := <-errs; !errors.Is(err, ErrDenied) {
			t.Errorf("the second check: %v, want %v", err, ErrDenied)
		}
	}
	if n := len(f.Asked()); n != 2 {
		t.Errorf("%d reviews, want one for each of the two checks, whoever shares them", n)
	}
	if logs := f.logs.String(); strings.Contains(logs, aliceToken) {
		t.Errorf("the log has the token:\n%s", logs)
	}
}
