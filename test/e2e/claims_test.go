//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/ConfigButler/krm-foyer/internal/session"
)

// user is someone signed in to krm-foyer, who also holds their own Dex token for
// asking the API server directly.
type user struct {
	name    string
	b       *browser
	csrf    string
	token   string
	k8sName string
}

func signIn(ctx context.Context, email string) user {
	return signInWith(ctx, fx.browser(), email)
}

// signInBrief signs in to the brief krm-foyer, whose sessions end within a minute.
func signInBrief(ctx context.Context, email string) user {
	return signInWith(ctx, fx.briefBrowser(), email)
}

func signInWith(ctx context.Context, b *browser, email string) user {
	csrf := b.signedIn(ctx, email)
	return user{name: email, b: b, csrf: csrf, token: fx.login(ctx, email, foyerClient, foyerSecret), k8sName: "oidc:" + email}
}

// proof is what the user's own page sends with a mutation.
func (u user) proof() http.Header {
	return http.Header{"Origin": {fx.foyerURL}, "X-Csrf-Token": {u.csrf}}
}

// viaFoyer sends a request through krm-foyer with the user's session, with CSRF proof
// unless it is a read.
func (u user) viaFoyer(ctx context.Context, method, path string, body []byte, header http.Header) answer {
	h := http.Header{}
	if method != http.MethodGet && method != http.MethodHead {
		h = u.proof()
	}
	for k, v := range header {
		h[k] = v
	}
	return u.b.do(ctx, method, "/k8s"+path, body, h)
}

// compare asks the API server directly with the user's own token, then krm-foyer with
// the user's session, and expects the same answer.
func (u user) compare(ctx context.Context, method, path string, body []byte, header http.Header) (direct, via answer) {
	GinkgoHelper()
	direct = fx.directWith(ctx, u.token, method, path, body, header)
	via = u.viaFoyer(ctx, method, path, body, header)
	expectSame(method, path, direct, via)
	return direct, via
}

// expectSame expects one answer to a request from both the API server and krm-foyer: status,
// content type and body. If krm-foyer made any decision of its own, or changed what it passed
// on, they would differ. A JSON body is compared as JSON values (a watch is a stream of
// them), with what the API server generates afresh for each request set aside; see generated.
func expectSame(method, path string, direct, via answer) {
	GinkgoHelper()
	Expect(via.Code).To(Equal(direct.Code), "%s %s\ndirect: %s\nvia krm-foyer: %s", method, path, direct.Body, via.Body)
	Expect(via.Header.Get("Content-Type")).To(Equal(direct.Header.Get("Content-Type")), "%s %s", method, path)
	if direct.Header.Get("Content-Type") != "application/json" {
		Expect(via.Body).To(Equal(direct.Body), "%s %s: krm-foyer's body differs from the API server's", method, path)
		return
	}
	write := method != http.MethodGet && method != http.MethodHead
	d, v := jsonValues(direct.Body), jsonValues(via.Body)
	Expect(d).NotTo(BeEmpty(), "%s %s: the API server sent no body to compare", method, path)
	for _, x := range append(slices.Clone(d), v...) {
		generated(x, write)
	}
	Expect(v).To(Equal(d), "%s %s: krm-foyer's body differs from the API server's\ndirect: %s\nvia krm-foyer: %s",
		method, path, direct.Body, via.Body)
}

// jsonValues decodes every JSON value in body, in order.
func jsonValues(body []byte) []any {
	GinkgoHelper()
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var values []any
	for {
		var v any
		err := dec.Decode(&v)
		if errors.Is(err, io.EOF) {
			return values
		}
		Expect(err).NotTo(HaveOccurred(), "%s", body)
		values = append(values, v)
	}
}

