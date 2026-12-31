package recheck

import (
	"context"
	"crypto/x509"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"

	"github.com/ConfigButler/krm-foyer/internal/gate"
	"github.com/ConfigButler/krm-foyer/internal/kubeapi"
	"github.com/ConfigButler/krm-foyer/internal/recheck/rechecktest"
)

const (
	aliceToken = "alice-token-4f1c9a" //nolint:gosec // a marker to search for, not a credential
	bobToken   = "bob-token-7d2e0b"   //nolint:gosec // a marker to search for, not a credential
)

// clock is a clock the test moves.
type clock struct {
	mu sync.Mutex
	at time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

type fixture struct {
	*Checker
	*rechecktest.Reviews
	clock  *clock
	logs   *strings.Builder
	server kubeapi.Cluster
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	reviews := &rechecktest.Reviews{}
	api := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !reviews.Serve(w, r) {
			t.Errorf("the API server was sent %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	api.EnableHTTP2 = true
	api.StartTLS()
	t.Cleanup(api.Close)
	roots := x509.NewCertPool()
	roots.AddCert(api.Certificate())
	f := fixture{Reviews: reviews, clock: &clock{at: time.Unix(1_800_000_000, 0)}, logs: &strings.Builder{}}
	server, err := url.Parse(api.URL)
	if err != nil {
		t.Fatal(err)
	}
	f.server = kubeapi.Cluster{Server: *server}
	f.Checker, err = New(Config{
		RootCAs: roots, Interval: DefaultInterval, DecisionTTL: DefaultDecisionTTL, Now: f.clock.now,
		Logger: slog.New(slog.NewJSONHandler(f.logs, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f fixture) ask(t *testing.T, token string, q Question) error {
	t.Helper()
	return f.Ask(t.Context(), f.server, gate.Credential{Token: token, User: "alice@example.test"}, q)
}

// pods is the question about a list, or a watch, of the pods in namespace shop.
func pods() Question {
	return Question{Verbs: []string{"list", "watch"}, Attributes: authorizationv1.ResourceAttributes{
		Version: "v1", Resource: "pods", Namespace: "shop",
	}}
}

// The question goes to the API server with the user's own token, as it was put, and its
// answer is the API server's.
func TestTheAPIServerDecides(t *testing.T) {
	f := newFixture(t)
	q := Question{Verbs: []string{"get"}, Attributes: authorizationv1.ResourceAttributes{
		Group: "apps", Version: "v1", Resource: "deployments", Subresource: "scale", Namespace: "shop", Name: "web",
		FieldSelector: &authorizationv1.FieldSelectorAttributes{RawSelector: "a=b"},
		LabelSelector: &authorizationv1.LabelSelectorAttributes{RawSelector: "c=d"},
	}}
	if err := f.ask(t, aliceToken, q); err != nil {
		t.Errorf("allowed, and got %v", err)
	}
	asked := f.Asked()
	if len(asked) != 1 {
		t.Fatalf("%d reviews, want 1", len(asked))
	}
	got := asked[0]
	if got.Token != aliceToken || got.Verb != "get" || got.Group != "apps" || got.Version != "v1" || got.Resource != "deployments" ||
		got.Subresource != "scale" || got.Namespace != "shop" || got.Name != "web" ||
		got.FieldSelector == nil || got.FieldSelector.RawSelector != "a=b" || got.LabelSelector == nil || got.LabelSelector.RawSelector != "c=d" {
		t.Errorf("asked %+v", got)
	}

	f.Allow(func(rechecktest.Review) bool { return false })
	f.clock.advance(DefaultDecisionTTL)
	if err := f.ask(t, aliceToken, q); !errors.Is(err, ErrDenied) {
		t.Errorf("denied, and got %v", err)
	}
}

// Any one of the verbs is enough, and the second is only asked about when the first is
// not allowed.
func TestAnyVerbIsEnough(t *testing.T) {
	for allowed, reviews := range map[string]int{"list": 1, "watch": 2, "neither": 2} {
		f := newFixture(t)
		f.Allow(func(r rechecktest.Review) bool { return r.Verb == allowed })
		err := f.ask(t, aliceToken, pods())
		if (err == nil) != (allowed != "neither") {
			t.Errorf("%s allowed: %v", allowed, err)
		}
		if n := len(f.Asked()); n != reviews {
			t.Errorf("%s allowed: %d reviews, want %d", allowed, n, reviews)
		}
	}
}

// An answer is reused for exactly the same question of the same user at the same API
// server, and for the decision's lifetime alone.
func TestAnAnswerIsReusedForTheSameQuestionAlone(t *testing.T) {
	f := newFixture(t)
	for range 3 {
		if err := f.ask(t, aliceToken, pods()); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(f.Asked()); n != 1 {
		t.Fatalf("%d reviews for one question asked three times, want 1", n)
	}
	// From here on nobody may do anything, so an answer reused where it should not be is
	// an allow.
	f.Allow(func(rechecktest.Review) bool { return false })
	if err := f.ask(t, aliceToken, pods()); err != nil {
		t.Errorf("a recent answer was not reused: %v", err)
	}
	for what, change := range map[string]func(*authorizationv1.ResourceAttributes){
		"group":           func(a *authorizationv1.ResourceAttributes) { a.Group = "apps" },
		"version":         func(a *authorizationv1.ResourceAttributes) { a.Version = "v2" },
		"resource":        func(a *authorizationv1.ResourceAttributes) { a.Resource = "secrets" },
		"subresource":     func(a *authorizationv1.ResourceAttributes) { a.Subresource = "log" },
		"namespace":       func(a *authorizationv1.ResourceAttributes) { a.Namespace = "bank" },
		"every namespace": func(a *authorizationv1.ResourceAttributes) { a.Namespace = "" },
		"name":            func(a *authorizationv1.ResourceAttributes) { a.Name = "x" },
		"fields shifted":  func(a *authorizationv1.ResourceAttributes) { a.Resource, a.Namespace = "podsshop", "" },
		"field selector": func(a *authorizationv1.ResourceAttributes) {
			a.FieldSelector = &authorizationv1.FieldSelectorAttributes{RawSelector: "a=b"}
		},
		"label selector": func(a *authorizationv1.ResourceAttributes) {
			a.LabelSelector = &authorizationv1.LabelSelectorAttributes{RawSelector: "a=b"}
		},
	} {
		q := pods()
		change(&q.Attributes)
		if err := f.ask(t, aliceToken, q); !errors.Is(err, ErrDenied) {
			t.Errorf("another %s got the first question's answer: %v", what, err)
		}
	}
	get := pods()
	get.Verbs = []string{"get"}
	if err := f.ask(t, aliceToken, get); !errors.Is(err, ErrDenied) {
		t.Errorf("another verb got the first question's answer: %v", err)
	}
	if err := f.ask(t, bobToken, pods()); !errors.Is(err, ErrDenied) {
		t.Errorf("another user got the first one's answer: %v", err)
	}
	// A space in one field, which a path may hold encoded, does not reach into the next.
	f.Allow(func(r rechecktest.Review) bool { return r.Namespace == "shop" })
	for namespace, name := range map[string]string{"shop": "a b", "shop a": "b"} {
		q := pods()
		q.Attributes.Namespace, q.Attributes.Name = namespace, name
		if err := f.ask(t, bobToken, q); (err == nil) != (namespace == "shop") {
			t.Errorf("%q in %q: %v", name, namespace, err)
		}
	}
	f.Allow(func(rechecktest.Review) bool { return false })
	// Two names that are not UTF-8 are two questions, though JSON would write both alike.
	for _, name := range []string{"\xff", "\xfe"} {
		q := pods()
		q.Attributes.Name = name
		before := len(f.Asked())
		_ = f.ask(t, bobToken, q)
		if len(f.Asked()) == before {
			t.Errorf("the name %q got another's answer", name)
		}
	}

	f.clock.advance(DefaultDecisionTTL)
	if err := f.ask(t, aliceToken, pods()); !errors.Is(err, ErrDenied) {
		t.Errorf("an answer outlived the decision's lifetime: %v", err)
	}
}

// Two API servers never share an answer, though the token and the question are the same:
// whether they are two hosts, or two paths of one.
func TestTwoAPIServersNeverShareAnAnswer(t *testing.T) {
	f := newFixture(t)
	a, b := f.server, f.server
	a.Server.Path, b.Server.Path = "/clusters/team-a", "/clusters/team-b"
	cred := gate.Credential{Token: aliceToken}
	if err := f.Ask(t.Context(), a, cred, pods()); err != nil {
		t.Fatal(err)
	}
	f.Allow(func(rechecktest.Review) bool { return false })
	if err := f.Ask(t.Context(), b, cred, pods()); !errors.Is(err, ErrDenied) {
		t.Errorf("team-b answered with team-a's answer: %v", err)
	}
	if err := f.Ask(t.Context(), f.server, cred, pods()); !errors.Is(err, ErrDenied) {
		t.Errorf("the host itself answered with team-a's answer: %v", err)
	}
}

// An answer is as old as its question. The API server may have decided at the start of a
// slow review, so counting from its end would let access outlive the bound of docs/bounds.md
// by as long as the review took.
func TestAnAnswerAgesFromWhenItWasAsked(t *testing.T) {
	f := newFixture(t)
	f.Allow(func(rechecktest.Review) bool {
		f.clock.advance(DefaultDecisionTTL - time.Second) // decided, and then slow to arrive
		return true
	})
	if err := f.ask(t, aliceToken, pods()); err != nil {
		t.Fatal(err)
	}
	f.Allow(func(rechecktest.Review) bool { return false })
	if err := f.ask(t, aliceToken, pods()); err != nil {
		t.Errorf("not reused within its lifetime: %v", err)
	}
	f.clock.advance(time.Second)
	if err := f.ask(t, aliceToken, pods()); !errors.Is(err, ErrDenied) {
		t.Errorf("an answer asked for a whole lifetime ago was reused: %v", err)
	}
}

// A question asked by many at once is asked once, and whoever leaves meanwhile spoils it
// for nobody.
func TestAQuestionAskedAtOnceIsAskedOnce(t *testing.T) {
	f := newFixture(t)
	arrived, release := make(chan struct{}, 1), make(chan struct{})
	f.Allow(func(rechecktest.Review) bool {
		arrived <- struct{}{}
		<-release
		return true
	})
	first, leave := context.WithCancel(t.Context())
	left := make(chan error, 1)
	go func() { left <- f.Ask(first, f.server, gate.Credential{Token: aliceToken}, pods()) }()
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was asked")
	}
	answers := make(chan error, 10)
	for range cap(answers) {
		go func() { answers <- f.ask(t, aliceToken, pods()) }()
	}
	leave()
	select {
	case err := <-left:
		if err == nil {
			t.Error("the one who left was told yes")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the one who left was held until the answer came")
	}
	close(release)
	for range cap(answers) {
		if err := <-answers; err != nil {
			t.Errorf("one who stayed got %v", err)
		}
	}
	if n := len(f.Asked()); n != 1 {
		t.Errorf("%d reviews, want 1", n)
	}
}

// A review that fails, is refused, or does not come back is never an allow and never a
// denial, and the next check asks again. What it logs names the kind, not the API
// server's text or the token.
func TestAFailedReviewIsNoAnswer(t *testing.T) {
	redirected := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("a redirect was followed, with %q", r.Header.Get("Authorization"))
	}))
	defer redirected.Close()
	for name, tc := range map[string]struct {
		api  http.HandlerFunc
		logs string
	}{
		"failing":           {rechecktest.Status(http.StatusInternalServerError, "InternalError"), "status_500"},
		"reviews withdrawn": {rechecktest.Status(http.StatusForbidden, "Forbidden"), "system:basic-user"},
		"not JSON": {func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("<html>the-api-servers-own-text"))
		}, "could not check"},
		"an empty review": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		}, ""},
		"a redirect": {func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, redirected.URL, http.StatusTemporaryRedirect)
		}, "redirect"},
		"never answering": {func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, "deadline"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.timeout = 100 * time.Millisecond
			f.Instead(tc.api)
			err := f.ask(t, aliceToken, pods())
			if err == nil {
				t.Fatal("taken for an allow")
			}
			if name == "an empty review" { // an answer that allows nothing
				if !errors.Is(err, ErrDenied) {
					t.Errorf("got %v, want a denial", err)
				}
				return
			}
			if errors.Is(err, ErrDenied) || errors.Is(err, ErrTokenRefused) {
				t.Errorf("taken for the API server's no: %v", err)
			}
			if logs := f.logs.String(); !strings.Contains(logs, tc.logs) || strings.Contains(logs, aliceToken) ||
				strings.Contains(logs, "the-api-servers-own-text") {
				t.Errorf("logged %s", logs)
			}
			f.Instead(nil)
			if err := f.ask(t, aliceToken, pods()); err != nil {
				t.Errorf("a failure was reused: %v", err)
			}
		})
	}
}

