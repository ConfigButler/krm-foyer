package tokenwebhook

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ConfigButler/krm-foyer/internal/metrics"
	"github.com/ConfigButler/krm-foyer/internal/session"
)

// tokensFunc says how a token stands.
type tokensFunc func(context.Context, session.Token) session.Standing

func (f tokensFunc) Token(ctx context.Context, t session.Token) session.Standing { return f(ctx, t) }

func always(s session.Standing) tokensFunc {
	return func(context.Context, session.Token) session.Standing { return s }
}

// about is what an API server says of a token of jane's.
func about(change ...func(map[string]authorizationv1.ExtraValue)) map[string]authorizationv1.ExtraValue {
	extra := map[string]authorizationv1.ExtraValue{
		issuerKey: {"https://issuer.test"}, subjectKey: {"jane"}, clientKey: {"kubectl"}, issuedKey: {"1798800000"},
		credentialID: {"JTI=secret-jti"},
	}
	for _, c := range change {
		c(extra)
	}
	return extra
}

func question(t testing.TB, version string, extra map[string]authorizationv1.ExtraValue) string {
	t.Helper()
	body, err := json.Marshal(&authorizationv1.SubjectAccessReview{
		TypeMeta: metav1.TypeMeta{APIVersion: version, Kind: "SubjectAccessReview"},
		Spec: authorizationv1.SubjectAccessReviewSpec{User: "jane", Groups: []string{"team"}, Extra: extra,
			ResourceAttributes: &authorizationv1.ResourceAttributes{Verb: "get", Resource: "pods", Namespace: "default"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// answer reads w as an API server does, and checks what holds for every answer.
func answer(t testing.TB, w *httptest.ResponseRecorder) authorizationv1.SubjectAccessReview {
	t.Helper()
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("the answer is %d %s: an API server takes that for a webhook that fails", w.Code, w.Header().Get("Content-Type"))
	}
	var a authorizationv1.SubjectAccessReview
	dec := json.NewDecoder(w.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil || dec.More() {
		t.Fatalf("the answer does not parse: %v", err)
	}
	if a.Status.Allowed {
		t.Fatal("the answer is allowed")
	}
	if a.Kind != "SubjectAccessReview" || (a.APIVersion != v1 && a.APIVersion != v1beta1) {
		t.Fatalf("the answer is a %s %s", a.APIVersion, a.Kind)
	}
	return a
}

func ask(t testing.TB, h http.Handler, body string) authorizationv1.SubjectAccessReview {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, Path, strings.NewReader(body)))
	return answer(t, w)
}

func TestAnswers(t *testing.T) {
	for name, c := range map[string]struct {
		standing session.Standing
		denied   bool
		reason   string
	}{
		"open":        {session.TokenOpen, false, ""},
		"presumed":    {session.TokenPresumed, false, ""},
		"ended":       {session.TokenEnded, true, "you signed out"},
		"unaccounted": {session.TokenUnaccounted, true, "Sign in again"},
		"unknown":     {session.TokenUnknown, true, "Try again in a moment"},
		"no standing": {session.Standing(99), true, "cannot be read"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, version := range []string{v1, v1beta1} {
				var got session.Token
				h := New(Config{Tokens: tokensFunc(func(_ context.Context, asked session.Token) session.Standing { got = asked; return c.standing })})
				a := ask(t, h, question(t, version, about()))
				if a.Status.Denied != c.denied || !strings.Contains(a.Status.Reason, c.reason) || (a.Status.Reason == "") != (c.reason == "") {
					t.Errorf("the answer is %+v", a.Status)
				}
				if a.APIVersion != version {
					t.Errorf("a question of %s is answered as %s", version, a.APIVersion)
				}
				want := session.Token{Issuer: "https://issuer.test", Subject: "jane", Client: "kubectl", ID: "secret-jti", Issued: time.Unix(1798800000, 0)}
				if got != want {
					t.Errorf("asked about %+v, want %+v", got, want)
				}
			}
		})
	}
}

// Nobody has to be asked about a request without a token of a person: an administrator with a
// certificate, a node, a service account.
func TestNotAboutAToken(t *testing.T) {
	m := metrics.New()
	h := New(Config{Metrics: m, Tokens: tokensFunc(func(context.Context, session.Token) session.Standing {
		t.Error("the store was asked")
		return session.TokenEnded
	})})
	for name, extra := range map[string]map[string]authorizationv1.ExtraValue{
		"nothing":         nil,
		"a certificate":   {credentialID: {"X509SHA256=abc"}},
		"another token":   {credentialID: {"JTI=abc"}},
		"several":         {credentialID: {"JTI=abc", "JTI=def"}},
		"somebody else's": {"configbutler.ai/other": {"x"}, "example.com/configbutler.ai/token/issuer": {"x"}},
	} {
		if a := ask(t, h, question(t, v1, extra)); a.Status.Denied || a.Status.Reason != "" {
			t.Errorf("%s: %+v", name, a.Status)
		}
	}
	// A version to come, which says nothing of a token as far as anybody can see.
	if a := ask(t, h, question(t, "authorization.k8s.io/v2", nil)); a.Status.Denied {
		t.Errorf("a version to come: %+v", a.Status)
	}
	if text := scrape(t, m); !strings.Contains(text, `krm_foyer_token_webhook_answers_total{result="no_token"} 6`) ||
		!strings.Contains(text, "krm_foyer_token_webhook_answer_duration_seconds_count 6") {
		t.Errorf("the metrics do not count them:\n%s", text)
	}
}

func scrape(t *testing.T, m *metrics.Metrics) string {
	t.Helper()
	w := httptest.NewRecorder()
	m.Handler().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	return w.Body.String()
}

// What nobody can read is denied, says so in the log, and shows nothing of itself there.
func TestWhatCannotBeRead(t *testing.T) {
	set := func(key string, values ...string) func(map[string]authorizationv1.ExtraValue) {
		return func(extra map[string]authorizationv1.ExtraValue) { extra[key] = values }
	}
	drop := func(key string) func(map[string]authorizationv1.ExtraValue) {
		return func(extra map[string]authorizationv1.ExtraValue) { delete(extra, key) }
	}
	instead := func(key, other string) func(map[string]authorizationv1.ExtraValue) {
		return func(extra map[string]authorizationv1.ExtraValue) { extra[other] = extra[key]; delete(extra, key) }
	}
	valid := question(t, v1, about())
	bodies := map[string]string{
		"nothing": "", "no JSON": "secret-jti", "half": valid[:len(valid)-9], "two": valid + valid, "a list": "[" + valid + "]",
		"null": "null", "an empty object": "{}", "no spec": `{"apiVersion":"authorization.k8s.io/v1","kind":"SubjectAccessReview"}`,
		"another kind":      strings.Replace(valid, "SubjectAccessReview", "TokenReview", 1),
		"another version":   question(t, "authorization.k8s.io/v2", about()),
		"too long":          strings.Replace(valid, `"jane"`, `"`+strings.Repeat("jane", maxQuestion/4)+`"`, 1),
		"extra of a string": `{"apiVersion":"authorization.k8s.io/v1","kind":"SubjectAccessReview","spec":{"extra":{"` + issuerKey + `":"secret-jti"}}}`,
	}
	for name, change := range map[string]func(map[string]authorizationv1.ExtraValue){
		"two issuers":             set(issuerKey, "https://issuer.test", "https://other.test"),
		"the same issuer twice":   set(issuerKey, "https://issuer.test", "https://issuer.test"),
		"no value for the issuer": set(issuerKey),
		"an empty issuer":         set(issuerKey, ""),
		"no issuer":               drop(issuerKey),
		"the issuer in capitals":  instead(issuerKey, "ConfigButler.ai/token/Issuer"),
		"every key in capitals": func(extra map[string]authorizationv1.ExtraValue) {
			for key, values := range maps.Clone(extra) {
				delete(extra, key)
				extra[strings.ToUpper(key)] = values
			}
		},
		"an issuer more":           set("configbutler.ai/token/ISSUER", "https://other.test"),
		"no subject":               drop(subjectKey),
		"two subjects":             set(subjectKey, "jane", "joe"),
		"the subject in capitals":  instead(subjectKey, "configbutler.ai/token/Subject"),
		"two clients":              set(clientKey, "kubectl", "krm-foyer"),
		"the client in capitals":   instead(clientKey, "configbutler.ai/token/CLIENT"),
		"no time":                  drop(issuedKey),
		"an empty time":            set(issuedKey, ""),
		"a time with a fraction":   set(issuedKey, "1798800000.5"),
		"a time with a sign":       set(issuedKey, "+1798800000"),
		"a time with a space":      set(issuedKey, " 1798800000"),
		"a time in words":          set(issuedKey, "secret-jti"),
		"a time before any":        set(issuedKey, "-1"),
		"no time at all":           set(issuedKey, "0"),
		"a time after all":         set(issuedKey, "9223372036854775807"),
		"a time beyond 64 bits":    set(issuedKey, "92233720368547758070"),
		"two times":                set(issuedKey, "1798800000", "1798900000"),
		"two IDs":                  set(credentialID, "JTI=secret-jti", "JTI=other"),
		"no value for the ID":      set(credentialID),
		"an ID of a certificate":   set(credentialID, "X509SHA256=secret-jti"),
		"an empty ID":              set(credentialID, "JTI="),
		"an ID in lower case":      set(credentialID, "jti=secret-jti"),
		"the ID's key in capitals": instead(credentialID, "authentication.kubernetes.io/Credential-Id"),
		"an ID's key more":         set("authentication.kubernetes.io/CREDENTIAL-ID", "JTI=other"),
	} {
		bodies[name] = question(t, v1, about(change))
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			m := metrics.New()
			h := New(Config{Logger: slog.New(slog.NewTextHandler(&logs, nil)), Metrics: m, Tokens: tokensFunc(func(_ context.Context, asked session.Token) session.Standing {
				t.Errorf("it was read as %+v", asked)
				return session.TokenOpen
			})})
			a := ask(t, h, body)
			if !a.Status.Denied || a.Status.Reason != string(unreadable) {
				t.Errorf("the answer is %+v", a.Status)
			}
			for range 3 {
				ask(t, h, body)
			}
			if lines := strings.Count(logs.String(), "\n"); lines != 1 {
				t.Errorf("the log has %d lines about it, want one a minute:\n%s", lines, &logs)
			}
			for _, secret := range []string{"secret-jti", "jane", "https://", "kubectl", "X509"} {
				if strings.Contains(logs.String(), secret) {
					t.Errorf("the log holds %q:\n%s", secret, &logs)
				}
			}
			if !strings.Contains(scrape(t, m), `krm_foyer_token_webhook_answers_total{result="invalid"} 4`) {
				t.Error("the metrics do not count it")
			}
		})
	}
}

