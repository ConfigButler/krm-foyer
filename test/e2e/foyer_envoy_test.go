//go:build e2e

package e2e

import (
	"net/http"
	"net/url"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// envoyDefaultTimeout is how long Envoy lets a request take when its route says nothing.
const envoyDefaultTimeout = 15 * time.Second

// withoutTimeouts sends every request by the fixture's control route (envoy-door.yaml): the
// recipe's routes to krm-foyer, but for their timeouts.
type withoutTimeouts struct{ next http.RoundTripper }

func (t withoutTimeouts) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Fixture-Route", "without-timeouts")
	return t.next.RoundTrip(r)
}

// docs/ingress.md's Gateway API recipe, as the document has it (envoy-door.sh copies it out
// of the text), on Envoy Gateway, in front of the main krm-foyer.
var _ = Describe("The Gateway API recipe, on Envoy Gateway", Label("foyer"), func() {
	It("signs in, and sends each path to the service it belongs to", func(ctx SpecContext) {
		ns := fx.namespace()
		fx.grant(ns, aliceK8sName, "configmaps", "get", "list", "create")
		alice := signInWith(ctx, fx.envoyBrowser(), alice)

		By("reading and writing through /k8s as the user")
		list := "/k8s/api/v1/namespaces/" + ns + "/configmaps"
		created := alice.b.do(ctx, http.MethodPost, list, configMap("through-envoy"), alice.proof())
		Expect(created.Code).To(Equal(http.StatusCreated), "%s", created.Body)
		assertAuditedAs(ctx, created.Marker, aliceK8sName, http.StatusCreated)
		refused := alice.b.do(ctx, http.MethodPost, list, configMap("without-proof"),
			http.Header{"Origin": {fx.foyerURL}})
		Expect(refused.Code).To(Equal(http.StatusForbidden), "%s", refused.Body)
		Expect(refused.Header.Get("Krm-Foyer-Interruption")).To(Equal("CSRFProofRequired"))

		By("sending the application's paths to the application, by whole segments")
		for path, service := range map[string]string{
			"/api/orders": "workspaces-api", "/": "workspaces-frontend", "/app.js": "workspaces-frontend",
			"/streams": "workspaces-frontend", "/k8sfoo": "workspaces-frontend", "/authors": "workspaces-frontend",
		} {
			a := alice.b.get(ctx, path)
			Expect(a.Code).To(Equal(http.StatusOK), "%s: %s", path, a.Body)
			Expect(string(a.Body)).To(HavePrefix(service+" request="+path+" "), path)
		}

		By("keeping the session cookie from the file server, which has no use for it")
		Expect(string(alice.b.get(ctx, "/").Body)).To(HaveSuffix("cookie=no\n"))
		Expect(string(alice.b.get(ctx, "/api/orders").Body)).To(HaveSuffix("cookie=yes\n"),
			"the browser did send it: without this, the line above proves nothing")
	})

	It("keeps streams and watches open for longer than Envoy would, which cuts them without the recipe's timeouts",
		func(ctx SpecContext) {
			ns := fx.namespace()
			fx.grant(ns, aliceK8sName, "configmaps", "get", "list", "watch")
			alice := signInWith(ctx, fx.envoyBrowser(), alice)
			control := alice
			control.b = fx.browserVia(withoutTimeouts{fx.envoyTransport})
			control.b.jar = alice.b.jar
			watch := "/api/v1/namespaces/" + ns + "/configmaps?watch=1"

			opened := time.Now()
			kept, keptWatch := alice.open(ctx, configMapStream(ns)), alice.watch(ctx, watch)
			cut, cutWatch := control.open(ctx, configMapStream(ns)), control.watch(ctx, watch)
			for _, s := range []*stream{kept, keptWatch, cut, cutWatch} {
				Expect(s.resp.StatusCode).To(Equal(http.StatusOK))
			}
			kept.until("synced")
			cut.until("synced")
			// The namespace's own kube-root-ca.crt, which a watch starts with.
			Expect(keptWatch.event()).To(ContainSubstring("kube-root-ca.crt"))

			By("cutting both without timeouts, after Envoy's 15 seconds")
			for _, s := range []*stream{cut, cutWatch} {
				at, _ := s.end(envoyDefaultTimeout + 10*time.Second)
				Expect(at.Sub(opened)).To(BeNumerically("~", envoyDefaultTimeout, 4*time.Second))
			}

			By("and delivering a change on both with them, after that")
			time.Sleep(time.Until(opened.Add(envoyDefaultTimeout + 5*time.Second)))
			createConfigMaps(ns, "after-the-timeout")
			added := kept.until("added")
			Expect(added[len(added)-1].Object.Metadata.Name).To(Equal("after-the-timeout"))
			Expect(keptWatch.event()).To(ContainSubstring("after-the-timeout"))
		})

	// Envoy's external authorization, which Gateway API's experimental ExternalAuth filter is
	// modelled on, does not fit /auth/check (docs/ingress.md, "Envoy"). When /auth/check
	// learns to answer it, these specs fail, and the document is what to change with them.
	Context("with a page behind /auth/check", func() {
		It("sends a signed-out browser to the login, and forgets the page it asked for", func(ctx SpecContext) {
			a := fx.envoyBrowser().get(ctx, "/gated/edit?name=x")
			Expect(a.Code).To(Equal(http.StatusFound), "%s", a.Body)
			login, err := url.Parse(a.Header.Get("Location"))
			Expect(err).NotTo(HaveOccurred())
			Expect(login.Path).To(Equal("/auth/login"))
			Expect(login.Query().Get("return_to")).To(Equal("/"), "Envoy does not say which page it is asking about")
		})

		It("gives a signed-in browser an empty answer in place of the page", func(ctx SpecContext) {
			alice := signInWith(ctx, fx.envoyBrowser(), alice)
			a := alice.b.get(ctx, "/gated/")
			Expect(a.Code).To(Equal(http.StatusNoContent), "Envoy takes only a 200 for a yes, and passes on anything else")
			Expect(a.Body).To(BeEmpty())
		})

		It("refuses every write, with CSRF proof or without", func(ctx SpecContext) {
			alice := signInWith(ctx, fx.envoyBrowser(), alice)
			a := alice.b.do(ctx, http.MethodPost, "/gated/", []byte(`{}`), alice.proof())
			Expect(a.Code).To(Equal(http.StatusNotFound), "Envoy asks with the browser's own method, and the check is a GET")
			Expect(string(a.Body)).NotTo(ContainSubstring("workspaces-api"))
		})
	})
})

