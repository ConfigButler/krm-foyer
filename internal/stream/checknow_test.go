package stream

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ConfigButler/krm-stream/gateway"
	"github.com/ConfigButler/krm-stream/gateway/kube"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/client-go/kubernetes/scheme"

	"github.com/ConfigButler/krm-foyer/internal/gate"
	"github.com/ConfigButler/krm-foyer/internal/kubeapi"
	"github.com/ConfigButler/krm-foyer/internal/metrics"
	"github.com/ConfigButler/krm-foyer/internal/recheck"
	"github.com/ConfigButler/krm-foyer/internal/recheck/rechecktest"
)

// calling is a Checker that takes calls and by itself asks nothing for an hour. It asks the
// streams of the foyer that has it who somebody is, as krm-foyer does.
func calling(t *testing.T, api *apiServer, m *metrics.Metrics) (*recheck.Checker, func(foyer)) {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AddCert(api.Certificate())
	var streams *Streams
	c, err := recheck.New(recheck.Config{RootCAs: roots, Interval: time.Hour, DecisionTTL: time.Hour, Metrics: m,
		WhoIs: func(ctx context.Context, cluster kubeapi.Cluster, cred gate.Credential) (string, error) {
			if streams == nil { // nobody connected them: nobody can say, and every name is about it
				return "", errors.New("no streams to ask")
			}
			return streams.Username(ctx, cluster, cred)
		}})
	if err != nil {
		t.Fatal(err)
	}
	return c, func(f foyer) { streams = f.streams }
}

// staysOpen checks that nothing comes on s for a while.
func staysOpen(t *testing.T, s *sse, d time.Duration) {
	t.Helper()
	got := make(chan event, 1)
	go func() {
		if e, err := s.next(); err == nil {
			got <- e
		} else if !errors.Is(err, context.Canceled) {
			got <- event{Type: err.Error()}
		}
	}()
	select {
	case e := <-got:
		t.Errorf("a stream that should go on got %+v", e)
	case <-time.After(d):
	}
}

func wantForbidden(t *testing.T, s *sse) {
	t.Helper()
	type read struct {
		event
		err error
	}
	got := make(chan read, 1)
	go func() {
		e, err := s.next()
		got <- read{e, err}
	}()
	select {
	case r := <-got:
		if r.err != nil || r.Type != "error" || r.Code != "FORBIDDEN" || !r.Terminal {
			t.Errorf("%+v, %v; want a terminal FORBIDDEN", r.event, r.err)
		}
	case <-time.After(2 * time.Second):
		t.Error("the stream goes on, want FORBIDDEN")
	}
}

// A call about somebody at one cluster ends their streams there, if the API server says so. Their
// name is what that cluster calls them, and the other cluster is not even asked.
func TestACallIsAboutOneCluster(t *testing.T) {
	front := newClusterFront(t)
	c, connect := calling(t, front.apiServer, nil)
	f := newFoyer(t, front.apiServer, byHeader{}, func(cfg *Config, _ *gate.Config) { cfg.API, cfg.Recheck = front.api(t), c })
	connect(f)
	at := func(cluster, token string) *sse {
		s := f.open(t.Context(), t, notes+"&target="+cluster, as(token))
		s.until(t, "synced")
		return s
	}
	leaving, elsewhere, other := at("team-a", userToken), at("team-b", userToken), at("team-a", otherToken)
	time.Sleep(1500 * time.Millisecond) // until their names are known
	for _, reviews := range front.reviews {
		reviews.Allow(func(r rechecktest.Review) bool { return r.Token != userToken })
	}
	c.CheckNow("team-a", "team-b:"+userToken) // the other cluster's name for them
	c.CheckNow("team-a", userToken)
	time.Sleep(200 * time.Millisecond)
	if n := len(front.reviews["team-a"].Asked()); n != 0 {
		t.Errorf("%d reviews because of names that are nobody's there", n)
	}
	c.CheckNow("team-a", "team-a:"+userToken)
	wantForbidden(t, leaving)
	staysOpen(t, elsewhere, time.Second)
	for _, r := range front.reviews["team-a"].Asked() {
		if r.Token != userToken {
			t.Error("somebody else was asked about")
		}
	}
	if n := len(front.reviews["team-b"].Asked()); n != 0 {
		t.Errorf("%d reviews at the other cluster", n)
	}

	// And the cluster alone is about everybody there.
	front.reviews["team-a"].Allow(func(rechecktest.Review) bool { return false })
	c.CheckNow("team-a", "")
	wantForbidden(t, other)
	front.noStrays(t)
}

