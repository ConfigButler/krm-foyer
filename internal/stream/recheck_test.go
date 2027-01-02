package stream

import (
	"context"
	"crypto/x509"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ConfigButler/krm-stream/gateway"

	"github.com/ConfigButler/krm-foyer/internal/gate"
	"github.com/ConfigButler/krm-foyer/internal/metrics"
	"github.com/ConfigButler/krm-foyer/internal/recheck"
	"github.com/ConfigButler/krm-foyer/internal/recheck/rechecktest"
)

// recheckEvery is the recheck interval of these tests.
const recheckEvery = 50 * time.Millisecond

// checker asks api again every so often, and reuses an answer for half of that.
func checker(t *testing.T, api *apiServer, every time.Duration, m *metrics.Metrics) *recheck.Checker {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AddCert(api.Certificate())
	c, err := recheck.New(recheck.Config{RootCAs: roots, Interval: every, DecisionTTL: every / 2, Metrics: m})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// recheckedFoyer serves per-user streams that are rechecked every so often, from an API
// server that answers reviews with the returned Reviews and watches with watch.
func recheckedFoyer(t *testing.T, creds gate.Credentials, every time.Duration, watch http.HandlerFunc) (foyer, *apiServer, *rechecktest.Reviews) {
	t.Helper()
	reviews := &rechecktest.Reviews{}
	api := newAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !reviews.Serve(w, r) {
			watch(w, r)
		}
	})
	f := newFoyer(t, api, creds, func(c *Config, _ *gate.Config) { c.Recheck = checker(t, api, every, nil) })
	return f, api, reviews
}

func askedAtLeast(t *testing.T, reviews *rechecktest.Reviews, n int) {
	t.Helper()
	for deadline := time.Now().Add(within); len(reviews.Asked()) < n; time.Sleep(recheckEvery / 4) {
		if time.Now().After(deadline) {
			t.Fatalf("%d reviews were sent, want %d", len(reviews.Asked()), n)
		}
	}
}

// A user's own stream ends with a terminal FORBIDDEN once they may no longer list or
// watch what it shows, and nobody else's does. The API server is asked with each user's
// own token, about the scope of their stream.
func TestAPerUserStreamEndsWithItsAccess(t *testing.T) {
	f, _, reviews := recheckedFoyer(t, byHeader{}, recheckEvery, snapshot)
	leaving := f.open(t.Context(), t, notes+"&labelSelector=app%3Dweb", as(userToken))
	staying := f.open(t.Context(), t, notes+"&labelSelector=app%3Dweb", as(otherToken))
	leaving.until(t, "synced")
	staying.until(t, "synced")
	askedAtLeast(t, reviews, 6)

	reviews.Allow(func(r rechecktest.Review) bool { return r.Token != userToken })
	e, err := leaving.next()
	if err != nil || e.Type != "error" || e.Code != "FORBIDDEN" || !e.Terminal {
		t.Fatalf("%+v, %v; want a terminal FORBIDDEN", e, err)
	}
	if err := leaving.rest(t); err != nil {
		t.Errorf("a stream that said why it ends ended in %v", err)
	}
	before := len(reviews.Asked())
	askedAtLeast(t, reviews, before+3)
	ended := make(chan event, 1)
	go func() {
		e, _ := staying.next()
		ended <- e
	}()
	select {
	case e := <-ended:
		t.Errorf("another user's stream ended too: %+v", e)
	case <-time.After(3 * recheckEvery):
	}

	tokens := map[string]bool{}
	for _, r := range reviews.Asked() {
		tokens[r.Token] = true
		if r.Group != "hello.krm-foyer.example" || r.Version != "v1" || r.Resource != "notes" || r.Namespace != "hello" || r.Name != "" ||
			r.LabelSelector == nil || r.LabelSelector.RawSelector != "app=web" {
			t.Errorf("asked about %+v", r.ResourceAttributes)
		}
	}
	if len(tokens) != 2 || !tokens[userToken] || !tokens[otherToken] {
		t.Errorf("asked with the tokens %v, want each user's own", tokens)
	}
	refusal := map[string]any{"msg": "refused", "by": gate.ByKubernetes, "code": "FORBIDDEN", "user": testUser}
	if n := len(logLines(f.logs.String(), refusal)); n != 1 {
		t.Errorf("%d log lines like %v:\n%s", n, refusal, f.logs)
	}
}