// What a token need not say: who it was issued to, and its jti.
func TestWhatMayBeMissing(t *testing.T) {
	var got session.Token
	h := New(Config{Tokens: tokensFunc(func(_ context.Context, asked session.Token) session.Standing { got = asked; return session.TokenOpen })})
	a := ask(t, h, question(t, v1, about(func(extra map[string]authorizationv1.ExtraValue) {
		delete(extra, clientKey)
		delete(extra, credentialID)
		extra["configbutler.ai/token/later"] = []string{"something", "new"}
	})))
	if a.Status.Denied || got != (session.Token{Issuer: "https://issuer.test", Subject: "jane", Issued: time.Unix(1798800000, 0)}) {
		t.Errorf("asked about %+v, and answered %+v", got, a.Status)
	}
}

func breaks(_ context.Context, tok session.Token) session.Standing { panic(tok) }

// Whatever happens while it is asked, there is an answer, and it is no yes.
func TestAlwaysAnAnswer(t *testing.T) {
	var logs bytes.Buffer
	h := New(Config{Logger: slog.New(slog.NewTextHandler(&logs, nil)), Tokens: tokensFunc(breaks)})
	ask(t, h, "no question") // what is wrong with others does not keep that out of the log
	for range 3 {
		if a := ask(t, h, question(t, v1, about())); !a.Status.Denied {
			t.Errorf("after a panic: %+v", a.Status)
		}
	}
	// The log says where it was, once a minute, and nothing of what was asked.
	if got := strings.Count(logs.String(), "tokenwebhook.breaks("); got != 1 {
		t.Errorf("the log says %d times where it was:\n%s", got, logs.String())
	}
	for _, secret := range []string{"secret-jti", "jane", "kubectl", "issuer.test"} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("%q is in the log:\n%s", secret, logs.String())
		}
	}
	h = New(Config{Tokens: always(session.TokenOpen)})
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		for _, path := range []string{"/", "/authorize/", "/k8s/api", "/healthz"} {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), method, path, nil))
			if a := answer(t, w); !a.Status.Denied {
				t.Errorf("%s %s without a question: %+v", method, path, a.Status)
			}
		}
	}
}