// A call that comes while a stream is being opened is about it: the watch may have been let in
// before the change.
func TestACallDuringTheOpeningOfAStream(t *testing.T) {
	reviews, arrived, release := &rechecktest.Reviews{}, make(chan struct{}), make(chan struct{})
	api := newAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
		if reviews.Serve(w, r) {
			return
		}
		close(arrived)
		<-release
		snapshot(w, r)
	})
	c, _ := calling(t, api, nil)
	f := newFoyer(t, api, credentials{token: userToken}, func(cfg *Config, _ *gate.Config) { cfg.Recheck = c })
	opened := make(chan *sse, 1)
	go func() { opened <- f.open(t.Context(), t, notes, nil) }()
	<-arrived
	reviews.Allow(func(rechecktest.Review) bool { return false })
	c.CheckNow("", "alice")
	close(release)
	s := <-opened
	start := time.Now()
	for {
		e, err := s.next()
		if err != nil {
			t.Fatalf("the stream ended in %v", err)
		}
		if e.Code == "FORBIDDEN" {
			break
		}
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("it took %v", took)
	}
}

// A shared stream is asked about in its own way, by the identity that holds its watch, and a call
// reaches it all the same: nothing that was answered before the call lets it go on, or lets
// another one be opened.
func TestACallReachesSharedStreams(t *testing.T) {
	api, m := newSharedAPI(t), metrics.New()
	c, connect := calling(t, api.apiServer, m)
	f := sharedFoyer(t, api, byHeader{}, m, time.Hour, func(cfg *Config) { cfg.Recheck = c })
	connect(f)
	alice, bob := f.open(t.Context(), t, notes, as(userToken)), f.open(t.Context(), t, notes, as(otherToken))
	alice.until(t, "synced")
	bob.until(t, "synced")
	time.Sleep(1500 * time.Millisecond)
	before := len(api.subjectReviews())
	api.allow("oidc:bob@example.com", false)
	c.CheckNow("", "oidc:bob@example.com")
	wantForbidden(t, bob)
	if s := f.open(t.Context(), t, notes, as(otherToken)); s != nil {
		if e, err := s.next(); err != nil || e.Code != "FORBIDDEN" {
			t.Errorf("bob opens it again on an answer from before: %+v, %v", e, err)
		}
	}
	staysOpen(t, alice, 1200*time.Millisecond)
	for _, r := range api.subjectReviews()[before:] {
		if r.User != "oidc:bob@example.com" {
			t.Errorf("a review about %s, who was not named", r.User)
		}
	}
	if got := gauge(t, m, `krm_foyer_recheck_called_checks_total{result="denied"}`); got != "1" {
		t.Errorf("%s checks because of a call say denied, want 1", got)
	}
}

// crowd opens n streams of notes for each of some users, and ends the test if one of them ends by
// itself.
func crowd(t *testing.T, f foyer, api *sharedAPI, users []string, n int) {
	t.Helper()
	go func() { // more requests end than it has room for
		for {
			select {
			case <-api.ended:
			case <-t.Context().Done():
				return
			}
		}
	}()
	for range n {
		for _, token := range users {
			f.open(t.Context(), t, notes, as(token)).until(t, "synced")
		}
	}
}

