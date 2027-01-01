package access

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/client-go/kubernetes/scheme"

	"github.com/ConfigButler/krm-foyer/internal/gate"
	"github.com/ConfigButler/krm-foyer/internal/interruption"
	"github.com/ConfigButler/krm-foyer/internal/kubeapi"
	"github.com/ConfigButler/krm-foyer/internal/pages"
	"github.com/ConfigButler/krm-foyer/internal/recheck/rechecktest"
)

const (
	userToken = "user-token-marker"
	rulesPath = "/apis/authorization.k8s.io/v1/selfsubjectrulesreviews"
)

// apiServer answers the two reviews the page asks for, and records everything it is sent.
type apiServer struct {
	*httptest.Server
	rechecktest.Reviews

	mu       sync.Mutex
	requests []*http.Request
	// asked are the namespaces of the rules reviews, and rules what answers them.
	asked   []string
	rules   authorizationv1.SubjectRulesReviewStatus
	instead http.HandlerFunc
}

func newAPIServer(t *testing.T) *apiServer {
	t.Helper()
	a := &apiServer{}
	a.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		a.requests = append(a.requests, r.Clone(context.Background()))
		rules, instead := a.rules, a.instead
		a.mu.Unlock()
		if a.Serve(w, r) {
			return
		}
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, rulesPath) {
			http.Error(w, "not a review", http.StatusNotFound)
			return
		}
		body, _ := io.ReadAll(r.Body)
		obj, _, err := scheme.Codecs.UniversalDeserializer().Decode(body, nil, nil)
		review, ok := obj.(*authorizationv1.SelfSubjectRulesReview)
		if err != nil || !ok {
			http.Error(w, "not a SelfSubjectRulesReview", http.StatusBadRequest)
			return
		}
		a.mu.Lock()
		a.asked = append(a.asked, review.Spec.Namespace)
		a.mu.Unlock()
		if instead != nil {
			instead(w, r)
			return
		}
		review.Status = rules
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(review)
	}))
	t.Cleanup(a.Close)
	return a
}

func (a *apiServer) received() []*http.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]*http.Request(nil), a.requests...)
}

type credentials struct {
	token   string
	refused *interruption.Interruption
}

func (c credentials) Token(*http.Request) (gate.Credential, *interruption.Interruption) {
	if c.refused != nil {
		return gate.Credential{}, c.refused
	}
	return gate.Credential{Token: c.token, User: "alice@example.com", Session: "s",
		Live: func(context.Context) gate.Cause { return "" }}, nil
}