// A question that comes in slowly is answered in time all the same.
func TestASlowQuestion(t *testing.T) {
	srv := httptest.NewServer(New(Config{Tokens: always(session.TokenOpen)}))
	defer srv.Close()
	body, feed := io.Pipe()
	defer func() { _ = feed.Close() }()
	go func() { _, _ = io.WriteString(feed, `{"kind":`) }()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+Path, body)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	resp, err := srv.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var a authorizationv1.SubjectAccessReview
	if err := json.NewDecoder(resp.Body).Decode(&a); err != nil || !a.Status.Denied || a.Status.Allowed {
		t.Errorf("the answer is %+v, %v", a.Status, err)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("it took %v", took)
	}
}

// FuzzNeverAllowed: no question makes it say yes, nor anything an API server could take for
// one, and none goes unanswered.
func FuzzNeverAllowed(f *testing.F) {
	valid := question(f, v1, about())
	for _, body := range []string{
		valid, question(f, v1beta1, about()), question(f, "authorization.k8s.io/v2", about()), question(f, v1, nil), "", "{}", "null", valid[:40],
		strings.Replace(valid, `"status":{"allowed":false}`, `"status":{"allowed":true}`, 1),
		strings.Replace(valid, "https://issuer.test", `\",\"allowed\":true,\"x\":\"`, 1),
		strings.Replace(valid, v1, `authorization.k8s.io/v1\",\"status\":{\"allowed\":true}`, 1),
	} {
		f.Add(http.MethodPost, Path, body, 1)
	}
	f.Add(http.MethodGet, "/", "", 99)
	f.Fuzz(func(t *testing.T, method, path, body string, standing int) {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(body))
		r.Method, r.URL.Path = method, path
		asked := false
		h := New(Config{Tokens: tokensFunc(func(context.Context, session.Token) session.Standing { asked = true; return session.Standing(standing) })})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		// Not only as it parses: an API server may read a field twice, or in another case.
		if text := strings.ToLower(w.Body.String()); strings.Count(text, "allowed") != 1 || !strings.Contains(text, `"allowed":false`) {
			t.Fatalf("the answer is %s", text)
		}
		a := answer(t, w)
		says := session.Standing(standing) == session.TokenOpen || session.Standing(standing) == session.TokenPresumed
		if asked && a.Status.Denied == says {
			t.Errorf("standing %d, and the answer is %+v", standing, a.Status)
		}
		if !asked && !a.Status.Denied && strings.Contains(strings.ToLower(body), ours) {
			// A question that names our fields somewhere, such as in the name of an object. Only what
			// is in extra counts.
			var review struct {
				Spec struct{ Extra map[string]any }
			}
			if json.Unmarshal([]byte(body), &review) != nil {
				t.Errorf("no opinion on %q", body)
			}
			for key := range review.Spec.Extra {
				if strings.HasPrefix(strings.ToLower(key), ours) {
					t.Errorf("no opinion on %q", body)
				}
			}
		}
	})
}
