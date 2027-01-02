package proxy

import (
	"context"
	"crypto/x509"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/gate"
	"github.com/ConfigButler/krm-foyer/internal/kubeapi"
	"github.com/ConfigButler/krm-foyer/internal/recheck"
	"github.com/ConfigButler/krm-foyer/internal/recheck/rechecktest"
)

// calling has a Checker that takes calls, and by itself asks nothing for an hour.
func (a recheckedAPI) calling(t *testing.T, user string) (*recheck.Checker, frontOptions) {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AddCert(a.Certificate())
	c, err := recheck.New(recheck.Config{RootCAs: roots, Interval: time.Hour, DecisionTTL: time.Hour,
		WhoIs: func(context.Context, kubeapi.Cluster, gate.Credential) (string, error) { return user, nil }})
	if err != nil {
		t.Fatal(err)
	}
	return c, frontOptions{config: func(cfg *testConfig) { cfg.Recheck = c }}
}

// A call has every open answer asked about at once, however its request was spelled. It ends
// nothing by itself: what its user may still read goes on.
func TestACallEndsAnOpenAnswerWithoutAccess(t *testing.T) {
	for target := range openAnswers {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			api := newRecheckedAPI(t)
			c, options := api.calling(t, "alice")
			f := newFoyerWith(t, api.apiServer, credentials{token: userToken}, options)
			body := f.open(t, target)
			c.CheckNow("", "alice")
			api.askedAtLeast(t, 2)
			api.stillOpen(t, "a call cut it short while its user may read it")

			api.Allow(func(rechecktest.Review) bool { return false })
			c.CheckNow("", "alice")
			readsAborted(t, body)
			closedWithin(t, api.cancelled, "the request to the API server was not cancelled")
			if len(logLines(t, f.logs.String(), map[string]any{"msg": "response cut short", "cause": "access_ended"})) != 1 {
				t.Errorf("no log line says why:\n%s", f.logs)
			}
		})
	}
}

// A call that comes during a check leads to another one: the API server may have answered the
// first before the change, and its yes is still on its way.
func TestACallDuringACheck(t *testing.T) {
	api := newRecheckedAPI(t)
	c, options := api.calling(t, "alice")
	f := newFoyerWith(t, api.apiServer, credentials{token: userToken}, options)
	body := f.open(t, "/k8s/api/v1/namespaces/shop/pods?watch=1")

	arrived, release := make(chan struct{}, 10), make(chan struct{})
	api.Instead(func(w http.ResponseWriter, _ *http.Request) {
		arrived <- struct{}{}
		<-release
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"kind":"SelfSubjectAccessReview","apiVersion":"authorization.k8s.io/v1","spec":{},"status":{"allowed":true}}`)
	})
	c.CheckNow("", "alice")
	<-arrived
	time.Sleep(1500 * time.Millisecond) // past the second check of that call, which waits behind the first
	api.Instead(nil)
	api.Allow(func(rechecktest.Review) bool { return false })
	c.CheckNow("", "alice")
	close(release)
	start := time.Now()
	readsAborted(t, body)
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("it took %v", took)
	}
}

// lateAnswer gives the API server's answer to a watch to krm-foyer when that is cut short, and no
// sooner: krm-foyer then has a 200 in its hands that it has not passed on.
type lateAnswer struct{ http.RoundTripper }

func (l lateAnswer) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := l.RoundTripper.RoundTrip(r)
	<-r.Context().Done()
	return resp, err
}

// A call that comes while an answer is being opened is about it too: the API server may have let
// the request in before the change. As long as nothing of its answer was passed on, the browser
// gets a 403, and no connection that breaks, which could be any trouble with the network. If it is
// the token that the API server does not take any more, it is the 401 that has a page offer to sign
// in. Without an answer there is nothing to say, and the connection breaks.
func TestACallDuringTheOpening(t *testing.T) {
	no := func(r *rechecktest.Reviews) { r.Allow(func(rechecktest.Review) bool { return false }) }
	refused := func(r *rechecktest.Reviews) {
		r.Instead(rechecktest.Status(http.StatusUnauthorized, "Unauthorized"))
	}
	failing := func(r *rechecktest.Reviews) {
		r.Instead(rechecktest.Status(http.StatusInternalServerError, "InternalError"))
	}
	for name, tc := range map[string]struct {
		answers, http2 bool
		says           func(*rechecktest.Reviews)
		code           int
		reason         string
	}{
		"before the API server answers":          {false, false, no, 403, "AccessEnded"},
		"before its answer is passed on":         {true, false, no, 403, "AccessEnded"},
		"before the API server answers, HTTP/2":  {false, true, no, 403, "AccessEnded"},
		"before its answer is passed on, HTTP/2": {true, true, no, 403, "AccessEnded"},
		"a token that is refused":                {false, false, refused, 401, "Unauthorized"},
		"a token that is refused, later":         {true, false, refused, 401, "Unauthorized"},
		"no answer to the check":                 {false, false, failing, 0, ""},
		"no answer to the check, later":          {true, false, failing, 0, ""},
	} {
		t.Run(name, func(t *testing.T) {
			reviews, arrived := &rechecktest.Reviews{}, make(chan struct{})
			api := newAPIServerWith(t, true, func(w http.ResponseWriter, r *http.Request) {
				if reviews.Serve(w, r) {
					return
				}
				if tc.answers {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_ = http.NewResponseController(w).Flush()
				}
				close(arrived)
				<-r.Context().Done()
			})
			c, options := recheckedAPI{apiServer: api}.calling(t, "alice")
			options.http2 = tc.http2
			if tc.answers {
				options.wrap = func(h http.Handler) http.Handler {
					p := h.(*Proxy)
					p.transport = lateAnswer{p.transport}
					return p
				}
			}
			f := newFoyerWith(t, api, credentials{token: userToken}, options)
			type answer struct {
				status int
				header http.Header
				body   []byte
				err    error
			}
			got := make(chan answer, 1)
			go func() {
				var a answer
				r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.url+"/k8s/api/v1/pods?watch=1", nil)
				if a.err = err; err == nil {
					var resp *http.Response
					if resp, a.err = f.client.RoundTrip(r); a.err == nil {
						defer func() { _ = resp.Body.Close() }()
						a.status, a.header = resp.StatusCode, resp.Header
						a.body, a.err = io.ReadAll(resp.Body)
					}
				}
				got <- a
			}()
			<-arrived
			tc.says(reviews)
			c.CheckNow("", "alice")
			select {
			case a := <-got:
				if tc.code == 0 {
					if a.err == nil {
						t.Errorf("the browser is told %d %s, and nobody knows that", a.status, a.body)
					}
					return
				}
				if a.err != nil {
					t.Fatalf("the browser is told nothing: %v", a.err)
				}
				if a.status != tc.code || a.header.Get("Krm-Foyer-Interruption") != tc.reason ||
					!strings.Contains(string(a.body), `"reason":"`+tc.reason+`"`) {
					t.Errorf("%d %v %s", a.status, a.header, a.body)
				}
			case <-time.After(2 * time.Second):
				t.Error("it is still open")
			}
		})
	}
}