// An API server whose authorizer failed says "not allowed" with an evaluation error. It
// would have answered the request itself with a 500, so it is no answer here either: not
// a denial, and never an allow. That holds for an explicit denial too: a webhook set to
// deny when it fails answers both. Another verb that is allowed still settles the question.
func TestAReviewTheAuthorizerCouldNotEvaluateIsNoAnswer(t *testing.T) {
	type status = authorizationv1.SubjectAccessReviewStatus
	failed := status{EvaluationError: "the-api-servers-own-text"}
	for name, tc := range map[string]struct {
		list, watch status
		want        string
	}{
		"both failed":                       {failed, failed, "no answer"},
		"list failed, watch not allowed":    {failed, status{}, "no answer"},
		"list not allowed, watch failed":    {status{}, failed, "no answer"},
		"list failed, watch allowed":        {failed, status{Allowed: true}, "yes"},
		"allowed, with an error beside it":  {status{Allowed: true, EvaluationError: "x"}, failed, "yes"},
		"both denied by failing":            {status{Denied: true, EvaluationError: "x"}, status{Denied: true, EvaluationError: "x"}, "no answer"},
		"one denied by failing":             {status{Denied: true, EvaluationError: "x"}, status{Denied: true}, "no answer"},
		"both denied":                       {status{Denied: true}, status{Denied: true}, "no"},
		"denied, though also allowed":       {status{Allowed: true, Denied: true}, status{}, "no"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.Answer(func(r rechecktest.Review) status {
				return map[string]status{"list": tc.list, "watch": tc.watch}[r.Verb]
			})
			err := f.ask(t, aliceToken, pods())
			got := "no answer"
			switch {
			case err == nil:
				got = "yes"
			case errors.Is(err, ErrDenied):
				got = "no"
			}
			if got != tc.want {
				t.Fatalf("%s (%v), want %s", got, err, tc.want)
			}
			if tc.want != "no answer" {
				return
			}
			if logs := f.logs.String(); !strings.Contains(logs, "could not check") || strings.Contains(logs, "the-api-servers-own-text") {
				t.Errorf("logged %s", logs)
			}
			f.Allow(func(rechecktest.Review) bool { return true })
			if err := f.ask(t, aliceToken, pods()); err != nil {
				t.Errorf("no answer was reused: %v", err)
			}
		})
	}
}

