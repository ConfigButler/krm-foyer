package proxy

import (
	"context"
	"crypto/x509"
	"io"
	"net/http"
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

// A call that comes while an answer is being opened is about it too: the API server may have let
// the request in before the change, and not have sent anything yet.
func TestACallDuringTheOpening(t *testing.T) {
	reviews, arrived := &rechecktest.Reviews{}, make(chan struct{})
	api := newAPIServerWith(t, true, func(w http.ResponseWriter, r *http.Request) {
		if !reviews.Serve(w, r) {
			close(arrived)
			<-r.Context().Done()
		}
	})
	c, options := recheckedAPI{apiServer: api}.calling(t, "alice")
	f := newFoyerWith(t, api, credentials{token: userToken}, options)
	ended := make(chan error, 1)
	go func() {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.url+"/k8s/api/v1/pods?watch=1", nil)
		if err == nil {
			var resp *http.Response
			if resp, err = f.client.RoundTrip(r); err == nil {
				_, err = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
		}
		ended <- err
	}()
	<-arrived
	reviews.Allow(func(rechecktest.Review) bool { return false })
	c.CheckNow("", "alice")
	select {
	case err := <-ended:
		if err == nil {
			t.Error("it ended as if it were complete")
		}
	case <-time.After(2 * time.Second):
		t.Error("it is still open")
	}
}