// generated replaces, in a decoded body, the fields the API server fills in afresh
// for each request, so two answers to the same request can be compared. They are
// replaced rather than removed: a field krm-foyer dropped still shows as a difference.
//
//   - A list read has the store's current resourceVersion, which any write anywhere in
//     the cluster moves; leases renew every few seconds.
//   - A write creates a new object, or acts on one, at a new moment: uid,
//     creationTimestamp, resourceVersion and each managedFields time are new, and so is
//     the name when the request asked for a generateName.
//   - A SelfSubjectReview names the token it was asked with, and the suite's token and
//     the session's come from two logins. Its spec sets that aside itself; see reviewOf.
//
// Nothing else is set aside: every other field, in every item of a list and every
// event of a watch, must be equal.
func generated(v any, write bool) {
	obj, _ := v.(map[string]any)
	meta, _ := obj["metadata"].(map[string]any)
	if meta == nil {
		return
	}
	set := func(field string) {
		if _, ok := meta[field]; ok {
			meta[field] = "<generated>"
		}
	}
	if kind, _ := obj["kind"].(string); strings.HasSuffix(kind, "List") {
		set("resourceVersion")
		return
	}
	if !write {
		return
	}
	set("uid")
	set("creationTimestamp")
	set("resourceVersion")
	if _, ok := meta["generateName"]; ok {
		set("name")
	}
	managed, _ := meta["managedFields"].([]any)
	for _, m := range managed {
		if entry, ok := m.(map[string]any); ok {
			if _, ok := entry["time"]; ok {
				entry["time"] = "<generated>"
			}
		}
	}
}

// credentialIDKey is the extra in which Kubernetes says which token a user came with:
// "JTI=" and the token's jti claim, which Dex makes afresh for every token.
const credentialIDKey = "authentication.kubernetes.io/credential-id"

var credentialID = regexp.MustCompile(`^JTI=[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// issuedAtKey is the extra in which the fixture's API server and its kcp say when that token was
// issued (docs/token-webhook.md), in whole seconds.
const issuedAtKey = "configbutler.ai/token/issued-at"

// setAsideToken expects a decoded userInfo to name token, and no other: its ID, and when it was
// issued. Then it replaces both, so that the answers to two tokens of one user can be compared.
// Nothing else there differs from one sign-in to the next.
func setAsideToken(userInfo any, token string) {
	GinkgoHelper()
	claims := tokenClaims(token)
	jti, _ := claims["jti"].(string)
	iat, _ := claims["iat"].(float64)
	Expect("JTI=" + jti).To(MatchRegexp(credentialID.String()))
	Expect(iat).To(BeNumerically(">", 0))
	info, _ := userInfo.(map[string]any)
	extra, _ := info["extra"].(map[string]any)
	for key, want := range map[string]string{credentialIDKey: "JTI=" + jti, issuedAtKey: strconv.FormatInt(int64(iat), 10)} {
		Expect(extra[key]).To(Equal([]any{want}), "%s is not that of the token that was sent", key)
		extra[key] = "<this token's>"
	}
}

// reviewOf is an answer to a SelfSubjectReview that was asked with token, with what it says of
// that token alone set aside (setAsideToken).
func (a answer) reviewOf(token string) answer {
	GinkgoHelper()
	values := jsonValues(a.Body)
	Expect(values).To(HaveLen(1), "%s", a.Body)
	review, _ := values[0].(map[string]any)
	status, _ := review["status"].(map[string]any)
	setAsideToken(status["userInfo"], token)
	body, err := json.Marshal(review)
	Expect(err).NotTo(HaveOccurred())
	a.Body = body
	return a
}

// later is u with a token of their own that was issued in another second than their session's.
func (u user) later(ctx context.Context) user {
	GinkgoHelper()
	time.Sleep(time.Second)
	u.token = fx.login(ctx, u.name, foyerClient, foyerSecret)
	return u
}

// sessionToken is the token that u's session at release holds. No browser gets to see it: the
// suite opens the cookie with the deployment's own key.
func (u user) sessionToken(ctx context.Context, release string) string {
	GinkgoHelper()
	raw, err := base64.StdEncoding.DecodeString(fx.kubectl("-n", fx.foyerNamespace, "get", "secret", release+"-session-keys",
		"-o", "jsonpath={.data.session-keys}"))
	Expect(err).NotTo(HaveOccurred())
	keys, err := session.ParseKeys(raw)
	Expect(err).NotTo(HaveOccurred())
	m, err := session.New(session.Config{Keys: keys, Origin: fx.foyerURL, AbsoluteTimeout: 24 * time.Hour})
	Expect(err).NotTo(HaveOccurred())
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, fx.foyerURL, nil)
	Expect(err).NotTo(HaveOccurred())
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: u.b.cookie(sessionCookie)}) //nolint:gosec // a request cookie has no attributes
	s, err := m.Claimed(r)
	Expect(err).NotTo(HaveOccurred())
	fx.remember(s.IDToken)
	return s.IDToken
}

// assertAuditedCredential checks that the credential ID in userInfo, as the browser got
// it, is that of the token the API server audited for the request with marker.
func assertAuditedCredential(ctx SpecContext, marker string, userInfo []byte) {
	GinkgoHelper()
	var info struct {
		Extra map[string][]string `json:"extra"`
	}
	Expect(json.Unmarshal(userInfo, &info)).To(Succeed())
	var events []auditEvent
	eventually(ctx, func() []auditEvent { events = fx.audited(marker); return events }).Should(HaveLen(1))
	Expect(info.Extra[credentialIDKey]).To(HaveExactElements(MatchRegexp(credentialID.String())))
	Expect(info.Extra[credentialIDKey]).To(Equal(events[0].User.Extra[credentialIDKey]))
}

func configMap(name string) []byte {
	return fmt.Appendf(nil, `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":%q},"data":{"k":"v"}}`, name)
}

