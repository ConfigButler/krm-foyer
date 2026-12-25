//go:build e2e

package e2e

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/chromedp/chromedp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var (
	accessAnswer = regexp.MustCompile(`<strong id="answer">(.*?)</strong>`)
	accessRow    = regexp.MustCompile(`(?s)<tr><td><code>(.*?)</code></td><td>(.*?)</td><td>(.*?)</td></tr>`)
)

// canI is what /_foyer/access answers, and the page it answers with.
func canI(ctx context.Context, b *browser, q url.Values) (string, answer) {
	GinkgoHelper()
	a := b.get(ctx, "/_foyer/access?"+q.Encode())
	Expect(a.Code).To(Equal(http.StatusOK), "%s", a.Body)
	m := accessAnswer.FindSubmatch(a.Body)
	Expect(m).NotTo(BeNil(), "no answer on the page: %s", a.Body)
	return string(m[1]), a
}

// The page is worth having only if it is right: what it says must be what a request gets
// (docs/design.md, "What may I do"). krm-foyer's service account is cluster-admin, so a page
// that asked as anyone but the user would say yes to everything.
var _ = Describe("krm-foyer's access page", Label("foyer"), func() {
	question := func(verb, resource, ns, name string) url.Values {
		return url.Values{"verb": {verb}, "resource": {resource}, "namespace": {ns}, "name": {name}}
	}

	It("says what requests actually get, for every question, and follows a RoleBinding without a new login", func(ctx SpecContext) {
		ns := fx.namespace()
		fx.kubectl("-n", ns, "create", "configmap", "menu", "--from-literal=soup=leek")
		fx.kubectl("-n", ns, "create", "configmap", "hours", "--from-literal=open=never")
		revoke := fx.grant(ns, aliceK8sName, "configmaps", "get", "list")
		fx.kubectl("-n", ns, "create", "role", "one-menu", "--verb=patch", "--resource=configmaps", "--resource-name=menu")
		fx.kubectl("-n", ns, "create", "rolebinding", "one-menu", "--role=one-menu", "--user="+aliceK8sName)

		alice, bob := signIn(ctx, alice), signIn(ctx, bob)
		at := "/api/v1/namespaces/" + ns
		merge := http.Header{"Content-Type": {"application/merge-patch+json"}}
		type request struct {
			method, path string
			body         []byte
			header       http.Header
		}
		requests := []struct {
			question url.Values
			request
		}{
			{question("get", "configmaps", ns, "menu"), request{http.MethodGet, at + "/configmaps/menu", nil, nil}},
			{question("list", "configmaps", ns, ""), request{http.MethodGet, at + "/configmaps", nil, nil}},
			{question("list", "configmaps", "", ""), request{http.MethodGet, "/api/v1/configmaps", nil, nil}},
			{question("list", "secrets", ns, ""), request{http.MethodGet, at + "/secrets", nil, nil}},
			{question("list", "nodes", "", ""), request{http.MethodGet, "/api/v1/nodes", nil, nil}},
			{question("list", "notes.hello.krm-foyer.example", ns, ""), request{http.MethodGet, "/apis/hello.krm-foyer.example/v1/namespaces/" + ns + "/notes", nil, nil}},
			{question("create", "configmaps", ns, ""), request{http.MethodPost, at + "/configmaps?dryRun=All", configMap("new"), nil}},
			{question("patch", "configmaps", ns, "menu"), request{http.MethodPatch, at + "/configmaps/menu?dryRun=All", []byte(`{"data":{"a":"b"}}`), merge}},
			{question("patch", "configmaps", ns, "hours"), request{http.MethodPatch, at + "/configmaps/hours?dryRun=All", []byte(`{"data":{"a":"b"}}`), merge}},
			{question("delete", "configmaps", ns, "menu"), request{http.MethodDelete, at + "/configmaps/menu?dryRun=All", nil, nil}},
		}
		agree := func(u user) (yes int) {
			GinkgoHelper()
			for _, r := range requests {
				said, _ := canI(ctx, u.b, r.question)
				got := u.viaFoyer(ctx, r.method, r.path, r.body, r.header)
				if got.Code == http.StatusForbidden {
					Expect(said).To(Equal("No."), "%s: %s %s got a 403", u.name, r.method, r.path)
					continue
				}
				Expect(got.Code).To(BeNumerically("<", 300), "%s %s: %s", r.method, r.path, got.Body)
				Expect(said).To(Equal("Yes."), "%s: %s %s got a %d", u.name, r.method, r.path, got.Code)
				yes++
			}
			return yes
		}
		Expect(agree(alice)).To(Equal(3), "alice may get and list, and patch the menu")
		Expect(agree(bob)).To(BeZero(), "bob has nothing here; anything else is another identity's access")

		By("listing the same rules")
		rules := func(u user) (rows []string) {
			GinkgoHelper()
			a := u.b.get(ctx, "/_foyer/access?namespace="+ns)
			Expect(a.Code).To(Equal(http.StatusOK))
			assertAuditedAs(ctx, a.Marker, u.k8sName, http.StatusCreated)
			for _, m := range accessRow.FindAllSubmatch(a.Body, -1) {
				rows = append(rows, strings.TrimSpace(string(m[1])+": "+string(m[2])+" "+string(m[3])))
			}
			return rows
		}
		Expect(rules(alice)).To(ContainElements("configmaps: get, list", "configmaps: patch menu"))
		Expect(rules(bob)).NotTo(ContainElement(HavePrefix("configmaps")))

		By("the grant going away, with the same session")
		revoke()
		// RBAC's own cache takes a moment to follow.
		eventually(ctx, func() string { said, _ := canI(ctx, alice.b, requests[0].question); return said }).Should(Equal("No."))
		Expect(agree(alice)).To(Equal(1), "alice may still patch the menu")
		Expect(rules(alice)).NotTo(ContainElement(HavePrefix("configmaps: get")))
	})

	It("asks as the user, whatever the browser claims, and shows a person without a session where to sign in", func(ctx SpecContext) {
		alice := signIn(ctx, alice)
		// Without a namespace there is one review, and so one audit event to find.
		target := "/_foyer/access?" + question("list", "secrets", "", "").Encode()
		a := alice.b.do(ctx, http.MethodGet, target, nil, spoofedIdentity)
		Expect(string(accessAnswer.Find(a.Body))).To(ContainSubstring("No."), "%s", a.Body)
		assertAuditedAs(ctx, a.Marker, aliceK8sName, http.StatusCreated)

		a = fx.browser().do(ctx, http.MethodGet, target, nil, http.Header{"Sec-Fetch-Dest": {"document"}})
		Expect(a.Code).To(Equal(http.StatusUnauthorized))
		Expect(string(a.Body)).To(ContainSubstring("/auth/login?return_to="))
		assertNeverAudited(ctx, a.Marker)
	})

	It("answers for the cluster it is asked about, and for no other", func(ctx SpecContext) {
		ns := "e2e-" + randomID()
		for _, c := range []*cluster{fx.cluster, fx.other} {
			c.createNamespace(ns)
		}
		fx.other.grant(ns, aliceOtherName, "configmaps", "get")
		// The right name on the wrong cluster: worth nothing.
		fx.grant(ns, aliceOtherName, "configmaps", "get")
		alice := signInWith(ctx, fx.clustersBrowser(), alice)
		for c, want := range map[*cluster]string{fx.cluster: "No.", fx.other: "Yes."} {
			q := question("get", "configmaps", ns, "")
			q.Set("cluster", c.name)
			said, a := canI(ctx, alice.b, q)
			Expect(said).To(Equal(want), c.name)
			eventually(ctx, func() []auditEvent { return c.audited(a.Marker) }).ShouldNot(BeEmpty())
		}
		a := alice.b.get(ctx, "/_foyer/access?"+question("get", "configmaps", ns, "").Encode())
		Expect(a.Code).To(Equal(http.StatusBadRequest), "krm-foyer picked a cluster")
	})
})