// A user whose role names one object keeps a stream of it, and one who may only watch
// keeps theirs, past several checks.
func TestNarrowAccessKeepsItsStream(t *testing.T) {
	for name, tc := range map[string]struct {
		target string
		allows func(rechecktest.Review) bool
	}{
		"one object":  {notes + "&name=first", func(r rechecktest.Review) bool { return r.Name == "first" }},
		"watch alone": {notes, func(r rechecktest.Review) bool { return r.Verb == "watch" }},
	} {
		t.Run(name, func(t *testing.T) {
			f, api, reviews := recheckedFoyer(t, credentials{token: userToken}, recheckEvery, snapshot)
			reviews.Allow(tc.allows)
			s := f.open(t.Context(), t, tc.target, nil)
			s.until(t, "synced")
			askedAtLeast(t, reviews, 8)
			watches := 0
			for _, r := range api.received() {
				if r.Method == http.MethodGet {
					watches++
				}
			}
			if watches != 1 {
				t.Errorf("%d watches, want the first still open", watches)
			}
		})
	}
}

// Opening a watch is the API server's own decision, so nothing is asked beside it: not
// when a stream opens, and not at a new snapshot on one that is open.
func TestTheAPIServersOwnDecisionIsNotAskedForTwice(t *testing.T) {
	var watches atomic.Int32
	f, _, reviews := recheckedFoyer(t, credentials{token: userToken}, time.Minute, func(w http.ResponseWriter, r *http.Request) {
		if watches.Add(1) == 1 {
			snapshotOf(w, 10, "before")
			time.Sleep(1200 * time.Millisecond) // see TestAStreamRecoversWhenItsWatchEnds
			return
		}
		snapshotOf(w, 20, "after")
		<-r.Context().Done()
	})
	s := f.open(t.Context(), t, notes, nil)
	s.until(t, "synced")
	s.until(t, "synced")
	if asked := reviews.Asked(); len(asked) != 0 {
		t.Errorf("asked %d reviews for two watches the API server had just allowed", len(asked))
	}
}

// Nothing was asked at a new snapshot, but its watch is: a user who lost access between
// two watches is refused by the second, whatever a review would say.
func TestANewSnapshotIsTheAPIServersDecision(t *testing.T) {
	var watches atomic.Int32
	f, _, _ := recheckedFoyer(t, credentials{token: userToken}, time.Minute, func(w http.ResponseWriter, r *http.Request) {
		if watches.Add(1) == 1 {
			snapshotOf(w, 10, "before")
			time.Sleep(1200 * time.Millisecond)
			return
		}
		status(http.StatusForbidden, "Forbidden", "no longer")(w, r)
	})
	s := f.open(t.Context(), t, notes, nil)
	s.until(t, "synced")
	seen := s.until(t, "error")
	if e := seen[len(seen)-1]; e.Code == "RESYNC_REQUIRED" {
		seen = s.until(t, "error")
	}
	if e := seen[len(seen)-1]; e.Code != "FORBIDDEN" || !e.Terminal {
		t.Errorf("%+v, want a terminal FORBIDDEN", e)
	}
}

// A review that fails never keeps a stream open. The browser may try again, unless the
// API server no longer takes the token: then it signs in again.
func TestAStreamThatCannotBeCheckedEnds(t *testing.T) {
	for name, tc := range map[string]struct {
		api      http.HandlerFunc
		code     string
		terminal bool
	}{
		"failing":                 {rechecktest.Status(http.StatusInternalServerError, "InternalError"), "UPSTREAM_UNAVAILABLE", false},
		"reviews withdrawn":       {rechecktest.Status(http.StatusForbidden, "Forbidden"), "UPSTREAM_UNAVAILABLE", false},
		"broken off":              {func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, "UPSTREAM_UNAVAILABLE", false},
		"a token no longer taken": {rechecktest.Status(http.StatusUnauthorized, "Unauthorized"), "UNAUTHENTICATED", true},
	} {
		t.Run(name, func(t *testing.T) {
			f, api, reviews := recheckedFoyer(t, credentials{token: userToken}, recheckEvery, snapshot)
			reviews.Instead(tc.api)
			s := f.open(t.Context(), t, notes, nil)
			seen := s.until(t, "error")
			if e := seen[len(seen)-1]; e.Code != tc.code || e.Terminal != tc.terminal {
				t.Errorf("%+v, want %s, terminal %v", e, tc.code, tc.terminal)
			}
			_ = s.rest(t)
			if raw := s.raw.String(); strings.Contains(raw, "the-api-servers-own-text") || strings.Contains(raw, strings.TrimPrefix(api.URL, "https://")) {
				t.Errorf("what went wrong inside reached the browser: %s", raw)
			}
		})
	}
}

