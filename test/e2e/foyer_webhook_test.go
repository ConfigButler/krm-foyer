//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/ConfigButler/krm-foyer/internal/session"
)

// refusedWithin is how soon after a sign-out an API server refuses a token: it keeps an answer
// for 5 seconds, and Kubernetes what it decided about an impersonation for 10
// (webhook-authorization-config.yaml, webhook.sh).
const refusedWithin = 15 * time.Second

// judge is an API server that asks krm-foyer whether a token was ended, and the krm-foyer it
// asks. That one is in front of it as well.
type judge struct {
	name string
	*cluster
	// release is the krm-foyer, transport the way to it, and webhook its webhook's address for
	// the suite. inside is the one for who is in the cluster: a host and a port.
	release         string
	transport       http.RoundTripper
	webhook, inside string
	// What a username starts with there: of a token for krm-foyer, and of one for kubectl.
	byBrowser, byKubectl string
	// api is where a browser finds this API server at krm-foyer, and target names it in a stream.
	api, target string
}

// judges are both. The names are known before the fixture is.
var judges = []string{"Kubernetes", "kcp"}

func judgeNamed(name string) judge {
	GinkgoHelper()
	node, _, err := net.SplitHostPort(fx.foyerAddr)
	Expect(err).NotTo(HaveOccurred())
	if name == "Kubernetes" {
		return judge{
			name: name, cluster: fx.cluster, release: "krm-foyer", transport: fx.client.Transport, webhook: net.JoinHostPort(node, "30458"),
			inside:    "krm-foyer-webhook.krm-foyer.svc:443",
			byBrowser: "oidc:", byKubectl: "kubectl:", api: "/k8s",
		}
	}
	Expect(fx.kcp).NotTo(BeNil(), "no kcp in the fixture; run task test-e2e-webhook")
	return judge{
		name: name, cluster: fx.kcp.acme, release: "krm-foyer-kcp", transport: fx.kcp.editorTransport, webhook: net.JoinHostPort(node, "30459"),
		inside:    "krm-foyer-kcp-webhook.krm-foyer.svc:8444",
		byBrowser: "acme:", byKubectl: "acme-kubectl:", api: "/k8s/clusters/" + fx.kcp.acme.name, target: "&target=" + fx.kcp.acme.name,
	}
}

// let gives people get, list and watch of ConfigMaps in a namespace of its own, with a browser
// and with kubectl. It returns the namespace.
func (j judge) let(emails ...string) (ns string) {
	GinkgoHelper()
	ns = j.namespace()
	var subjects []string
	for _, email := range emails {
		for _, prefix := range []string{j.byBrowser, j.byKubectl} {
			subjects = append(subjects, `{"apiGroup":"rbac.authorization.k8s.io","kind":"User","name":"`+prefix+email+`"}`)
		}
	}
	all := strings.Join(subjects, ",")
	j.kubectlApply(`{"apiVersion":"v1","kind":"List","items":[
		{"apiVersion":"rbac.authorization.k8s.io/v1","kind":"Role","metadata":{"name":"reader","namespace":"` + ns + `"},
		 "rules":[{"apiGroups":[""],"resources":["configmaps"],"verbs":["get","list","watch"]}]},
		{"apiVersion":"rbac.authorization.k8s.io/v1","kind":"RoleBinding","metadata":{"name":"reader","namespace":"` + ns + `"},
		 "roleRef":{"apiGroup":"rbac.authorization.k8s.io","kind":"Role","name":"reader"},"subjects":[` + all + `]}]}`)
	if j.workspace != "" {
		name := ns + "-may-enter"
		j.kubectlApply(`{"apiVersion":"rbac.authorization.k8s.io/v1","kind":"ClusterRoleBinding","metadata":{"name":"` + name + `"},
			"roleRef":{"apiGroup":"rbac.authorization.k8s.io","kind":"ClusterRole","name":"system:kcp:workspace:access"},"subjects":[` + all + `]}`)
		DeferCleanup(func() { j.kubectl("delete", "clusterrolebinding", name, "--ignore-not-found") })
	}
	return ns
}

// says is the API server's own answer to token, sent to it directly as somebody who has a copy
// would. It is about a ConfigMap that is not there: 404 says that the token is let in, and 403
// that it is not. Nobody asked for that one before, so it is not an answer that was kept.
func (j judge) says(ctx context.Context, token, ns string) answer {
	GinkgoHelper()
	return j.saysOf(ctx, token, ns, "none-"+randomID())
}

func (j judge) saysOf(ctx context.Context, token, ns, name string) answer {
	GinkgoHelper()
	return fx.directTo(ctx, j.cluster, token, http.MethodGet, configMapsOf(ns)+"/"+name, nil, nil)
}

// kept is a ConfigMap that is asked for again and again, so the API server answers from what it
// kept for as long as it does that.
const kept = "none-kept"

const (
	letIn   = http.StatusNotFound
	refused = http.StatusForbidden
)

// expect checks what the API server says to each of tokens, by the name of each.
func (j judge) expect(ctx context.Context, ns string, code int, tokens map[string]string) {
	GinkgoHelper()
	for name, token := range tokens {
		for _, a := range []answer{j.says(ctx, token, ns), j.saysOf(ctx, token, ns, kept)} {
			Expect(a.Code).To(Equal(code), "%s, %s: %s", j.name, name, a.Body)
		}
	}
}