// page serves the access page in front of a, at path of its URL, and logs into logs.
func page(t *testing.T, a *apiServer, path string, creds gate.Credentials, logs io.Writer) http.Handler {
	t.Helper()
	g, err := gate.New(gate.Config{Credentials: creds, Logger: slog.New(slog.NewTextHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	api, err := kubeapi.New(kubeapi.Config{Server: a.URL + path})
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(a.Certificate())
	h, err := New(Config{API: api, RootCAs: roots, Gate: g})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func open(t *testing.T, h http.Handler, query string, header http.Header) (int, http.Header, string) {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/_foyer/access?"+query, nil)
	for k, v := range header {
		r.Header[k] = v
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec.Code, rec.Header(), rec.Body.String()
}

var tags = regexp.MustCompile(`<[^>]*>|\s+`)

// words is what a person reads on a page: its text, on one line.
func words(body string) string {
	return strings.Join(strings.Fields(html.UnescapeString(tags.ReplaceAllString(body, " "))), " ")
}

func alicePage(t *testing.T, a *apiServer) http.Handler {
	return page(t, a, "", credentials{token: userToken}, io.Discard)
}

// Opened without a question, the page has the two forms and asks the API server nothing.
func TestThePageAsksNothingByItself(t *testing.T) {
	a := newAPIServer(t)
	code, header, body := open(t, alicePage(t, a), "", nil)
	if code != http.StatusOK || !strings.HasPrefix(header.Get("Content-Type"), "text/html") {
		t.Fatalf("%d %v", code, header)
	}
	if header.Get("Cache-Control") != "no-store" || header.Get("Content-Security-Policy") != pages.CSP {
		t.Errorf("the page has the headers %v", header)
	}
	if n := strings.Count(body, `<form method="get" action="/_foyer/access">`); n != 2 {
		t.Errorf("%d forms that GET this page, want 2", n)
	}
	if strings.Contains(body, `name="cluster"`) {
		t.Error("with one cluster, the page asks which")
	}
	if strings.Contains(strings.ToLower(body), "<script") {
		t.Error("the page has a script")
	}
	if n := len(a.received()); n != 0 {
		t.Errorf("%d requests reached the API server", n)
	}
}

// The rules of a namespace are the API server's, asked with the user's own token alone:
// one line for each resource, with the verbs of every rule about it together, and a rule
// about named objects kept apart from one about all of them.
func TestRules(t *testing.T) {
	a := newAPIServer(t)
	a.rules = authorizationv1.SubjectRulesReviewStatus{ResourceRules: []authorizationv1.ResourceRule{
		{Verbs: []string{"list", "get"}, APIGroups: []string{""}, Resources: []string{"configmaps", "pods/log"}},
		{Verbs: []string{"watch", "get"}, APIGroups: []string{""}, Resources: []string{"configmaps"}},
		{Verbs: []string{"update"}, APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: []string{"menu", "hours"}},
		{Verbs: []string{"*"}, APIGroups: []string{"hello.krm-foyer.example"}, Resources: []string{"notes"}},
		{Verbs: []string{"get"}, APIGroups: []string{"*"}, Resources: []string{"*"}},
		{Verbs: []string{"patch"}, APIGroups: []string{"apps"}, Resources: []string{"deployments/scale"}},
	}}
	code, _, body := open(t, alicePage(t, a), "namespace=shop", http.Header{
		"Authorization": {"Bearer other"}, "Impersonate-User": {"admin"}, "X-Remote-User": {"admin"}, "User-Agent": {"a-browser"},
	})
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	var rows []string
	for _, row := range regexp.MustCompile(`(?s)<tr>(.*?)</tr>`).FindAllStringSubmatch(body, -1) {
		rows = append(rows, words(row[1]))
	}
	want := []string{
		"Resource Verbs Only these names",
		"*.* get",
		"configmaps get, list, watch",
		"configmaps update hours, menu",
		"deployments.apps/scale patch",
		"notes.hello.krm-foyer.example *",
		"pods/log get, list",
	}
	if strings.Join(rows, "\n") != strings.Join(want, "\n") {
		t.Errorf("the table is\n%s\nwant\n%s", strings.Join(rows, "\n"), strings.Join(want, "\n"))
	}
	if strings.Contains(words(body), "not complete") {
		t.Error("a complete answer is called incomplete")
	}
	reqs := a.received()
	if len(reqs) != 1 || len(a.asked) != 1 || a.asked[0] != "shop" {
		t.Fatalf("%d requests, about the namespaces %v", len(reqs), a.asked)
	}
	if h := reqs[0].Header; h.Get("Authorization") != "Bearer "+userToken || h.Get("Impersonate-User") != "" || h.Get("X-Remote-User") != "" || h.Get("User-Agent") != "a-browser" {
		t.Errorf("the review was sent with %v", h)
	}
}

// Some authorizers cannot list rules, and the page says that the list is not the whole of
// it, also when there is nothing in it.
func TestIncompleteRulesAreSaidToBe(t *testing.T) {
	for name, tc := range map[string]struct {
		status authorizationv1.SubjectRulesReviewStatus
		want   []string
	}{
		"incomplete": {authorizationv1.SubjectRulesReviewStatus{Incomplete: true, EvaluationError: "webhook authorizer <does> not list",
			ResourceRules: []authorizationv1.ResourceRule{{Verbs: []string{"get"}, APIGroups: []string{""}, Resources: []string{"pods"}}}},
			[]string{"not complete", "webhook authorizer <does> not list"}},
		"incomplete and empty": {authorizationv1.SubjectRulesReviewStatus{Incomplete: true}, []string{"not complete", "named no rule"}},
		// RBAC reports a role it could not find this way, and leaves Incomplete out.
		"an error alone": {authorizationv1.SubjectRulesReviewStatus{EvaluationError: "role not found"}, []string{"not complete", "role not found"}},
		"nothing":        {authorizationv1.SubjectRulesReviewStatus{}, []string{"named no rule"}},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAPIServer(t)
			a.rules = tc.status
			_, _, body := open(t, alicePage(t, a), "namespace=shop", nil)
			for _, want := range tc.want {
				if !strings.Contains(words(body), want) {
					t.Errorf("the page does not say %q: %s", want, words(body))
				}
			}
			if name == "nothing" && strings.Contains(words(body), "not complete") {
				t.Error("an answer that is complete is called incomplete")
			}
		})
	}
}

// "Can I?" is one SelfSubjectAccessReview about exactly what the form says, and the page
// repeats the question as it was asked: a resource without its group is another resource.
func TestCanI(t *testing.T) {
	for query, want := range map[string]struct {
		asked authorizationv1.ResourceAttributes
		says  string
	}{
		"verb=list&resource=configmaps&namespace=shop&name=": {
			authorizationv1.ResourceAttributes{Verb: "list", Resource: "configmaps", Namespace: "shop"},
			"list configmaps in the core API group, in the namespace shop"},
		"verb=update&resource=notes.hello.krm-foyer.example&namespace=shop&name=menu": {
			authorizationv1.ResourceAttributes{Verb: "update", Group: "hello.krm-foyer.example", Resource: "notes", Namespace: "shop", Name: "menu"},
			"update notes in the API group hello.krm-foyer.example, named menu, in the namespace shop"},
		// RBAC's names are path segments: longer than a DNS name may be, and with other characters.
		"verb=get&resource=clusterroles.rbac.authorization.k8s.io&name=system:" + strings.Repeat("a", 300): {
			authorizationv1.ResourceAttributes{Verb: "get", Group: "rbac.authorization.k8s.io", Resource: "clusterroles", Name: "system:" + strings.Repeat("a", 300)},
			"named system:" + strings.Repeat("a", 300) + ", in the whole cluster"},
		"verb=get&resource=pods/log&namespace=shop": {
			authorizationv1.ResourceAttributes{Verb: "get", Resource: "pods", Subresource: "log", Namespace: "shop"},
			"get pods/log in the core API group, in the namespace shop"},
		"verb=patch&resource=deployments.apps/scale&namespace=shop": {
			authorizationv1.ResourceAttributes{Verb: "patch", Group: "apps", Resource: "deployments", Subresource: "scale", Namespace: "shop"},
			"patch deployments/scale in the API group apps, in the namespace shop"},
		"verb=watch&resource=nodes&namespace=": {
			authorizationv1.ResourceAttributes{Verb: "watch", Resource: "nodes"},
			"watch nodes in the core API group, in the whole cluster"},
	} {
		t.Run(query, func(t *testing.T) {
			for _, allowed := range []bool{true, false} {
				a := newAPIServer(t)
				a.Allow(func(rechecktest.Review) bool { return allowed })
				code, _, body := open(t, alicePage(t, a), query, nil)
				if code != http.StatusOK {
					t.Fatalf("%d %s", code, words(body))
				}
				asked := a.Asked()
				if len(asked) != 1 || asked[0].Token != userToken || asked[0].ResourceAttributes != want.asked {
					t.Fatalf("asked %+v, want %+v", asked, want.asked)
				}
				answer := "No. "
				if allowed {
					answer = "Yes. "
				}
				if !strings.Contains(words(body), answer) || !strings.Contains(words(body), want.says) {
					t.Errorf("allowed=%v: the page says %q", allowed, words(body))
				}
			}
		})
	}
}

// A yes is only ever the API server's yes. A denial wins over an allow, as it does for a
// request, and an authorizer that failed is no answer: not a yes and not a no, even when
// it is set to deny when it fails.
func TestCanIIsNeverAGuess(t *testing.T) {
	for name, tc := range map[string]struct {
		status  authorizationv1.SubjectAccessReviewStatus
		want    string
		mention string
	}{
		"allowed":            {authorizationv1.SubjectAccessReviewStatus{Allowed: true, Reason: `RBAC: allowed by "x"`}, "Yes.", `RBAC: allowed by "x"`},
		"allowed, one error": {authorizationv1.SubjectAccessReviewStatus{Allowed: true, EvaluationError: "e"}, "Yes.", ""},
		"denied and allowed": {authorizationv1.SubjectAccessReviewStatus{Allowed: true, Denied: true, Reason: "frozen"}, "No.", "frozen"},
		"denied by failing":  {authorizationv1.SubjectAccessReviewStatus{Denied: true, EvaluationError: "the webhook timed out"}, "Kubernetes could not tell.", "the webhook timed out"},
		"not evaluated":      {authorizationv1.SubjectAccessReviewStatus{EvaluationError: "the webhook <timed> out"}, "Kubernetes could not tell.", "the webhook <timed> out"},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAPIServer(t)
			a.Answer(func(rechecktest.Review) authorizationv1.SubjectAccessReviewStatus { return tc.status })
			_, _, body := open(t, alicePage(t, a), "verb=get&resource=pods&namespace=shop", nil)
			said := regexp.MustCompile(`(?s)<strong id="answer">(.*?)</strong>`).FindAllStringSubmatch(body, -1)
			if len(said) != 1 || said[0][1] != tc.want {
				t.Fatalf("the answer is %q, want %q", said, tc.want)
			}
			if !strings.Contains(words(body), tc.mention) {
				t.Errorf("the page does not mention %q", tc.mention)
			}
		})
	}
}

// What krm-foyer does not serve stays unserved whatever RBAC says, so a yes to it says so.
func TestCanISaysWhatKrmFoyerDoesNotServe(t *testing.T) {
	a := newAPIServer(t)
	for resource, unserved := range map[string]bool{
		"pods/exec": true, "pods/attach": true, "pods/portforward": true, "services/proxy": true, "pods/log": false, "pods": false,
	} {
		_, _, body := open(t, alicePage(t, a), url.Values{"verb": {"create"}, "resource": {resource}, "namespace": {"shop"}}.Encode(), nil)
		if got := strings.Contains(words(body), "krm-foyer does not serve this subresource"); got != unserved {
			t.Errorf("%s: says it is not served = %v", resource, got)
		}
	}
}

// A question that is not one is refused with a page that still holds the form, and the API
// server is not asked: nothing is guessed, and a value given twice is not chosen between.
func TestWhatIsNoQuestion(t *testing.T) {
	a := newAPIServer(t)
	h := alicePage(t, a)
	for _, query := range []string{
		"namespace=Shop", "namespace=a/b", "namespace=..", "namespace=shop&namespace=bank", "namespace=%zz", "namespace=" + strings.Repeat("a", 64),
		"verb=get", "resource=pods", "name=x", "verb=&resource=pods", "verb=get&resource=", "verb=get&verb=list&resource=pods",
		"verb=get&resource=pods&name=a&name=b", "verb=get&resource=a&resource=b",
		"verb=get&resource=Pods", "verb=get&resource=pods/log/x", "verb=get&resource=pods/", "verb=get&resource=/log", "verb=get&resource=.apps",
		"verb=get&resource=pods.", "verb=get&resource=po%20ds", "verb=GET&resource=pods", "verb=get%20list&resource=pods",
		"verb=get&resource=pods&name=a/b", "verb=get&resource=pods&name=..", "verb=get&resource=pods&name=a%25b",
		"cluster=team-a", "cluster=&namespace=shop",
	} {
		code, header, body := open(t, h, query, nil)
		if code != http.StatusBadRequest || !strings.HasPrefix(header.Get("Content-Type"), "text/html") || !strings.Contains(body, "<form") {
			t.Errorf("%s: %d %s", query, code, words(body))
		}
	}
	if n := len(a.received()); n != 0 {
		t.Errorf("%d requests reached the API server", n)
	}
}

// Whatever the query or the API server says is text on the page, never markup.
func TestNothingIsMarkup(t *testing.T) {
	const evil = `"><script>alert(1)</script>`
	a := newAPIServer(t)
	a.rules = authorizationv1.SubjectRulesReviewStatus{EvaluationError: evil, ResourceRules: []authorizationv1.ResourceRule{
		{Verbs: []string{evil}, APIGroups: []string{evil}, Resources: []string{evil}, ResourceNames: []string{evil}}}}
	a.Answer(func(rechecktest.Review) authorizationv1.SubjectAccessReviewStatus {
		return authorizationv1.SubjectAccessReviewStatus{Reason: evil, EvaluationError: evil}
	})
	h := alicePage(t, a)
	for _, q := range []url.Values{
		{"namespace": {evil}}, {"verb": {evil}, "resource": {evil}, "name": {evil}}, {"cluster": {evil}},
		{"namespace": {"shop"}, "verb": {"get"}, "resource": {"pods"}},
	} {
		if _, _, body := open(t, h, q.Encode(), nil); strings.Contains(body, "<script") {
			t.Errorf("%v: markup got into the page: %s", q, body)
		}
	}
	a.mu.Lock()
	a.instead = rechecktest.Status(http.StatusForbidden, evil)
	a.mu.Unlock()
	if _, _, body := open(t, h, "namespace=shop", nil); strings.Contains(body, "<script") {
		t.Errorf("markup got into the page: %s", body)
	}
}

// Without a session it is the 401 every route gives, a page for a person and a Status for
// code, and the API server hears nothing.
func TestSignedInUsersOnly(t *testing.T) {
	a := newAPIServer(t)
	for _, creds := range []credentials{{refused: interruption.NotSignedIn()}, {token: ""}} {
		h := page(t, a, "", creds, io.Discard)
		code, header, body := open(t, h, "namespace=shop", http.Header{"Sec-Fetch-Dest": {"document"}})
		if code != http.StatusUnauthorized || header.Get(interruption.Header) != "Unauthorized" ||
			!strings.Contains(html.UnescapeString(body), "/auth/login?return_to=%2F_foyer%2Faccess%3Fnamespace%3Dshop") {
			t.Errorf("a person gets %d %v %s", code, header, body)
		}
		if code, header, _ := open(t, h, "", nil); code != http.StatusUnauthorized || header.Get("Content-Type") != "application/json" {
			t.Errorf("code gets %d %v", code, header)
		}
	}
	if n := len(a.received()); n != 0 {
		t.Errorf("%d requests reached the API server without a session", n)
	}
}

// A review the API server refuses or fails is said to be one, with its status when it
// refused and a 503 when it failed. It is never a yes, never a no, never an empty list, and
// a redirect is not followed. No log line has the API server's text or the token.
func TestAReviewThatIsNotAnswered(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	t.Cleanup(other.Close)
	for name, tc := range map[string]struct {
		answer http.HandlerFunc
		code   int
	}{
		"token refused": {rechecktest.Status(http.StatusUnauthorized, "own-reason"), http.StatusUnauthorized},
		"forbidden":     {rechecktest.Status(http.StatusForbidden, "own-reason"), http.StatusForbidden},
		"failing":       {rechecktest.Status(http.StatusInternalServerError, "InternalError"), http.StatusServiceUnavailable},
		"redirected": {func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL+"/elsewhere", http.StatusTemporaryRedirect)
		}, http.StatusServiceUnavailable},
	} {
		for _, query := range []string{"namespace=shop", "verb=get&resource=pods"} {
			t.Run(name+" "+query, func(t *testing.T) {
				a := newAPIServer(t)
				a.instead = tc.answer
				a.Instead(tc.answer)
				var logs bytes.Buffer
				code, header, body := open(t, page(t, a, "", credentials{token: userToken}, &logs), query, nil)
				if code != tc.code {
					t.Errorf("%d, want %d: %s", code, tc.code, words(body))
				}
				for _, wrong := range []string{"Yes.", "No.", "named no rule", "<table"} {
					if strings.Contains(body, wrong) {
						t.Errorf("a review with no answer says %q", wrong)
					}
				}
				refused := tc.code < 500
				if refused && (!strings.Contains(body, "the-api-servers-own-text") || header.Get(interruption.Header) != "") {
					t.Errorf("a refusal is Kubernetes' own, in its words: %v %s", header, words(body))
				}
				if !refused && header.Get(interruption.Header) != "ServiceUnavailable" {
					t.Errorf("a failure is an interruption: %v", header)
				}
				if s := logs.String(); refused != strings.Contains(s, "by=kubernetes") || strings.Contains(s, "own-") || strings.Contains(s, userToken) {
					t.Errorf("the log says %s", s)
				}
				if strings.Contains(body, userToken) {
					t.Error("the page holds the token")
				}
			})
		}
	}
	if n := elsewhere.Load(); n != 0 {
		t.Errorf("a redirect was followed %d times", n)
	}
}