// A session cookie may be up to 3,800 bytes (docs/design.md, "Sessions"). Every ingress has
// a limit of its own on the headers of an answer, and nginx's default is lower than a login
// with a cookie that size needs.
var _ = Describe("A user with a large token", Label("foyer"), func() {
	DescribeTable("signs in, and is known, through",
		func(ctx SpecContext, through func() *browser, identityAt string) {
			b := through()
			user := signInWith(ctx, b, longToken)
			cookie := b.cookie("__Host-krm-foyer-session")
			Expect(len(cookie)).To(BeNumerically(">", 3500), "too small a cookie proves nothing; see long_name in start-cluster.sh")

			who := b.get(ctx, "/auth/whoami")
			Expect(who.Code).To(Equal(http.StatusOK), "%s", who.Body)
			Expect(string(who.Body)).To(ContainSubstring("oidc:" + user.name))

			if identityAt == "" {
				return
			}
			By("and a domain backend gets their identity, which holds the name three times")
			a := b.get(ctx, identityAt)
			Expect(a.Code).To(Equal(http.StatusOK), "%s", a.Body)
			Expect(len(a.Body)).To(BeNumerically(">", 3400))
		},
		Entry("the nginx recipe", func() *browser { return fx.nginxBrowser() }, "/public/whoami"),
		Entry("the Traefik recipe", func() *browser { return fx.frontDoorBrowser() }, "/public/whoami"),
		Entry("the Gateway API recipe on Envoy Gateway", func() *browser { return fx.envoyBrowser() }, ""),
	)

	// The identity repeats claims that the token has once, so it can be larger than the
	// cookie. krm-foyer-clusters shows one claim more than the main one, which is enough.
	It("is known to a backend behind nginx, with an identity larger than nginx's default allows", func(ctx SpecContext) {
		b := fx.browserVia(fx.clustersNginxTransport)
		b.signedIn(ctx, longToken)
		a := b.get(ctx, "/teams/e2e/whoami")
		Expect(a.Code).To(Equal(http.StatusOK), "%s", a.Body)
		Expect(len(a.Body)).To(BeNumerically(">", 4096), "too small an identity proves nothing")
	})
})