// refuses waits until the API server refuses each of tokens, which has to be within
// refusedWithin of since, and returns how long after since it let one in for the last time.
func (j judge) refuses(ctx context.Context, ns string, since time.Time, tokens map[string]string) time.Duration {
	GinkgoHelper()
	var last time.Duration
	for name, token := range tokens {
		Eventually(func() int {
			at := time.Since(since)
			for _, a := range []answer{j.says(ctx, token, ns), j.saysOf(ctx, token, ns, kept)} {
				if a.Code != refused {
					last = max(last, at)
					return a.Code
				}
			}
			return refused
		}).WithContext(ctx).WithTimeout(max(time.Second, refusedWithin-time.Since(since))).WithPolling(200*time.Millisecond).
			Should(Equal(refused), "%s goes on to accept %s", j.name, name)
	}
	return last
}

// signIn signs email in at j's krm-foyer, in a browser of its own.
func (j judge) signIn(ctx context.Context, email, agent string) user {
	GinkgoHelper()
	u := signInAs(ctx, fx.browserVia(j.transport), email, agent)
	u.token = j.tokenOf(ctx, u)
	return u
}

// tokenOf is the token that u's session holds. No browser gets to see it: the suite opens the
// cookie with the deployment's own key.
func (j judge) tokenOf(ctx context.Context, u user) string {
	GinkgoHelper()
	raw, err := base64.StdEncoding.DecodeString(fx.kubectl("-n", fx.foyerNamespace, "get", "secret", j.release+"-session-keys",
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

// signedOut is when each person last signed out everywhere. For some seconds after it the API
// server refuses what kubectl gets for them.
var signedOut sync.Map

// kubectlToken is what a login plugin of kubectl gets for email. It waits until the API server
// takes that again, when an earlier spec signed them out just before.
func kubectlToken(ctx context.Context, email string) string {
	GinkgoHelper()
	if at, ok := signedOut.Load(email); ok {
		time.Sleep(time.Until(at.(time.Time).Add(7 * time.Second)))
	}
	return fx.login(ctx, email, cliClient, cliSecret)
}

// kubectlSignsIn signs email in with kubectl until the API server takes the token: for some
// seconds after signing out everywhere it does not. It returns how long after since that was.
func (j judge) kubectlSignsIn(ctx context.Context, email, ns string, since time.Time) (token string, after time.Duration) {
	GinkgoHelper()
	Eventually(func() int {
		after = time.Since(since)
		token = fx.login(ctx, email, cliClient, cliSecret)
		return j.says(ctx, token, ns).Code
	}).WithContext(ctx).WithTimeout(refusedWithin).WithPolling(500*time.Millisecond).Should(Equal(letIn), "kubectl cannot sign in again")
	return token, after
}

// signOutHere signs u out of this one session.
func signOutHere(ctx context.Context, u user) {
	GinkgoHelper()
	out := u.b.do(ctx, http.MethodPost, "/auth/logout", nil, u.proof())
	Expect(out.Code).To(Equal(http.StatusNoContent), "%s", out.Body)
}

func signOutEverywhere(ctx context.Context, u user) {
	GinkgoHelper()
	out := everywhere(ctx, u)
	signedOut.Store(u.name, time.Now())
	Expect(out.Code).To(Equal(http.StatusNoContent), "%s", out.Body)
}

// each is j at every pod of its krm-foyer: the same, with a webhook that is that pod's alone.
func (j judge) each(ctx context.Context) (pods []judge) {
	GinkgoHelper()
	for _, p := range fx.settled(ctx, j.release) {
		id := randomID()
		label := "krm-foyer.test/webhook-" + id
		DeferCleanup(func() {
			fx.kubectl("-n", fx.foyerNamespace, "delete", "service", "webhook-"+id)
			fx.kubectl("-n", fx.foyerNamespace, "label", "pods", "-l", label, label+"-")
		})
		fx.kubectl("-n", fx.foyerNamespace, "label", "pod", p.name, label+"=open")
		fx.kubectlApply(fmt.Sprintf(`
apiVersion: v1
kind: Service
metadata: {name: webhook-%s, namespace: %s}
spec: {type: NodePort, selector: {%s: open}, ports: [{port: 443, targetPort: webhook}]}
`, id, fx.foyerNamespace, label))
		node, _, err := net.SplitHostPort(j.webhook)
		Expect(err).NotTo(HaveOccurred())
		at := j
		at.webhook = net.JoinHostPort(node, fx.kubectl("-n", fx.foyerNamespace, "get", "service", "webhook-"+id, "-o", "jsonpath={.spec.ports[0].nodePort}"))
		eventually(ctx, func() error {
			c, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "tcp", at.webhook)
			if err == nil {
				_ = c.Close()
			}
			return err
		}).Should(Succeed())
		pods = append(pods, at)
	}
	return pods
}

// answered is how j's krm-foyer has answered the API server so far, by result.
func (j judge) answered(result string) float64 {
	GinkgoHelper()
	return fx.metricOf(j.release, `krm_foyer_token_webhook_answers_total{result="`+result+`"}`)
}

// webhookClient asks a webhook as the API server does, with a certificate of certDir's NAME.crt
// and NAME.key, or without one.
func webhookClient(certificate ...string) *http.Client {
	GinkgoHelper()
	config := fx.client.Transport.(*http.Transport).TLSClientConfig.Clone()
	config.ServerName = "krm-foyer-webhook.krm-foyer.svc"
	if len(certificate) > 0 {
		pair, err := tls.LoadX509KeyPair(filepath.Join(fx.dir, certificate[0]+".crt"), filepath.Join(fx.dir, certificate[0]+".key"))
		Expect(err).NotTo(HaveOccurred())
		// Whatever the server says it accepts: a client that leaves its certificate out because of
		// that is not refused for the certificate.
		config.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &pair, nil }
	}
	transport := &http.Transport{TLSClientConfig: config}
	DeferCleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: 10 * time.Second}
}

