//go:build e2e

package e2e

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// envoyDefaultTimeout is how long Envoy lets a request take when its route says nothing.
const envoyDefaultTimeout = 15 * time.Second

// envoyRoute sends every request by one of the fixture's own routes through Envoy
// (envoy-door.yaml), which are the recipe's but for one thing.
func envoyRoute(name string) http.RoundTripper {
	return spoofing{next: fx.envoyTransport, header: http.Header{"X-Fixture-Route": {name}}}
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

		By("keeping the session cookie from the application, which has no use for it")
		for _, path := range []string{"/", "/api/orders"} {
			Expect(string(alice.b.get(ctx, path).Body)).To(HaveSuffix("cookie=no\n"), path)
		}
		control := alice.b.by(envoyRoute("with-cookie"))
		Expect(string(control.get(ctx, "/api/orders").Body)).To(HaveSuffix("cookie=yes\n"),
			"the browser did send it: without this, the lines above prove nothing")
	})

	It("sends krm-foyer nothing when its certificate is not the one the policy asks for", func(ctx SpecContext) {
		ns := fx.namespace()
		fx.grant(ns, aliceK8sName, "configmaps", "list")
		alice := signInWith(ctx, fx.envoyBrowser(), alice)
		list := "/k8s/api/v1/namespaces/" + ns + "/configmaps"
		ask := func(route string) answer {
			return alice.b.by(envoyRoute(route)).get(ctx, list)
		}

		By("answering through a Service and a policy like the recipe's")
		eventually(ctx, func() int { return ask("verified").Code }).Should(Equal(http.StatusOK))

		for _, route := range []string{"wrong-name", "wrong-ca"} {
			By("refusing the same request, to the same pod, with the " + route)
			a := ask(route)
			Expect(a.Code).To(Equal(http.StatusServiceUnavailable), "%s", a.Body)
			assertNeverAudited(ctx, a.Marker)
		}
		Expect(ask("verified").Code).To(Equal(http.StatusOK), "the pod was there all along")
	})

	It("keeps streams and watches open for longer than Envoy would, which cuts them without the recipe's timeouts",
		func(ctx SpecContext) {
			ns := fx.namespace()
			fx.grant(ns, aliceK8sName, "configmaps", "get", "list", "watch")
			alice := signInWith(ctx, fx.envoyBrowser(), alice)
			control := alice
			control.b = alice.b.by(envoyRoute("without-timeouts"))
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
})