// The two reviews are two grants. An answer to the question stands when the list beside it is
// refused or fails, and the page says what is missing instead of showing an empty list.
func TestAnAnswerNeedsNoList(t *testing.T) {
	for name, tc := range map[string]struct {
		answer  http.HandlerFunc
		mention string
	}{
		"refused": {rechecktest.Status(http.StatusForbidden, "own-reason"), "the-api-servers-own-text"},
		"failing": {rechecktest.Status(http.StatusInternalServerError, "own-reason"), "could not say"},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAPIServer(t)
			a.instead = tc.answer
			var logs bytes.Buffer
			code, _, body := open(t, page(t, a, "", credentials{token: userToken}, &logs), "verb=get&resource=pods&namespace=shop", nil)
			if code != http.StatusOK || !strings.Contains(body, `<strong id="answer">Yes.</strong>`) {
				t.Errorf("%d without the answer: %s", code, words(body))
			}
			if !strings.Contains(words(body), "could not list") || !strings.Contains(words(body), tc.mention) {
				t.Errorf("the page does not say that the list is missing, and why: %s", words(body))
			}
			for _, wrong := range []string{"named no rule", "<table", "Nothing was asked", "refused to answer"} {
				if strings.Contains(body, wrong) {
					t.Errorf("the page says %q", wrong)
				}
			}
			if tc.mention == "could not say" && strings.Contains(body, "own-text") {
				t.Error("the page shows the text of a failure")
			}
			if s := logs.String(); s == "" || strings.Contains(s, "own-") || strings.Contains(s, userToken) {
				t.Errorf("the log says %q", s)
			}
		})
	}
}