// A browser that stops reading cannot hold a user's own stream open past lost access: a
// recheck waits for the write in progress, and the write is bounded.
func TestAStalledPerUserStreamEndsWithItsAccess(t *testing.T) {
	const writeTimeout = time.Second
	ended := make(chan struct{}, 10)
	reviews := &rechecktest.Reviews{}
	var written atomic.Int64
	api := newAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
		if reviews.Serve(w, r) {
			return
		}
		defer func() { ended <- struct{}{} }()
		snapshotOf(w, 10, "first")
		for i := 0; r.Context().Err() == nil; i++ { // more than the buffers between hold
			_, err := io.WriteString(w, `{"type":"MODIFIED","object":{"apiVersion":"hello.krm-foyer.example/v1","kind":"Note",`+
				`"metadata":{"name":"first","namespace":"hello","uid":"uid-first","resourceVersion":"`+strconv.Itoa(100+i)+`"},`+
				`"spec":{"text":"`+strconv.Itoa(i)+strings.Repeat("x", 64<<10)+`"}}}`+"\n") // the same text again would not be sent on
			if err != nil {
				return
			}
			written.Add(1)
		}
	})
	f := newFoyer(t, api, credentials{token: userToken}, func(c *Config, _ *gate.Config) {
		c.Recheck, c.WriteTimeout = checker(t, api, 200*time.Millisecond, nil), writeTimeout
	})
	f.open(t.Context(), t, notes, nil) // and never read
	// Stalled: the watch, which would write without end, has been stuck in one write for
	// a while, because krm-foyer is stuck in one to the browser.
	for deadline, last := time.Now().Add(within), int64(0); ; {
		time.Sleep(writeTimeout / 5)
		now := written.Load()
		if now > 0 && now == last {
			break
		}
		if last = now; time.Now().After(deadline) {
			t.Fatal("the stream never stalled")
		}
	}
	if len(ended) > 0 {
		t.Fatal("the stream ended before its user lost access")
	}
	reviews.Allow(func(rechecktest.Review) bool { return false })
	select {
	case <-ended:
	case <-time.After(3 * time.Second):
		t.Error("a stalled stream outlived its user's access")
	}
}

// A stream whose browser leaves while a question about it hangs ends at once: it holds
// its slot, and its watch, no longer than that.
func TestAHangingReviewDoesNotHoldAStreamThatEnds(t *testing.T) {
	asking := make(chan struct{}, 10)
	f, api, reviews := recheckedFoyer(t, credentials{token: userToken}, recheckEvery, snapshot)
	ctx, leave := context.WithCancel(t.Context())
	f.open(ctx, t, notes, nil).until(t, "synced")
	// Not before: on a busy machine the first question would run out of time, and end the
	// stream, before its snapshot is read.
	reviews.Instead(func(_ http.ResponseWriter, r *http.Request) {
		asking <- struct{}{}
		<-r.Context().Done()
	})
	select {
	case <-asking:
	case <-time.After(within):
		t.Fatal("nothing was asked")
	}
	leave()
	select {
	case <-api.ended:
	case <-time.After(within):
		t.Error("the watch stayed open behind a hanging review")
	}
}

// Shared watches are refused without a recheck interval: what their users may read is
// krm-foyer's to ask, and only once would not be enough.
func TestSharedWatchesNeedRechecks(t *testing.T) {
	api := newSharedAPI(t)
	off := checker(t, api.apiServer, 0, nil)
	for name, c := range map[string]*recheck.Checker{"no checker": nil, "turned off": off} {
		_, err := New(Config{API: apiAt(t, api.URL), Gate: mustGate(t), Recheck: c,
			Shared: &SharedConfig{TokenFile: "/nowhere", Resources: mustResources(t)}})
		if err == nil || !strings.Contains(err.Error(), "recheck") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// With rechecks turned off, a user's own stream is the API server's decision at its
// opening alone.
func TestPerUserStreamsWithRechecksTurnedOff(t *testing.T) {
	f, _, reviews := recheckedFoyer(t, credentials{token: userToken}, 0, snapshot)
	reviews.Allow(func(rechecktest.Review) bool { return false })
	s := f.open(t.Context(), t, notes, nil)
	s.until(t, "synced")
	time.Sleep(3 * recheckEvery)
	if n := len(reviews.Asked()); n != 0 {
		t.Errorf("%d reviews with rechecks turned off", n)
	}
}

func mustResources(t *testing.T) []gateway.GroupResource {
	t.Helper()
	r, err := ParseResources("notes.hello.krm-foyer.example")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// mustChecker is a checker that would let shared watches start.
func mustChecker(t *testing.T) *recheck.Checker {
	t.Helper()
	c, err := recheck.New(recheck.Config{Interval: time.Minute, DecisionTTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	return c
}