// docs/auth-check.md's recipe on Envoy Gateway, as the document has it
// (envoy-door.sh copies it out of the text): /admin is behind the login gate, in front of the
// application's file server, and /public is a domain backend that is told who the user is.
var _ = Describe("The SecurityPolicy recipe, on Envoy Gateway", Label("foyer"), func() {
	page := http.Header{"Sec-Fetch-Mode": {"navigate"}, "Sec-Fetch-Dest": {"document"}}
	script := http.Header{"Sec-Fetch-Mode": {"cors"}, "Sec-Fetch-Dest": {"empty"}}
	// with is several headers as one.
	with := func(headers ...http.Header) http.Header {
		all := http.Header{}
		for _, h := range headers {
			for k, v := range h {
				all[k] = v
			}
		}
		return all
	}

	DescribeTable("returns a signed-out visitor to the exact page after login",
		func(ctx SpecContext, target string) {
			b := fx.envoyBrowser()
			login, back := signInThroughGate(ctx, b, target)
			Expect(back).To(Equal(target))
			Expect(login.Query()).To(Equal(url.Values{"return_to": {target}}),
				"the gate's login link carries the page as one return_to, and nothing else")

			By("and the page load reaches the backend as the browser sent it, without its cookie")
			a := b.do(ctx, http.MethodGet, back, nil, page)
			Expect(a.Code).To(Equal(http.StatusOK), "%s", a.Body)
			Expect(string(a.Body)).To(Equal("workspaces-frontend request=" + target + " method=GET identity= cookie=no\n"))
		},
		pagesToReturnTo,
		Entry("with parameters named like the check's options", "/admin/edit?identity=true&redirect=no&cluster=other&name=x"),
	)

	It("keeps a page that looks like another host on this one", func(ctx SpecContext) {
		for _, target := range []string{
			"//evil.example/../admin/x", "/admin//evil.example", "/admin/..%2F%2Fevil.example", "/admin/%2F%2Fevil.example", "/admin/%5Cevil.example",
			"/admin/x?return_to=//evil.example", "/admin/x?return_to=https://evil.example",
		} {
			b := fx.envoyBrowser()
			// The whole URL, or the client would take the first for another host too.
			a := b.do(ctx, http.MethodGet, fx.foyerURL+target, nil, page)
			// Envoy may send the browser to the path it decoded first.
			for hops := 0; a.Code == http.StatusTemporaryRedirect && hops < 3; hops++ {
				to, err := url.Parse(fx.foyerURL)
				Expect(err).NotTo(HaveOccurred())
				to, err = to.Parse(a.Header.Get("Location"))
				Expect(err).NotTo(HaveOccurred())
				Expect(to.Scheme+"://"+to.Host).To(Equal(fx.foyerURL), target)
				a = b.do(ctx, http.MethodGet, to.String(), nil, page)
			}
			if a.Code == http.StatusOK {
				// What it decoded is not behind the gate: the file server's own path. One that
				// still is must not have got here signed out.
				Expect(string(a.Body)).To(HavePrefix("workspaces-frontend request=/"), target)
				Expect(string(a.Body)).NotTo(HavePrefix("workspaces-frontend request=/admin"), target)
				continue
			}
			Expect(a.Code).To(Equal(http.StatusFound), "%s: %s", target, a.Body)
			to, err := url.Parse(a.Header.Get("Location"))
			Expect(err).NotTo(HaveOccurred())
			Expect(to.Scheme+"://"+to.Host+to.Path).To(Equal(fx.foyerURL+"/auth/login"), target)
			Expect(to.Query()).To(HaveLen(1), target)
			Expect(to.Query().Get("return_to")).To(HavePrefix("/admin"), target)
		}
	})

	It("lets a write through with the session's CSRF proof, and never without", func(ctx SpecContext) {
		alice := signInWith(ctx, fx.envoyBrowser(), alice)
		origin := http.Header{"Origin": {fx.foyerURL}}
		for _, target := range []string{"/admin/save", "/public/vote"} {
			for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
				ok := alice.b.do(ctx, method, target, []byte(`{}`), alice.proof())
				Expect(ok.Code).To(Equal(http.StatusOK), "%s %s: %s", method, target, ok.Body)
				Expect(string(ok.Body)).To(ContainSubstring(" request="+target+" method="+method+" "), "as the browser sent it")

				for reason, header := range map[string][]http.Header{
					"CSRFProofRequired": {origin,
						// What a browser may claim, to have the write checked as a read.
						with(origin, http.Header{"X-Forwarded-Method": {"GET"}}),
						with(origin, http.Header{"X-Http-Method-Override": {"GET"}, "X-Original-Method": {"GET"}}),
						with(origin, http.Header{"X-Csrf-Token": {"guess"}})},
					"CrossOriginRequest": {
						with(alice.proof(), http.Header{"Origin": {"https://evil.example"}}),
						with(alice.proof(), http.Header{"Origin": {"https://evil.example"}, "X-Forwarded-Method": {"GET"}})},
				} {
					for _, h := range header {
						a := alice.b.do(ctx, method, target, []byte(`{}`), h)
						Expect(a.Code).To(Equal(http.StatusForbidden), "%s %s with %v: %s", method, target, h, a.Body)
						Expect(a.Header.Get("Krm-Foyer-Interruption")).To(Equal(reason), "%s %s with %v", method, target, h)
						Expect(string(a.Body)).NotTo(ContainSubstring("request="))
					}
				}
			}
		}

		By("answering a signed-out script, and any signed-out write, with the 401 it can act on")
		signedOut := fx.envoyBrowser()
		for _, a := range []answer{
			signedOut.do(ctx, http.MethodGet, "/admin/x", nil, script),
			signedOut.do(ctx, http.MethodPost, "/admin/x", []byte(`{}`), with(page, origin)),
			signedOut.do(ctx, http.MethodGet, "/public/whoami", nil, page),
		} {
			Expect(a.Code).To(Equal(http.StatusUnauthorized), "%s", a.Body)
			Expect(a.Header.Get("Krm-Foyer-Interruption")).To(Equal("Unauthorized"))
		}
	})

	It("tells a domain backend who the user is, as the API server says, whatever the browser forges", func(ctx SpecContext) {
		alice := signInWith(ctx, fx.envoyBrowser(), alice)
		who := alice.b.get(ctx, "/auth/whoami")
		Expect(who.Code).To(Equal(http.StatusOK), "%s", who.Body)
		var whoami checkIdentity
		Expect(json.Unmarshal(who.Body, &whoami)).To(Succeed())

		for name, forged := range map[string]http.Header{
			"nothing forged":       nil,
			"a forged identity":    {"Krm-Foyer-Identity": {forgedIdentity}},
			"two of them":          {"Krm-Foyer-Identity": {forgedIdentity, forgedIdentity}},
			"in lower case":        {"krm-foyer-identity": {forgedIdentity}},
			"asked for by options": {"Krm-Foyer-Identity": {forgedIdentity}, "X-Forwarded-Uri": {"/x?identity=true"}},
		} {
			a := alice.b.do(ctx, http.MethodGet, "/public/whoami?cluster=other&identity=no", nil, with(spoofedIdentity, forged))
			Expect(a.Code).To(Equal(http.StatusOK), "%s: %s", name, a.Body)
			got := regexp.MustCompile(`^workspaces-api request=\S+ method=GET identity=([A-Za-z0-9_-]+) cookie=no\n$`).FindSubmatch(a.Body)
			Expect(got).NotTo(BeNil(), "%s: the backend was given one identity, and no cookie: %s", name, a.Body)
			raw, err := base64.RawURLEncoding.DecodeString(string(got[1]))
			Expect(err).NotTo(HaveOccurred())
			var id checkIdentity
			Expect(json.Unmarshal(raw, &id)).To(Succeed())
			Expect(id.UserInfo).To(MatchJSON(whoami.UserInfo), "%s: exactly whom /auth/whoami names", name)
			Expect(string(id.UserInfo)).To(ContainSubstring(aliceK8sName))
			Expect(id.DisplayName).To(Equal("alice"))
			Expect(string(raw)).NotTo(MatchRegexp(jwtShape))

			By("and the pages' backend, whose check names nobody, is told nothing: " + name)
			a = alice.b.do(ctx, http.MethodGet, "/admin/?identity=true", nil, with(spoofedIdentity, forged))
			Expect(a.Code).To(Equal(http.StatusOK), "%s: %s", name, a.Body)
			Expect(string(a.Body)).To(Equal("workspaces-frontend request=/admin/?identity=true method=GET identity= cookie=no\n"))

			By("nor by a route that asks no check, to the same backend or another: " + name)
			for path, service := range map[string]string{"/api/whoami": "workspaces-api", "/app.js": "workspaces-frontend"} {
				a = alice.b.do(ctx, http.MethodGet, path, nil, with(spoofedIdentity, forged))
				Expect(a.Code).To(Equal(http.StatusOK), "%s: %s", name, a.Body)
				Expect(string(a.Body)).To(HavePrefix(service+" request="+path+" method=GET identity= "), name)
			}
		}

		By("refusing the session once it is signed out")
		out := alice.b.do(ctx, http.MethodPost, "/auth/logout", nil, alice.proof())
		Expect(out.Code).To(Equal(http.StatusNoContent))
		a := alice.b.do(ctx, http.MethodGet, "/public/whoami", nil, http.Header{"Krm-Foyer-Identity": {forgedIdentity}})
		Expect(a.Code).To(Equal(http.StatusUnauthorized), "%s", a.Body)
	})

	It("lets no one but the gateway reach the backend that believes the identity", func(ctx SpecContext) {
		alice := signInWith(ctx, fx.envoyBrowser(), alice)
		through := alice.b.get(ctx, "/public/whoami")
		Expect(through.Code).To(Equal(http.StatusOK), "%s", through.Body)
		Expect(string(through.Body)).To(HavePrefix("workspaces-api "))

		// From another pod of the cluster, naming itself whom it likes. curl's exit code is
		// printed, as a refusal is what this is about.
		directly := func(service string) string {
			return fx.kubectl("-n", "fixture", "exec", "deployment/hello-web", "--", "sh", "-c",
				`curl -sk -m 5 -H "Krm-Foyer-Identity: $2" "https://$1.krm-foyer.svc:8443/whoami"; echo "exit=$?"`,
				"sh", service, forgedIdentity)
		}
		By("reaching the file server, which no policy guards: that pod can ask, and a backend does believe it")
		Expect(directly("workspaces-frontend")).To(And(HavePrefix("workspaces-frontend "),
			ContainSubstring("identity="+forgedIdentity+" "), HaveSuffix("\nexit=0")))

		By("and not the domain backend: no connection (7), or no answer to one (28)")
		Expect(directly("workspaces-api")).To(MatchRegexp(`^exit=(7|28)$`))
	})

	It("lets nothing through while krm-foyer is down", func(ctx SpecContext) {
		alice := signInWith(ctx, fx.envoyBrowser(), alice)
		ask := func(target string) answer {
			return alice.b.do(ctx, http.MethodGet, target, nil, with(page, http.Header{"Krm-Foyer-Identity": {forgedIdentity}}))
		}
		targets := []string{"/admin/x", "/public/whoami"}
		for _, target := range targets {
			Expect(ask(target).Code).To(Equal(http.StatusOK), target)
		}

		By("stopping krm-foyer, and asking from before it is gone until well after")
		wanted, _ := fx.podsOf("krm-foyer")
		back := false
		start := func(ctx context.Context) {
			if !back {
				fx.replaceFoyer(ctx, "scale", "--replicas="+strconv.Itoa(wanted), "deployment/krm-foyer")
				back = true
			}
		}
		DeferCleanup(func(ctx SpecContext) { start(ctx) }, NodeTimeout(4*time.Minute))
		fx.kubectl("-n", fx.foyerNamespace, "scale", "--replicas=0", "deployment/krm-foyer")
		fx.kubectl("-n", fx.foyerNamespace, "wait", "--for=delete", "pod", "-l", "app.kubernetes.io/instance=krm-foyer", "--timeout=60s")
		refused := 0
		for until := time.Now().Add(5 * time.Second); time.Now().Before(until); time.Sleep(200 * time.Millisecond) {
			for _, target := range targets {
				a := ask(target)
				Expect(a.Code).To(BeNumerically(">=", 400), "%s: %s", target, a.Body)
				Expect(string(a.Body)).NotTo(ContainSubstring("request="), "the backend was reached")
				refused++
			}
		}
		Expect(refused).To(BeNumerically(">", 10))

		By("and letting the same browser through again once it is back")
		start(ctx)
		for _, target := range targets {
			eventually(ctx, func() int { return ask(target).Code }).Should(Equal(http.StatusOK), target)
		}
	}, SpecTimeout(4*time.Minute))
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

			By("and a domain backend gets their identity, which holds the name three times")
			a := b.get(ctx, identityAt)
			Expect(a.Code).To(Equal(http.StatusOK), "%s", a.Body)
			Expect(len(a.Body)).To(BeNumerically(">", 3400))
		},
		Entry("the nginx recipe", func() *browser { return fx.nginxBrowser() }, "/public/whoami"),
		Entry("the Traefik recipe", func() *browser { return fx.traefikBrowser() }, "/public/whoami"),
		Entry("the recipes on Envoy Gateway", func() *browser { return fx.envoyBrowser() }, "/public/whoami"),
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
