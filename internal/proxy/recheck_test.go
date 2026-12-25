package proxy

import (
	"crypto/x509"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/recheck"
	"github.com/ConfigButler/krm-foyer/internal/recheck/rechecktest"
)

// recheckEvery is the recheck interval of these tests.
const recheckEvery = 40 * time.Millisecond

// recheckedAPI streams every answer without end, and answers reviews.
type recheckedAPI struct {
	*apiServer
	*rechecktest.Reviews
	cancelled chan struct{}
}

func newRecheckedAPI(t *testing.T) recheckedAPI {
	t.Helper()
	a := recheckedAPI{Reviews: &rechecktest.Reviews{}, cancelled: make(chan struct{}, 10)}
	a.apiServer = newAPIServerWith(t, true, func(w http.ResponseWriter, r *http.Request) {
		if a.Serve(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"type":"ADDED"}`+"\n")
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
		a.cancelled <- struct{}{}
	})
	return a
}

// rechecking turns rechecks on, every so often.
func (a recheckedAPI) rechecking(t *testing.T, every time.Duration) frontOptions {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AddCert(a.Certificate())
	c, err := recheck.New(recheck.Config{RootCAs: roots, Interval: every, DecisionTTL: every / 2})
	if err != nil {
		t.Fatal(err)
	}
	return frontOptions{config: func(cfg *testConfig) { cfg.Recheck = c }}
}

// askedAtLeast waits until n reviews were sent.
func (a recheckedAPI) askedAtLeast(t *testing.T, n int) {
	t.Helper()
	for deadline := time.Now().Add(within); len(a.Asked()) < n; time.Sleep(recheckEvery / 4) {
		if time.Now().After(deadline) {
			t.Fatalf("%d reviews were sent, want %d", len(a.Asked()), n)
		}
	}
}

func (a recheckedAPI) stillOpen(t *testing.T, what string) {
	t.Helper()
	select {
	case <-a.cancelled:
		t.Fatal(what)
	default:
	}
}

// openAnswers are requests whose answers stay open, every spelling of a watch that
// docs/bounds.md lists among them, and what each is asked about.
var openAnswers = map[string]struct{ resource, subresource, name string }{
	"/k8s/api/v1/namespaces/shop/pods?watch=1":                     {"pods", "", ""},
	"/k8s/api/v1/namespaces/shop/pods?watch=true":                  {"pods", "", ""},
	"/k8s/api/v1/namespaces/shop/pods?watch=yes":                   {"pods", "", ""},
	"/k8s/api/v1/namespaces/shop/pods?watch":                       {"pods", "", ""},
	"/k8s/api/v1/namespaces/shop/pods?watch=":                      {"pods", "", ""},
	"/k8s/api/v1/namespaces/shop/pods?%77atch=1":                   {"pods", "", ""},
	"/k8s/api/v1/namespaces/shop/pods?watch=0;x&watch=1":           {"pods", "", ""},
	"/k8s/api/v1/watch/namespaces/shop/pods":                       {"pods", "", ""},
	"/k8s/api/v1/watch/namespaces/shop/pods/web-1":                 {"pods", "", "web-1"},
	"/k8s/api/v1/namespaces/shop/pods":                             {"pods", "", ""}, // a slow list
	"/k8s/api/v1/namespaces/shop/pods/web-1/log?follow=true":       {"pods", "log", "web-1"},
	"/k8s/api/v1/namespaces/shop/pods/web-1":                       {"pods", "", "web-1"},
	"/k8s/api/v1/namespaces/shop/pods?watch=1&fieldSelector=a%3Db": {"pods", "", ""},
}

// Every open answer ends once its user may no longer read it, however its request was
// spelled: aborted, and cancelled at the API server. Until then it is left alone.
func TestAnOpenAnswerEndsWithItsAccess(t *testing.T) {
	for target, want := range openAnswers {
		t.Run(target, func(t *testing.T) {
			api := newRecheckedAPI(t)
			f := newFoyerWith(t, api.apiServer, credentials{token: userToken}, api.rechecking(t, recheckEvery))
			body := f.open(t, target)
			api.askedAtLeast(t, 3)
			api.stillOpen(t, "cut short while its user may read it")

			api.Allow(func(rechecktest.Review) bool { return false })
			readsAborted(t, body)
			closedWithin(t, api.cancelled, "the request to the API server was not cancelled")
			if len(logLines(t, f.logs.String(), map[string]any{"msg": "response cut short", "cause": "access_ended", "user": testUser})) != 1 {
				t.Errorf("no log line says why, and whose:\n%s", f.logs)
			}
			for _, r := range api.Asked() {
				if r.Token != userToken {
					t.Errorf("asked with %q, want the user's own token", r.Token)
				}
				if r.Namespace != "shop" || r.Resource != want.resource || r.Subresource != want.subresource || r.Name != want.name {
					t.Errorf("asked about %+v, want %+v", r.ResourceAttributes, want)
				}
			}
		})
	}
}

// A user whose role names one object keeps a watch of it, past several checks; and one
// who may only watch, or only list, keeps theirs.
func TestNarrowAccessKeepsItsWatch(t *testing.T) {
	for name, tc := range map[string]struct {
		target string
		allows func(rechecktest.Review) bool
	}{
		"one object": {
			"/k8s/api/v1/namespaces/shop/configmaps?watch=1&fieldSelector=metadata.name=menu",
			func(r rechecktest.Review) bool { return r.Name == "menu" },
		},
		"one object, by its path": {
			"/k8s/api/v1/watch/namespaces/shop/configmaps/menu",
			func(r rechecktest.Review) bool { return r.Name == "menu" && r.Verb == "watch" },
		},
		"watch alone": {"/k8s/api/v1/pods?watch=1", func(r rechecktest.Review) bool { return r.Verb == "watch" }},
		"list alone":  {"/k8s/api/v1/pods", func(r rechecktest.Review) bool { return r.Verb == "list" }},
		"a log alone": {"/k8s/api/v1/namespaces/shop/pods/a/log?follow=1", func(r rechecktest.Review) bool {
			return r.Verb == "get" && r.Subresource == "log"
		}},
	} {
		t.Run(name, func(t *testing.T) {
			api := newRecheckedAPI(t)
			api.Allow(tc.allows)
			f := newFoyerWith(t, api.apiServer, credentials{token: userToken}, api.rechecking(t, recheckEvery))
			f.open(t, tc.target)
			api.askedAtLeast(t, 6)
			api.stillOpen(t, "cut short, though its user may read it")
		})
	}
}

// What a user may still do elsewhere keeps nothing open: not the same resource in another
// namespace, one named object for a watch of them all, or the object for its log.
func TestOtherAccessKeepsNothingOpen(t *testing.T) {
	for target, allows := range map[string]func(rechecktest.Review) bool{
		"/k8s/api/v1/namespaces/shop/secrets?watch=1": func(r rechecktest.Review) bool { return r.Namespace != "shop" || r.Name != "" },
		"/k8s/api/v1/secrets?watch=1":                 func(r rechecktest.Review) bool { return r.Namespace != "" },
		"/k8s/api/v1/namespaces/shop/secrets?watch=1&fieldSelector=type=a&fieldSelector=metadata.name=m": func(r rechecktest.Review) bool { return r.Name == "m" },
		"/k8s/api/v1/watch/namespaces/shop/secrets?fieldSelector=metadata.name=m":                        func(r rechecktest.Review) bool { return r.Name == "m" },
		"/k8s/api/v1/namespaces/shop/pods/a/log?follow=1":                                                func(r rechecktest.Review) bool { return r.Subresource == "" },
		"/k8s/api/v1/namespaces/shop/pods?watch=1":                                                       func(r rechecktest.Review) bool { return r.Verb == "get" },
	} {
		api := newRecheckedAPI(t)
		api.Allow(allows)
		f := newFoyerWith(t, api.apiServer, credentials{token: userToken}, api.rechecking(t, recheckEvery))
		readsAborted(t, f.open(t, target))
	}
}

// A review that fails never keeps an answer open, whatever way it fails.
func TestAnAnswerEndsWhenItCannotBeChecked(t *testing.T) {
	for name, api := range map[string]http.HandlerFunc{
		"failing":           rechecktest.Status(http.StatusInternalServerError, "InternalError"),
		"reviews withdrawn": rechecktest.Status(http.StatusForbidden, "Forbidden"),
		"broken off":        func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
	} {
		t.Run(name, func(t *testing.T) {
			a := newRecheckedAPI(t)
			a.Instead(api)
			f := newFoyerWith(t, a.apiServer, credentials{token: userToken}, a.rechecking(t, recheckEvery))
			readsAborted(t, f.open(t, "/k8s/api/v1/pods?watch=1"))
			closedWithin(t, a.cancelled, "the request to the API server was not cancelled")
			if !strings.Contains(f.logs.String(), `"cause":"access_unknown"`) {
				t.Errorf("no log line says why:\n%s", f.logs)
			}
		})
	}
	t.Run("a token no longer taken", func(t *testing.T) {
		a := newRecheckedAPI(t)
		a.Instead(rechecktest.Status(http.StatusUnauthorized, "Unauthorized"))
		f := newFoyerWith(t, a.apiServer, credentials{token: userToken}, a.rechecking(t, recheckEvery))
		readsAborted(t, f.open(t, "/k8s/api/v1/pods?watch=1"))
		if !strings.Contains(f.logs.String(), `"cause":"access_ended"`) {
			t.Errorf("no log line says why:\n%s", f.logs)
		}
	})
}

// The API server decides the request itself, so nothing is asked before an interval has
// passed: an ordinary request costs no review. Discovery and writes are never asked
// about, and with rechecks turned off nothing is.
func TestWhatIsNotAsked(t *testing.T) {
	t.Run("before an interval", func(t *testing.T) {
		api := newRecheckedAPI(t)
		f := newFoyerWith(t, api.apiServer, credentials{token: userToken}, api.rechecking(t, time.Minute))
		f.open(t, "/k8s/api/v1/pods?watch=1")
		time.Sleep(5 * recheckEvery)
		if asked := api.Asked(); len(asked) != 0 {
			t.Errorf("asked %+v at the opening of an answer", asked)
		}
	})
	t.Run("discovery", func(t *testing.T) {
		api := newRecheckedAPI(t)
		api.Allow(func(rechecktest.Review) bool { return false })
		f := newFoyerWith(t, api.apiServer, credentials{token: userToken}, api.rechecking(t, recheckEvery))
		for _, target := range []string{"/k8s/api", "/k8s/apis/apps/v1", "/k8s/version", "/k8s/openapi/v2"} {
			f.open(t, target)
		}
		time.Sleep(5 * recheckEvery)
		api.stillOpen(t, "discovery was cut short")
		if asked := api.Asked(); len(asked) != 0 {
			t.Errorf("asked %+v about discovery", asked)
		}
	})
	t.Run("a write", func(t *testing.T) {
		reviews := &rechecktest.Reviews{}
		reviews.Allow(func(rechecktest.Review) bool { return false })
		api := newAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
			if reviews.Serve(w, r) {
				return
			}
			time.Sleep(5 * recheckEvery) // a slow admission webhook, say
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{}")
		})
		f := newFoyerWith(t, api, credentials{token: userToken},
			recheckedAPI{apiServer: api}.rechecking(t, recheckEvery))
		if got := f.request(t, http.MethodPost, "/k8s/api/v1/namespaces/shop/pods", strings.NewReader("{}"), nil); got.StatusCode != http.StatusOK {
			t.Errorf("a write in progress was answered %d", got.StatusCode)
		}
		if asked := reviews.Asked(); len(asked) != 0 {
			t.Errorf("asked %+v about a write", asked)
		}
	})
	t.Run("turned off", func(t *testing.T) {
		api := newRecheckedAPI(t)
		api.Allow(func(rechecktest.Review) bool { return false })
		f := newFoyerWith(t, api.apiServer, credentials{token: userToken}, api.rechecking(t, 0))
		f.open(t, "/k8s/api/v1/pods?watch=1")
		time.Sleep(5 * recheckEvery)
		api.stillOpen(t, "cut short with rechecks turned off")
		if asked := api.Asked(); len(asked) != 0 {
			t.Errorf("asked %+v with rechecks turned off", asked)
		}
	})
}

// Ten tabs on one list cost one question an interval, not ten: their checks fall within
// one decision's lifetime.
func TestTabsShareAnAnswer(t *testing.T) {
	api := newRecheckedAPI(t)
	every := 400 * time.Millisecond
	f := newFoyerWith(t, api.apiServer, credentials{token: userToken}, api.rechecking(t, every))
	for range 10 {
		f.open(t, "/k8s/api/v1/pods?watch=1")
	}
	api.askedAtLeast(t, 1)
	time.Sleep(every / 4)
	if asked := api.Asked(); len(asked) != 1 {
		t.Errorf("%d reviews for ten answers to one question, want 1", len(asked))
	}
}

// A question in progress does not hold up the end of a session.
func TestASlowReviewDoesNotHoldUpTheSessionCheck(t *testing.T) {
	api := newRecheckedAPI(t)
	asking := make(chan struct{}, 10)
	api.Instead(func(_ http.ResponseWriter, r *http.Request) {
		asking <- struct{}{}
		<-r.Context().Done()
	})
	s := &session{}
	o := api.rechecking(t, recheckEvery)
	f := newFoyerWith(t, api.apiServer, s.credentials(), frontOptions{config: func(c *testConfig) {
		o.config(c)
		c.SessionCheckInterval = checkEvery
	}})
	body := f.open(t, "/k8s/api/v1/pods?watch=1")
	closedWithin(t, asking, "nothing was asked")
	s.ended.Store(true)
	start := time.Now()
	readsAborted(t, body)
	if took := time.Since(start); took > within/2 {
		t.Errorf("the session's end took %v", took)
	}
	if cause := cutCause(t, f); cause != "session_ended" {
		t.Errorf("cut short for %q, want its session's end", cause)
	}
}

func cutCause(t *testing.T, f foyer) string {
	t.Helper()
	for _, l := range logLines(t, f.logs.String(), map[string]any{"msg": "response cut short"}) {
		cause, _ := l["cause"].(string)
		return cause
	}
	return ""
}