// With several clusters, the page asks which, asks that one alone, and asks none when none
// it serves is named.
func TestSeveralClusters(t *testing.T) {
	a := newAPIServer(t)
	h := page(t, a, "/clusters/{cluster}", credentials{token: userToken}, io.Discard)
	code, _, body := open(t, h, "", nil)
	if code != http.StatusOK || strings.Count(body, `name="cluster"`) != 2 {
		t.Fatalf("%d, and %d forms ask which cluster", code, strings.Count(body, `name="cluster"`))
	}
	for query, want := range map[string]int{
		"namespace=shop": 400, "cluster=&namespace=shop": 400, "cluster=a&cluster=b&namespace=shop": 400, "verb=get&resource=pods": 400,
		"cluster=root:a&namespace=shop": 404, "cluster=..&namespace=shop": 404, "cluster=a%2Fb&verb=get&resource=pods": 404,
	} {
		if code, _, body := open(t, h, query, nil); code != want || !strings.Contains(body, "<form") {
			t.Errorf("%s: %d, want %d", query, code, want)
		}
	}
	if n := len(a.received()); n != 0 {
		t.Fatalf("%d requests reached an API server for no cluster", n)
	}
	code, _, body = open(t, h, "cluster=team-a&namespace=shop&verb=get&resource=pods", nil)
	if code != http.StatusOK || !strings.Contains(words(body), "in the namespace shop, on the cluster team-a") || !strings.Contains(body, `href="/auth/whoami?cluster=team-a"`) {
		t.Fatalf("%d %s", code, body)
	}
	reqs := a.received()
	if len(reqs) != 2 {
		t.Fatalf("%d requests, want the two reviews", len(reqs))
	}
	for _, r := range reqs {
		if !strings.HasPrefix(r.URL.Path, "/clusters/team-a/apis/authorization.k8s.io/v1/") {
			t.Errorf("a review went to %s", r.URL.Path)
		}
	}
}