// A token the API server no longer takes is told apart from access that is gone: signing
// in again helps against the one and not the other.
func TestATokenNoLongerTaken(t *testing.T) {
	f := newFixture(t)
	f.Instead(rechecktest.Status(http.StatusUnauthorized, "Unauthorized"))
	if err := f.ask(t, aliceToken, pods()); !errors.Is(err, ErrTokenRefused) {
		t.Errorf("got %v", err)
	}
}

// Without a token nothing is asked: the review would be an anonymous user's.
func TestNoTokenIsNeverAsked(t *testing.T) {
	f := newFixture(t)
	if err := f.ask(t, "", pods()); err == nil {
		t.Error("allowed")
	}
	if n := len(f.Asked()); n != 0 {
		t.Errorf("%d reviews were sent without a token", n)
	}
}

func TestNewRefusesBadConfig(t *testing.T) {
	for name, cfg := range map[string]Config{
		"negative interval":           {Interval: -1, DecisionTTL: 1},
		"no decision lifetime":        {Interval: time.Second},
		"negative decision lifetime":  {Interval: time.Second, DecisionTTL: -1},
		"decisions outlive the check": {Interval: time.Second, DecisionTTL: 2 * time.Second},
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := New(Config{}); err != nil {
		t.Errorf("turned off: %v", err)
	}
}