// The page has no script, so its forms are plain ones under a policy that forbids nearly
// everything. This is a person using them.
var _ = Describe("The access page in a browser", Label("browser"), func() {
	It("answers what alice types into it", func(ctx SpecContext) {
		ns := fx.namespace()
		fx.grant(ns, aliceK8sName, "configmaps", "get", "list")
		tab := startBrowser(ctx)
		run(tab, chromedp.Navigate(fx.foyerURL+"/_foyer/access?namespace="+ns))
		run(tab, chromedp.WaitVisible(chromedp.CSS(`a[href^="/auth/login"]`)), chromedp.Click(chromedp.CSS(`a[href^="/auth/login"]`)))
		signInAtDex(tab, alice)

		// Back at the question she came with.
		run(tab, chromedp.WaitVisible(chromedp.ID("rules")))
		Expect(read(tab, chromedp.Text(chromedp.ID("rules")))).To(ContainSubstring("configmaps"))
		run(tab,
			chromedp.SetValue(chromedp.CSS(`input[name="verb"]`), "delete"),
			chromedp.SetValue(chromedp.CSS(`input[name="resource"]`), "configmaps"),
			chromedp.Click(chromedp.CSS(`form button`)),
			chromedp.WaitVisible(chromedp.ID("answer")),
		)
		Expect(read(tab, chromedp.Text(chromedp.ID("answer")))).To(Equal("No."))
		Expect(read(tab, chromedp.Text(chromedp.ID("question")))).To(ContainSubstring("delete configmaps in the core API group, in the namespace " + ns))
	}, NodeTimeout(2*time.Minute))
})