// credentialLeaks scans every response krm-foyer sent the suite, everything krm-foyer
// logged, the metrics of every pod, and all that Valkey holds, for credentials: anything shaped like a JWT (which covers the ID
// tokens krm-foyer holds and never showed the suite, and its own service-account
// token), every token the suite obtained, the client secrets, and every session cookie
// krm-foyer issued. A session cookie may appear only as the value of its own
// Set-Cookie, and even there it is scanned, as is what it decodes to: it holds the
// user's token sealed, never in the clear.
func (f *fixture) credentialLeaks() (leaks []string, responses int) {
	f.seenMu.Lock()
	seen := slices.Clone(f.seen)
	tokens := slices.Clone(f.tokens)
	f.seenMu.Unlock()

	secrets := map[string]string{foyerSecret: "the client secret", otherSecret: "another client's secret"}
	for _, t := range tokens {
		secrets[t] = "a token the suite obtained"
		if i := strings.LastIndexByte(t, '.'); i > 0 {
			secrets[t[i+1:]] = "a token's signature"
		}
	}
	var sessionIDs []string
	for _, r := range seen {
		for _, c := range cookiesSet(answer{Header: r.header}) {
			if c.Name == sessionCookie && c.Value != "" {
				sessionIDs = append(sessionIDs, c.Value)
			}
		}
	}
	credentials := func(where, text string) {
		if m := jwt.FindString(text); m != "" {
			leaks = append(leaks, fmt.Sprintf("%s: something shaped like a JWT (%.24s...)", where, m))
		}
		for s, what := range secrets {
			if strings.Contains(text, s) {
				leaks = append(leaks, where+": "+what)
			}
		}
	}
	check := func(where, text string) {
		credentials(where, text)
		for _, id := range sessionIDs {
			if strings.Contains(text, id) {
				leaks = append(leaks, where+": a session cookie")
			}
		}
	}
	for _, r := range seen {
		check("the body of "+r.target, string(r.body))
		for k, vs := range r.header {
			for _, v := range vs {
				if k == "Set-Cookie" {
					// The one place a session cookie belongs: as the value of the
					// cookie that issues it. Still no credential in it, sealed or not.
					if rest, ok := strings.CutPrefix(v, sessionCookie+"="); ok {
						var value string
						value, v, _ = strings.Cut(rest, ";")
						credentials("the session cookie set by "+r.target, value)
						raw, err := base64.RawURLEncoding.DecodeString(value)
						if value != "" && err != nil {
							leaks = append(leaks, "the session cookie set by "+r.target+" is not base64url")
						}
						credentials("the session cookie set by "+r.target+", decoded", string(raw))
					}
				}
				check(k+" of "+r.target, k+": "+v)
			}
		}
	}
	releases := []string{"krm-foyer", "krm-foyer-path"}
	if f.kcp != nil {
		releases = append(releases, "krm-foyer-kcp-site", "krm-foyer-kcp")
	}
	for _, release := range releases {
		check(release+"'s log", f.logsOf(f.foyerNamespace, release))
		for _, p := range f.settled(context.Background(), release) {
			check("the metrics of "+p.name, f.metricsOn(p.name))
		}
	}
	check("Valkey", f.valkeyDump())
	return leaks, len(seen)
}

// jwt matches a JWT: two base64url JSON segments and a signature.
var jwt = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]+`)