// Calls that are wrong, or far too many, end nothing that may stay open. One identity asks about
// all shared streams, at a limited rate, and a question that waits too long ends its stream. So a
// call about somebody else costs no question, and calls about everybody cost no more than their share,
// whatever is opened or checked by the timer meanwhile.
func TestTooManyCallsAboutSharedStreams(t *testing.T) {
	const qps = 20
	for name, tc := range map[string]struct {
		call string
		most func(time.Duration) int
	}{
		"about nobody":    {"nobody at all", func(time.Duration) int { return 0 }},
		"about everybody": {"", func(d time.Duration) int { return qps + 2 + int(qps/2*d.Seconds()) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			api, m := newSharedAPI(t), metrics.New()
			users := make([]string, 10)
			for i := range users {
				users[i] = "token-" + strconv.Itoa(i)
				api.users[users[i]] = "user-" + strconv.Itoa(i)
				api.allowed["user-"+strconv.Itoa(i)] = true
			}
			c, connect := calling(t, api.apiServer, m)
			f := sharedFoyer(t, api, byHeader{}, m, time.Hour, func(cfg *Config) { cfg.Recheck, cfg.Shared.QPS = c, qps })
			connect(f)
			crowd(t, f, api, users, 1)
			before, start := len(api.subjectReviews()), time.Now()
			stop := make(chan struct{})
			var calls sync.WaitGroup
			calls.Go(func() {
				for {
					select {
					case <-stop:
						return
					case <-time.After(20 * time.Millisecond):
						c.CheckNow("", tc.call)
					}
				}
			})
			crowd(t, f, api, users, 9)
			time.Sleep(2*time.Second - time.Since(start))
			close(stop)
			calls.Wait()
			if n, most := len(api.subjectReviews())-before, tc.most(time.Since(start)); n > most {
				t.Errorf("%d reviews, want at most %d", n, most)
			}
			if got := gauge(t, m, "krm_foyer_streams_open"); got != "100" {
				t.Errorf("%s streams are open, want all 100", got)
			}
		})
	}
}

// reviewer stands in for the connection to an API server that only answers reviews, at once.
type reviewer func(user string) bool

func (allowed reviewer) RoundTrip(r *http.Request) (*http.Response, error) {
	sent, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	var review authorizationv1.SubjectAccessReview
	if _, _, err := scheme.Codecs.UniversalDeserializer().Decode(sent, nil, &review); err != nil {
		return nil, err
	}
	review.Status.Allowed = allowed(review.Spec.User)
	body, err := json.Marshal(review)
	return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(bytes.NewReader(body)), Request: r}, err
}

// sharedBy is what shared streams need, at an API server that reviewer stands in for.
func sharedBy(t *testing.T, c *recheck.Checker, qps float32, allowed reviewer) *shared {
	t.Helper()
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(sharedToken), 0o600); err != nil {
		t.Fatal(err)
	}
	sh, err := newShared(SharedConfig{TokenFile: file, Resources: mustResources(t), QPS: qps}, &Streams{
		api: apiAt(t, "https://kubernetes.example"), gate: mustGate(t), recheck: c, transport: allowed})
	if err != nil {
		t.Fatal(err)
	}
	return sh
}

// At the default rate, 50 people can open a stream at one moment, and somebody who is named is still
// asked about at once. With more than that, calls wait, and not for long.
func TestTheReserveThatCallsLeave(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sh := sharedBy(t, mustChecker(t), 0, nil)
		sh.rate.AllowN(time.Now(), 2*50)
		if !sh.mayAsk() {
			t.Error("a call waits for 50 people who open a stream")
		}
		sh.rate.AllowN(time.Now(), 2)
		if sh.mayAsk() {
			t.Error("a call does not wait for 51 people who open a stream")
		}
		sh.rate.AllowN(time.Now(), 2*49)
		time.Sleep(time.Second)
		if !sh.mayAsk() {
			t.Error("a call still waits a second later")
		}
	})
}