// webhookTimes is how many of the API server's questions were answered within each of its
// limits in seconds, by its own clock.
func webhookTimes() map[string]float64 {
	GinkgoHelper()
	times := map[string]float64{}
	for line := range strings.Lines(fx.kubectl("get", "--raw", "/metrics")) {
		_, le, found := strings.Cut(line, `le="`)
		if !found || !strings.HasPrefix(line, "apiserver_authorization_webhook_duration_seconds_bucket{") {
			continue
		}
		le, _, _ = strings.Cut(le, `"`)
		n, err := strconv.ParseFloat(strings.TrimSpace(line[strings.LastIndex(line, " ")+1:]), 64)
		Expect(err).NotTo(HaveOccurred(), line)
		times[le] += n
	}
	return times
}

// stopFoyer stops every pod of release, until the spec ends at the latest.
func (f *fixture) stopFoyer(ctx context.Context, release string, replicas int) {
	GinkgoHelper()
	DeferCleanup(func(ctx SpecContext) { f.startFoyer(ctx, release, replicas) }, NodeTimeout(3*time.Minute))
	f.kubectl("-n", f.foyerNamespace, "scale", "deployment/"+release, "--replicas=0")
	eventually(ctx, func() string {
		return f.kubectl("-n", f.foyerNamespace, "get", "pods", "-l", "app.kubernetes.io/instance="+release, "-o", "name")
	}).WithTimeout(time.Minute).Should(BeEmpty())
}

func (f *fixture) startFoyer(ctx context.Context, release string, replicas int) {
	GinkgoHelper()
	f.kubectl("-n", f.foyerNamespace, "scale", "deployment/"+release, fmt.Sprintf("--replicas=%d", replicas))
	f.settled(ctx, release)
	f.forgetGonePods()
}

// verdict is what krm-foyer answers an API server.
type verdict struct {
	Allowed bool   `json:"allowed"`
	Denied  bool   `json:"denied"`
	Reason  string `json:"reason"`
}

// question asks j's webhook about extra, as the API server would, and returns how long the
// answer took.
func (j judge) question(ctx context.Context, client *http.Client, extra map[string][]string) (verdict, time.Duration) {
	GinkgoHelper()
	body, err := json.Marshal(map[string]any{
		"apiVersion": "authorization.k8s.io/v1", "kind": "SubjectAccessReview",
		"spec": map[string]any{
			"user": "somebody", "groups": []string{"system:authenticated"}, "extra": extra,
			"resourceAttributes": map[string]string{"verb": "get", "resource": "configmaps", "namespace": "default"},
		},
	})
	Expect(err).NotTo(HaveOccurred())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+j.webhook+"/authorize", bytes.NewReader(body))
	Expect(err).NotTo(HaveOccurred())
	asked := time.Now()
	resp, err := client.Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	took := time.Since(asked)
	Expect(err).NotTo(HaveOccurred())
	Expect(resp.StatusCode).To(Equal(http.StatusOK), "%s", raw)
	var review struct {
		APIVersion string  `json:"apiVersion"`
		Kind       string  `json:"kind"`
		Status     verdict `json:"status"`
	}
	Expect(json.Unmarshal(raw, &review)).To(Succeed(), "%s", raw)
	Expect(review.APIVersion+" "+review.Kind).To(Equal("authorization.k8s.io/v1 SubjectAccessReview"), "%s", raw)
	Expect(review.Status.Allowed).To(BeFalse(), "K5: %s", raw)
	return review.Status, took
}

// extraOf is what the API servers say about token.
func extraOf(token string) map[string][]string {
	GinkgoHelper()
	claims := tokenClaims(token)
	return map[string][]string{
		"configbutler.ai/token/issuer":    {claims["iss"].(string)},
		"configbutler.ai/token/subject":   {claims["sub"].(string)},
		"configbutler.ai/token/client":    {claims["aud"].(string)},
		"configbutler.ai/token/issued-at": {fmt.Sprintf("%.0f", claims["iat"])},
		credentialIDKey:                   {"JTI=" + claims["jti"].(string)},
	}
}

// with is extra with one key more, or another value.
func with(extra map[string][]string, key string, values ...string) map[string][]string {
	extra = maps.Clone(extra)
	extra[key] = values
	return extra
}

// clientsOf is which other programs /auth/sessions says u is signed in with.
func clientsOf(ctx context.Context, u user) (clients []openProgram) {
	GinkgoHelper()
	a := u.b.do(ctx, http.MethodGet, "/auth/sessions", nil, http.Header{"Accept": {"application/json"}})
	Expect(a.Code).To(Equal(http.StatusOK), "%s", a.Body)
	var list struct {
		Clients *[]openProgram `json:"clients"`
	}
	Expect(a.decode(&list)).To(Succeed())
	Expect(list.Clients).NotTo(BeNil(), "no list of programs, as without the webhook: %s", a.Body)
	return *list.Clients
}

type openProgram struct {
	Name       string    `json:"name"`
	SignedInAt time.Time `json:"signedInAt"`
	LastUsedAt time.Time `json:"lastUsedAt"`
}