// At a very low rate a question takes seconds, as it is two reviews. A call waits until there is room
// for both within the time that one question has: otherwise it would end what may stay open.
func TestACallAtALowRate(t *testing.T) {
	for _, qps := range []float32{0.05, 0.11, 0.125, 0.15, 0.3, 1} {
		t.Run(fmt.Sprint(qps), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sh := sharedBy(t, mustChecker(t), qps, func(string) bool { return true })
				scope := gateway.Scope{Group: "hello.krm-foyer.example", Version: "v1", Resource: "notes", Namespace: "hello"}
				sh.rate.AllowN(time.Now(), 1) // the timer or an opening had the turn before this
				for range 600 {
					time.Sleep(100 * time.Millisecond)
					if !sh.mayAsk() {
						continue
					}
					ctx, cancel := context.WithTimeout(t.Context(), recheck.Timeout)
					defer cancel()
					if err := sh.review.Authorize(ctx, subscriber{subject: kube.Subject{User: "alice"}}, scope); err != nil {
						t.Errorf("a question that there was room for: %v", err)
					}
					return
				}
				if qps > 0.1 {
					t.Error("a call never has room, and the timer's questions do")
				}
			})
		})
	}
}

// The timer's questions alone can take most of what the shared watches' identity may send, or all of
// it. A call about everybody every second then makes none of them wait so long that its stream
// ends: calls have what is left. Who is named is still asked about at once, if anything is left, and
// otherwise when the timer comes to them.
func TestCallsHaveWhatTheTimerLeaves(t *testing.T) {
	const qps, every = 10, 30 * time.Second
	for name, tc := range map[string]struct {
		people int // two reviews each, every 30 seconds
		within time.Duration
	}{
		"most is taken":   {qps * 30 / 2 * 8 / 10, 2 * time.Second},
		"all of it taken": {qps * 30 / 2, every + 2*time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, err := recheck.New(recheck.Config{Interval: every, DecisionTTL: 10 * time.Second,
					WhoIs: func(_ context.Context, _ kubeapi.Cluster, cred gate.Credential) (string, error) {
						return cred.Token, nil
					}})
				if err != nil {
					t.Fatal(err)
				}
				var bobIsOut atomic.Bool
				sh := sharedBy(t, c, qps, func(user string) bool { return user != "bob" || !bobIsOut.Load() })
				scope := gateway.Scope{Group: "hello.krm-foyer.example", Version: "v1", Resource: "notes", Namespace: "hello"}
				ctx, leave := context.WithCancel(t.Context())
				defer func() { leave(); time.Sleep(time.Minute) }() // until all of it has stopped
				bobEnded := make(chan struct{})
				for i := range tc.people { // as krm-stream does for a stream
					user := "user-" + strconv.Itoa(i)
					if i == tc.people/2 {
						user = "bob"
					}
					go func() {
						time.Sleep(every * time.Duration(i) / time.Duration(tc.people))
						wake := make(chan struct{}, 1)
						open := c.Opened(kubeapi.Cluster{}, gate.Credential{Token: user}, recheck.OpenOptions{May: sh.mayAsk, Wake: func() {
							select {
							case wake <- struct{}{}:
							default:
							}
						}})
						defer open.Close()
						timer := time.NewTicker(every)
						defer timer.Stop()
						for ctx.Err() == nil {
							asking, done := context.WithTimeout(ctx, recheck.Timeout)
							err := sh.authorize(asking, open, subscriber{kube.Subject{User: user}}, scope)
							done()
							if user == "bob" && errors.Is(err, recheck.ErrDenied) {
								close(bobEnded)
								return
							}
							if err != nil && ctx.Err() == nil {
								t.Errorf("the stream of %s ended: %v", user, err)
								return
							}
							select {
							case <-timer.C:
							case <-wake:
							case <-ctx.Done():
							}
						}
					}()
				}
				go func() {
					for ctx.Err() == nil {
						c.CheckNow("", "")
						time.Sleep(time.Second)
					}
				}()
				time.Sleep(5 * time.Minute)
				bobIsOut.Store(true)
				start := time.Now()
				c.CheckNow("", "bob")
				select {
				case <-bobEnded:
					t.Logf("who was named went on for %v", time.Since(start))
				case <-time.After(tc.within):
					t.Errorf("who was named still goes on after %v", tc.within)
				}
			})
		})
	}
}