// Signing out ends the token at the API server too (docs/token-webhook.md), on Kubernetes and on
// kcp. K1 to K10 and A9 are the names these claims have in docs/token-webhook.md's table.
var _ = Describe("Ended tokens at the API server", Label("webhook"), Ordered, ContinueOnFailure, func() {
	const specTimeout = 4 * time.Minute

	BeforeAll(func(ctx SpecContext) {
		for _, name := range judges {
			j := judgeNamed(name)
			ns := j.let(alice)
			// The record of who signed out has to be older than a token that no session has.
			Eventually(func() int { return j.says(ctx, kubectlToken(ctx, alice), ns).Code }).WithContext(ctx).
				WithTimeout(time.Minute).WithPolling(time.Second).Should(Equal(letIn), "%s lets nobody in", name)
		}
	}, NodeTimeout(3*time.Minute))

	for _, name := range judges {
		Context("on "+name, func() {
			var j judge
			BeforeEach(func() { j = judgeNamed(name) })
			It("K1, K3: signing out everywhere ends every token of that person, kubectl's too, and nobody else's; signing in again works at once", func(ctx SpecContext) {
				ns := j.let(alice, bob)
				here, there := j.signIn(ctx, alice, firefoxAgent), j.signIn(ctx, alice, iphoneAgent)
				bobs := j.signIn(ctx, bob, firefoxAgent)
				used := map[string]string{"this browser's token": here.token, "another browser's": there.token, "kubectl's": kubectlToken(ctx, alice)}
				others := map[string]string{"bob's browser's": bobs.token, "bob's kubectl's": kubectlToken(ctx, bob)}
				j.expect(ctx, ns, letIn, used)
				j.expect(ctx, ns, letIn, others)
				all := maps.Clone(used)
				all["one of kubectl that nobody has used"] = kubectlToken(ctx, alice)
				open := there.open(ctx, configMapStream(ns)+j.target)
				open.until("synced")

				signOutEverywhere(ctx, here)
				out := time.Now()
				again := j.signIn(ctx, alice, firefoxAgent)
				a := again.b.get(ctx, j.api+configMapsOf(ns))
				Expect(a.Code).To(Equal(http.StatusOK), "%s", a.Body)
				j.expect(ctx, ns, letIn, map[string]string{"the new session's": again.token})

				j.refuses(ctx, ns, out, all)
				_, cut := open.end(refusedWithin)
				Expect(open.read.String()).NotTo(ContainSubstring("FORBIDDEN"), "a page is told that it may not, and not that it has signed out")
				if cut == nil {
					// Not krm-foyer's own look at the session ended it, but a refusal of the API server
					// that came before. Then the page is told.
					Expect(open.read.String()).To(ContainSubstring("UNAUTHENTICATED"), "ended cleanly, and without a reason")
				}
				token, _ := j.kubectlSignsIn(ctx, alice, ns, out)
				others["the new session's"], others["kubectl's new one"] = again.token, token
				// Longer than any answer is kept.
				for range 6 {
					j.expect(ctx, ns, refused, all)
					j.expect(ctx, ns, letIn, others)
					time.Sleep(2 * time.Second)
				}
				signOutEverywhere(ctx, again)
			}, SpecTimeout(specTimeout))

			It("K2: signing out of one session ends that session's token, and no other", func(ctx SpecContext) {
				ns := j.let(alice, bob)
				here, there := j.signIn(ctx, alice, firefoxAgent), j.signIn(ctx, alice, iphoneAgent)
				bobs := j.signIn(ctx, bob, firefoxAgent)
				others := map[string]string{"her other session's": there.token, "her kubectl's": kubectlToken(ctx, alice), "bob's": bobs.token}
				ends := map[string]string{"the session's": here.token}
				j.expect(ctx, ns, letIn, ends)
				j.expect(ctx, ns, letIn, others)
				signOutHere(ctx, here)
				j.refuses(ctx, ns, time.Now(), ends)
				for range 6 {
					j.expect(ctx, ns, refused, ends)
					j.expect(ctx, ns, letIn, others)
					time.Sleep(2 * time.Second)
				}
				signOutEverywhere(ctx, there)
			}, SpecTimeout(specTimeout))

			It("K1, measured: 20 people sign out everywhere, and each token is refused within 15 seconds", func(ctx SpecContext) {
				const people = 20
				emails := make([]string, people)
				for i := range emails {
					emails[i] = fmt.Sprintf("rehearsal-%03d@example.com", i+1)
				}
				ns := j.let(emails...)
				ends, back := make([]time.Duration, people), make([]time.Duration, people)
				inParallel(people, people, func(i int) {
					u := j.signIn(ctx, emails[i], firefoxAgent)
					tokens := map[string]string{"the session's": u.token, "kubectl's": kubectlToken(ctx, emails[i])}
					j.expect(ctx, ns, letIn, tokens)
					signOutEverywhere(ctx, u)
					out := time.Now()
					ends[i] = j.refuses(ctx, ns, out, tokens)
					_, back[i] = j.kubectlSignsIn(ctx, emails[i], ns, out)
				})
				AddReportEntry("K1 on "+j.name, fmt.Sprintf("after signing out everywhere, %d times: a token was accepted for at most %v (the middle one %v); kubectl could sign in again after %v (at most %v)",
					people, quantile(ends, 1), quantile(ends, 0.5), quantile(back, 0.5), quantile(back, 1)), ReportEntryVisibilityAlways)
			}, SpecTimeout(specTimeout))

			It("K4: the list shows kubectl, since when and last used, and nobody else's", func(ctx SpecContext) {
				ns := j.let(alice, bob)
				signOutEverywhere(ctx, j.signIn(ctx, alice, firefoxAgent))
				out := time.Now()
				signOutEverywhere(ctx, j.signIn(ctx, bob, firefoxAgent))
				alices, bobs := j.signIn(ctx, alice, firefoxAgent), j.signIn(ctx, bob, firefoxAgent)
				j.expect(ctx, ns, letIn, map[string]string{"a browser's": alices.token})
				Expect(clientsOf(ctx, alices)).To(BeEmpty(), "a browser's own session is not another program")
				token, _ := j.kubectlSignsIn(ctx, alice, ns, out)
				var list []openProgram
				eventually(ctx, func() []openProgram { list = clientsOf(ctx, alices); return list }).Should(HaveLen(1))
				Expect(list[0].Name).To(Equal(cliClient))
				Expect(list[0].SignedInAt.Unix()).To(BeNumerically("==", tokenClaims(token)["iat"]))
				Expect(list[0].LastUsedAt).To(BeTemporally("~", time.Now(), time.Minute))
				Expect(clientsOf(ctx, bobs)).To(BeEmpty())
				page := alices.b.do(ctx, http.MethodGet, "/auth/sessions", nil, http.Header{"Sec-Fetch-Dest": {"document"}})
				Expect(string(page.Body)).To(And(ContainSubstring("Other programs"), ContainSubstring(cliClient),
					Not(ContainSubstring(tokenClaims(token)["jti"].(string)))))
				signOutEverywhere(ctx, alices)
				Expect(clientsOf(ctx, j.signIn(ctx, alice, firefoxAgent))).To(BeEmpty())
			}, SpecTimeout(specTimeout))

			It("K5: it gives nobody anything: who has no role is refused as before, and no question gets a yes", func(ctx SpecContext) {
				ns := j.let(alice)
				bobs := kubectlToken(ctx, bob)
				open := j.answered("open") + j.answered("no_token")
				for range 3 {
					Expect(j.says(ctx, bobs, ns).Code).To(Equal(refused), "bob has no role here")
				}
				if j.workspace == "" {
					Expect(j.answered("open")+j.answered("no_token")).To(BeNumerically(">", open), "the webhook was not asked, so it was not what gave nothing")
				}
				client := webhookClient("webhook/api-server")
				good := extraOf(kubectlToken(ctx, alice))
				for about, extra := range map[string]map[string][]string{
					"alice": good, "nobody": nil, "an administrator": {"authentication.kubernetes.io/groups": {"system:masters"}},
					"yes": with(good, "configbutler.ai/token/allowed", "true"),
				} {
					v, _ := j.question(ctx, client, extra)
					Expect(v).To(Equal(verdict{}), "%s: no opinion", about)
				}
			}, SpecTimeout(specTimeout))

			It("Attack: an ended token stays ended whatever a question says beside it, and what no API server says is denied", func(ctx SpecContext) {
				alices := j.signIn(ctx, alice, firefoxAgent)
				token := kubectlToken(ctx, alice)
				signOutEverywhere(ctx, alices)
				client := webhookClient("webhook/api-server")
				ended, good := extraOf(token), extraOf(j.signIn(ctx, bob, firefoxAgent).token)
				Expect(first(j.question(ctx, client, good))).To(Equal(verdict{}))
				for what, extra := range map[string]map[string][]string{
					"as it is":                 ended,
					"another jti":              with(ended, credentialIDKey, "JTI="+randomID()),
					"no jti":                   with(ended, credentialIDKey),
					"bob's jti":                with(ended, credentialIDKey, good[credentialIDKey]...),
					"another client":           with(ended, "configbutler.ai/token/client", foyerClient),
					"two subjects":             with(good, "configbutler.ai/token/subject", good["configbutler.ai/token/subject"][0], ended["configbutler.ai/token/subject"][0]),
					"one key in upper case":    with(good, "configbutler.ai/token/Subject", ended["configbutler.ai/token/subject"]...),
					"a prefix in upper case":   {"ConfigButler.ai/token/issuer": good["configbutler.ai/token/issuer"]},
					"only an issuer":           {"configbutler.ai/token/issuer": good["configbutler.ai/token/issuer"]},
					"a time of issue to come":  with(ended, "configbutler.ai/token/issued-at", "+99999999999"),
					"a time of long ago":       with(with(good, credentialIDKey, "JTI="+randomID()), "configbutler.ai/token/issued-at", "1"),
					"a credential of two jtis": with(good, credentialIDKey, good[credentialIDKey][0], "JTI=x"),
				} {
					v, _ := j.question(ctx, client, extra)
					Expect(v.Denied).To(BeTrue(), "%s: %+v", what, v)
				}
			}, SpecTimeout(specTimeout))

			It("Attack, K8: only an API server can ask: not without a certificate, nor with one of another CA, nor on the public port", func(ctx SpecContext) {
				body := []byte(`{"apiVersion":"authorization.k8s.io/v1","kind":"SubjectAccessReview","spec":{}}`)
				for who, client := range map[string]*http.Client{
					"without a certificate":                      webhookClient(),
					"with one of the CA that signed krm-foyer's": webhookClient("tls/valkey"),
					"with the webhook's own":                     webhookClient("webhook/tls"),
				} {
					req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+j.webhook+"/authorize", bytes.NewReader(body))
					Expect(err).NotTo(HaveOccurred())
					resp, err := client.Do(req)
					if err == nil {
						_ = resp.Body.Close()
					}
					Expect(err).To(MatchError(Or(ContainSubstring("certificate required"), ContainSubstring("unknown certificate authority"), ContainSubstring("bad certificate"))), who)
				}
				By("from another pod, which reaches it")
				out, err := fx.probe(ctx, "fixture", "app=nobody", "sh", "-c",
					"nc -z -w 5 "+strings.Replace(j.inside, ":", " ", 1)+" && echo reached; wget -q -T 5 -O - --no-check-certificate --post-data '{}' https://"+j.inside+"/authorize")
				Expect(err).To(HaveOccurred(), "%s", out)
				Expect(out).To(And(ContainSubstring("reached"), Not(ContainSubstring("SubjectAccessReview"))))
				By("and on krm-foyer's public port it does not exist")
				public := fx.browserVia(j.transport).do(ctx, http.MethodPost, "/authorize", body, nil)
				Expect(public.Code).NotTo(Equal(http.StatusOK))
				Expect(string(public.Body)).NotTo(ContainSubstring("SubjectAccessReview"))
			}, SpecTimeout(specTimeout))

			It("Attack, A9: who may impersonate can make up what a token says, but not once their own token has ended, and nobody else can", func(ctx SpecContext) {
				ns := j.let(alice, bob)
				victim := "victim-" + randomID() + "@example.com"
				j.grant(ns, victim, "configmaps", "get")
				if j.workspace != "" {
					j.letIn(victim)
				}
				role := "impersonate-" + randomID()
				j.kubectlApply(`{"apiVersion":"v1","kind":"List","items":[
					{"apiVersion":"rbac.authorization.k8s.io/v1","kind":"ClusterRole","metadata":{"name":"` + role + `"},"rules":[
					 {"apiGroups":["","authentication.k8s.io"],"resources":["users","userextras/configbutler.ai/token/issuer","userextras/configbutler.ai/token/subject","userextras/configbutler.ai/token/issued-at"],"verbs":["impersonate"]}]},
					{"apiVersion":"rbac.authorization.k8s.io/v1","kind":"ClusterRoleBinding","metadata":{"name":"` + role + `"},
					 "roleRef":{"apiGroup":"rbac.authorization.k8s.io","kind":"ClusterRole","name":"` + role + `"},
					 "subjects":[{"apiGroup":"rbac.authorization.k8s.io","kind":"User","name":"` + j.byKubectl + alice + `"}]}]}`)
				DeferCleanup(func() { j.kubectl("delete", "clusterrole,clusterrolebinding", role, "--ignore-not-found") })

				// What was made up is about bob, who stays, or about a token that ended.
				bobs := j.signIn(ctx, bob, firefoxAgent)
				gone := j.signIn(ctx, bob, iphoneAgent)
				signOutHere(ctx, gone)
				as := func(token string, about ...string) answer {
					GinkgoHelper()
					h := http.Header{"Impersonate-User": {victim}}
					for _, t := range about {
						extra := extraOf(t)
						for _, key := range []string{"issuer", "subject", "issued-at"} {
							name := "Impersonate-Extra-Configbutler.ai%2ftoken%2f" + key
							h[name] = append(h[name], extra["configbutler.ai/token/"+key]...)
						}
					}
					return fx.directTo(ctx, j.cluster, token, http.MethodGet, configMapsOf(ns)+"/none-"+randomID(), nil, h)
				}
				alices := kubectlToken(ctx, alice)
				eventually(ctx, func() int { return as(alices).Code }).Should(Equal(letIn))
				Expect(as(alices, bobs.token).Code).To(Equal(letIn))
				Expect(as(alices, bobs.token, gone.token).Code).To(Equal(refused), "two tokens at once")
				Expect(as(bobs.token, bobs.token).Code).To(Equal(refused), "bob may not impersonate")
				Expect(as(bobs.token).Code).To(Equal(refused), "bob may not impersonate")

				signOutEverywhere(ctx, j.signIn(ctx, alice, firefoxAgent))
				out := time.Now()
				for what, about := range map[string][]string{"nobody's token": nil, "bob's, which goes on": {bobs.token}} {
					Eventually(func() int { return as(alices, about...).Code }).WithContext(ctx).
						WithTimeout(max(time.Second, refusedWithin-time.Since(out))).WithPolling(200*time.Millisecond).
						Should(Equal(refused), "alice's ended token impersonates with %s", what)
				}
				Consistently(func() int { return as(alices, bobs.token).Code }).WithContext(ctx).
					WithTimeout(6 * time.Second).WithPolling(500 * time.Millisecond).Should(Equal(refused))
			}, SpecTimeout(specTimeout))
		})
	}

	It("K7 on Kubernetes: with krm-foyer stopped an administrator restarts a deployment, people are refused, and both are well again after", func(ctx SpecContext) {
		j := judgeNamed("Kubernetes")
		ns := j.let(alice)
		token := kubectlToken(ctx, alice)
		tokens := map[string]string{"kubectl's": token}
		j.expect(ctx, ns, letIn, tokens)
		fx.kubectlApply(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"work","namespace":"` + ns + `"},"spec":{
			"selector":{"matchLabels":{"app":"work"}},"template":{"metadata":{"labels":{"app":"work"}},"spec":{
			"terminationGracePeriodSeconds":0,"containers":[{"name":"work","image":"` + busyboxImage + `","args":["sleep","3600"]}]}}}}`)
		fx.kubectl("-n", ns, "rollout", "status", "deployment/work", "--timeout=55s")
		fx.stopFoyer(ctx, j.release, 2)
		start := time.Now()
		fx.kubectl("-n", ns, "rollout", "restart", "deployment/work")
		fx.kubectl("-n", ns, "rollout", "status", "deployment/work", "--timeout=55s")
		took := time.Since(start)
		// Not 403: the API server could not find out (failurePolicy: Deny).
		Eventually(func() int { return j.saysOf(ctx, token, ns, kept).Code }).WithContext(ctx).
			WithTimeout(refusedWithin).WithPolling(500 * time.Millisecond).Should(Equal(http.StatusInternalServerError))
		Expect(j.says(ctx, token, ns).Code).To(Equal(http.StatusInternalServerError))
		AddReportEntry("K7 on Kubernetes", fmt.Sprintf("krm-foyer stopped: an administrator restarted a deployment in %v", took), ReportEntryVisibilityAlways)
		fx.startFoyer(ctx, j.release, 2)
		Eventually(func() int { return j.says(ctx, token, ns).Code }).WithContext(ctx).WithTimeout(30 * time.Second).WithPolling(time.Second).Should(Equal(letIn))
	}, SpecTimeout(specTimeout))

	It("K7 on kcp: with krm-foyer stopped administrators and people go on without a wait. Known limit: with an ended token too", func(ctx SpecContext) {
		j := judgeNamed("kcp")
		ns := j.let(alice)
		alices := j.signIn(ctx, alice, firefoxAgent)
		staying := map[string]string{"kubectl's": kubectlToken(ctx, alice)}
		ended := map[string]string{"the session's": alices.token}
		j.expect(ctx, ns, letIn, staying)
		signOutHere(ctx, alices)
		j.refuses(ctx, ns, time.Now(), ended)
		fx.stopFoyer(ctx, j.release, 1)
		var slowest time.Duration
		for range 15 {
			start := time.Now()
			j.kubectl("-n", ns, "create", "configmap", "made-"+randomID())
			slowest = max(slowest, time.Since(start))
			j.expect(ctx, ns, letIn, staying)
			time.Sleep(time.Second)
		}
		AddReportEntry("K7 on kcp", fmt.Sprintf("krm-foyer stopped: the slowest of 15 writes of an administrator took %v", slowest), ReportEntryVisibilityAlways)
		// kcp would wait 30 seconds for a webhook that does not take its connection.
		Expect(slowest).To(BeNumerically("<", 2*time.Second))
		// kcp asks RBAC when the webhook does not answer, and has no setting for it.
		Eventually(func() int { return j.says(ctx, alices.token, ns).Code }).WithContext(ctx).WithTimeout(refusedWithin).WithPolling(time.Second).Should(Equal(letIn))
		fx.startFoyer(ctx, j.release, 1)
		j.refuses(ctx, ns, time.Now(), ended)
	}, SpecTimeout(specTimeout))

	It("K10: what asking adds to a request is below 5 ms for 95 of 100", func(ctx SpecContext) {
		const people, each = 20, 50
		j := judgeNamed("Kubernetes")
		emails := make([]string, people)
		for i := range emails {
			emails[i] = fmt.Sprintf("rehearsal-%03d@example.com", i+1)
		}
		ns := j.let(emails...)
		tokens := make([]string, people)
		// Twenty people signing in at once are work for Dex, on the same machine: not in this.
		inParallel(people, 4, func(i int) { tokens[i] = kubectlToken(ctx, emails[i]) })
		measure := func(what string, times int) (quick float64) {
			GinkgoHelper()
			before := webhookTimes()
			inParallel(people, 4, func(i int) {
				for range times {
					j.expect(ctx, ns, letIn, map[string]string{"kubectl's": tokens[i]})
				}
			})
			asked := webhookTimes()
			for le, n := range before {
				asked[le] -= n
			}
			all := asked["+Inf"]
			Expect(all).To(BeNumerically(">=", people*times), "most requests were not asked about")
			quick = asked["0.005"] / all
			AddReportEntry("K10", fmt.Sprintf("%s: the API server asked %.0f times: %.1f %% were answered within 5 ms, %.1f %% within 25 ms",
				what, all, 100*quick, 100*asked["0.025"]/all), ReportEntryVisibilityAlways)
			return quick
		}
		// The first use of a token is written down, which Valkey puts on its disk.
		measure("the first use of each token", 1)
		Expect(measure("every later one", each)).To(BeNumerically(">=", 0.95))
	}, SpecTimeout(specTimeout))

	It("Valkey hanging, then down: every answer comes within a second, who was known goes on, nobody else, and what had ended stays ended; signed out meanwhile holds once it is back", func(ctx SpecContext) {
		client := webhookClient("webhook/api-server")
		j := judgeNamed("Kubernetes")
		kcp := judgeNamed("kcp")
		ns, kcpNS := j.let(alice, bob), kcp.let(alice)
		alices, leaving := j.signIn(ctx, alice, firefoxAgent), j.signIn(ctx, alice, iphoneAgent)
		gone, unseen := j.signIn(ctx, bob, firefoxAgent), kubectlToken(ctx, bob)
		signOutHere(ctx, gone)
		known := map[string]string{"a session's": alices.token, "kubectl's": kubectlToken(ctx, alice)}
		ended := map[string]string{"the one that ended": gone.token}
		// At every pod, as the API server may ask any.
		pods := j.each(ctx)
		for _, d := range pods {
			for _, token := range known {
				Expect(first(d.question(ctx, client, extraOf(token)))).To(Equal(verdict{}))
			}
			Expect(first(d.question(ctx, client, extraOf(gone.token))).Denied).To(BeTrue())
		}

		var slowest time.Duration
		look := func(how string) {
			GinkgoHelper()
			for _, d := range pods {
				for name, token := range known {
					v, took := d.question(ctx, client, extraOf(token))
					Expect(v).To(Equal(verdict{}), "%s, %s", how, name)
					slowest = max(slowest, took)
				}
				for _, token := range []string{gone.token, unseen} {
					v, took := d.question(ctx, client, extraOf(token))
					Expect(v.Denied).To(BeTrue(), how)
					slowest = max(slowest, took)
				}
			}
			start := time.Now()
			kcp.kubectl("-n", kcpNS, "get", "configmaps")
			Expect(time.Since(start)).To(BeNumerically("<", 3*time.Second), "%s: kcp's administrator waits", how)
		}
		fx.valkey("CLIENT", "PAUSE", "12000", "ALL")
		paused := time.Now()
		for time.Since(paused) < 9*time.Second {
			look("Valkey hangs")
		}
		time.Sleep(time.Until(paused.Add(12 * time.Second)))
		fx.stopValkey(ctx)
		look("Valkey is down")
		AddReportEntry("Valkey hanging and down", fmt.Sprintf("the slowest answer took %v", slowest), ReportEntryVisibilityAlways)
		Expect(slowest).To(BeNumerically("<", time.Second))
		j.expect(ctx, ns, refused, ended)
		j.expect(ctx, ns, refused, map[string]string{"one that nobody saw": unseen})

		By("signing out while it is down")
		Expect(everywhere(ctx, alices).Code).To(Equal(http.StatusServiceUnavailable))
		out := leaving.b.do(ctx, http.MethodPost, "/auth/logout", nil, leaving.proof())
		Expect(out.Code).To(Equal(http.StatusAccepted), "%s", out.Body)
		fx.startValkey(ctx)
		j.refuses(ctx, ns, time.Now(), map[string]string{"the one signed out of meanwhile": leaving.token})
		j.expect(ctx, ns, refused, ended)
		j.expect(ctx, ns, letIn, known)
		signOutEverywhere(ctx, alices)
		j.refuses(ctx, ns, time.Now(), known)
	}, SpecTimeout(6*time.Minute))

	It("krm-foyer killed right after a sign-out, every pod of it: what it confirmed holds", func(ctx SpecContext) {
		j := judgeNamed("Kubernetes")
		ns := j.let(alice, bob)
		alices, bobs := j.signIn(ctx, alice, firefoxAgent), j.signIn(ctx, bob, firefoxAgent)
		ended := map[string]string{"alice's session's": alices.token, "her kubectl's": kubectlToken(ctx, alice), "bob's session's": bobs.token}
		staying := map[string]string{"bob's kubectl's": kubectlToken(ctx, bob)}
		j.expect(ctx, ns, letIn, ended)
		j.expect(ctx, ns, letIn, staying)
		signOutEverywhere(ctx, alices)
		signOutHere(ctx, bobs)
		out := time.Now()
		fx.replaceFoyer(ctx, "delete", "pods", "-l", "app.kubernetes.io/instance=krm-foyer", "--grace-period=0", "--force")
		Eventually(func() int { return j.says(ctx, staying["bob's kubectl's"], ns).Code }).WithContext(ctx).
			WithTimeout(30 * time.Second).WithPolling(500 * time.Millisecond).Should(Equal(letIn))
		Expect(time.Since(out)).To(BeNumerically("<", 3*time.Minute))
		j.refuses(ctx, ns, out, ended) // the API server kept what it heard before
		for range 4 {
			j.expect(ctx, ns, refused, ended)
			time.Sleep(2 * time.Second)
		}
	}, SpecTimeout(specTimeout))

	It("Valkey with its data lost: everybody signs in again, kubectl too, and no ended token comes back", func(ctx SpecContext) {
		j := judgeNamed("Kubernetes")
		ns := j.let(alice, bob)
		leaving, staying := j.signIn(ctx, alice, firefoxAgent), j.signIn(ctx, bob, firefoxAgent)
		ended := map[string]string{"alice's session's": leaving.token, "her kubectl's": kubectlToken(ctx, alice)}
		lost := map[string]string{"bob's session's": staying.token, "his kubectl's": kubectlToken(ctx, bob)}
		j.expect(ctx, ns, letIn, ended)
		j.expect(ctx, ns, letIn, lost)
		signOutEverywhere(ctx, leaving)
		fx.valkey("FLUSHALL")
		flushed := time.Now()
		again := j.signIn(ctx, bob, firefoxAgent)
		Expect(again.b.get(ctx, j.api+configMapsOf(ns)).Code).To(Equal(http.StatusOK))
		j.refuses(ctx, ns, flushed, ended)
		j.refuses(ctx, ns, flushed, lost)
		token, _ := j.kubectlSignsIn(ctx, alice, ns, flushed)
		for range 6 {
			j.expect(ctx, ns, refused, ended)
			j.expect(ctx, ns, letIn, map[string]string{"alice's new one": token, "bob's new session's": again.token})
			time.Sleep(2 * time.Second)
		}
	}, SpecTimeout(specTimeout))

	It("a workspace of kcp whose logins say nothing for krm-foyer goes on, and no token is in krm-foyer's log", func(ctx SpecContext) {
		j := judgeNamed("kcp")
		u := j.signIn(ctx, alice, firefoxAgent)
		globex := fx.kcp.globex
		ns := globex.namespace()
		globex.letIn("globex:" + alice)
		globex.grant(ns, "globex:"+alice, "configmaps", "get")
		globex.answers(ctx, u.token, configMapsOf(ns)+"/none", letIn)
		signOutEverywhere(ctx, u)
		Consistently(func() int {
			return fx.directTo(ctx, globex, u.token, http.MethodGet, configMapsOf(ns)+"/none-"+randomID(), nil, nil).Code
		}).WithContext(ctx).WithTimeout(7 * time.Second).WithPolling(time.Second).Should(Equal(letIn))
		for _, release := range []string{"krm-foyer", "krm-foyer-kcp"} {
			log := fx.logsOf(fx.foyerNamespace, release)
			for _, secret := range []string{u.token, tokenClaims(u.token)["jti"].(string)} {
				Expect(log).NotTo(ContainSubstring(secret))
			}
		}
	}, SpecTimeout(specTimeout))
})

func first[A, B any](a A, _ B) A { return a }