// Somebody who has nothing open loses access, and a call says so. Then they open a stream, and an
// answer from before the call lets them in. That is not for longer than the two seconds of a call.
func TestACallAboutASharedStreamThatIsOpenedAfterIt(t *testing.T) {
	for name, after := range map[string]time.Duration{"at once": 0, "a while later": 1500 * time.Millisecond} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			api, m := newSharedAPI(t), metrics.New()
			c, connect := calling(t, api.apiServer, m)
			f := sharedFoyer(t, api, byHeader{}, m, time.Hour, func(cfg *Config) { cfg.Recheck = c })
			connect(f)
			ctx, leave := context.WithCancel(t.Context())
			f.open(ctx, t, notes, as(otherToken)).until(t, "synced")
			leave()
			eventuallyEqual(t, "streams open", func() string { return gauge(t, m, "krm_foyer_streams_open") }, "0")
			api.allow("oidc:bob@example.com", false)
			c.CheckNow("", "oidc:bob@example.com")
			time.Sleep(after)
			start := time.Now()
			s := f.open(t.Context(), t, notes, as(otherToken))
			for {
				e, err := s.next()
				if err != nil {
					t.Fatalf("it ended in %v", err)
				}
				if e.Code == "FORBIDDEN" {
					break
				}
			}
			if took := time.Since(start); took > 2*time.Second {
				t.Errorf("it took %v", took)
			}
		})
	}
}

// The second check of a shared stream asks anew too: the API server may hear of the change only
// after the first.
func TestTheSecondCheckOfASharedStream(t *testing.T) {
	api, m := newSharedAPI(t), metrics.New()
	c, connect := calling(t, api.apiServer, m)
	f := sharedFoyer(t, api, byHeader{}, m, time.Hour, func(cfg *Config) { cfg.Recheck = c })
	connect(f)
	bob := f.open(t.Context(), t, notes, as(otherToken))
	bob.until(t, "synced")
	before := len(api.subjectReviews())
	c.CheckNow("", "oidc:bob@example.com")
	for start := time.Now(); gauge(t, m, `krm_foyer_recheck_called_checks_total{result="allowed"}`) != "1"; time.Sleep(time.Millisecond) {
		if time.Since(start) > 900*time.Millisecond {
			t.Fatalf("no first check, %d reviews", len(api.subjectReviews())-before)
		}
	}
	api.allow("oidc:bob@example.com", false)
	wantForbidden(t, bob)
}

// Every check of a shared stream is a request of the one identity that asks for all of them, and
// one that waits too long for its turn ends its stream. So a call about many of them takes half of
// the turns at most, and leaves the others for who opens a stream.
func TestACallAboutManySharedStreams(t *testing.T) {
	api, m := newSharedAPI(t), metrics.New()
	c, connect := calling(t, api.apiServer, m)
	const qps, many = 20, 40
	f := sharedFoyer(t, api, byHeader{}, m, time.Hour, func(cfg *Config) { cfg.Recheck, cfg.Shared.QPS = c, qps })
	connect(f)
	// A name of its own for each, so that no two have the same question.
	go func() { // more requests end than it has room for
		for {
			select {
			case <-api.ended:
			case <-t.Context().Done():
				return
			}
		}
	}()
	for i := range many {
		f.open(t.Context(), t, notes+"&name=n"+strconv.Itoa(i), as([]string{userToken, otherToken}[i%2])).until(t, "synced")
	}
	time.Sleep(2 * time.Second) // so that there are turns left to take
	before := len(api.subjectReviews())
	start := time.Now()
	c.CheckNow("", "")
	time.Sleep(time.Second)
	if n := len(api.subjectReviews()) - before; n == 0 || n > int(qps/2*time.Since(start).Seconds())+qps+2 {
		t.Errorf("%d reviews in %v, want some, and half of %d a second after the first %d", n, time.Since(start), qps, qps)
	}
	if got := gauge(t, m, `krm_foyer_recheck_called_checks_total{result="error"}`); got != "0" {
		t.Errorf("%s checks got no answer", got)
	}
	if got := gauge(t, m, "krm_foyer_streams_open"); got != strconv.Itoa(many) {
		t.Errorf("%s streams are open, want all %d", got, many)
	}
}
