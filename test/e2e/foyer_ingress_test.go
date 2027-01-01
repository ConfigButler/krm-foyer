//go:build e2e

package e2e

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// spoofing sends every request to krm-foyer's name with header, and with host as its Host
// when that is set. Dex is asked as ever.
type spoofing struct {
	next   http.RoundTripper
	host   string
	header http.Header
}

func (t spoofing) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme+"://"+r.URL.Host != fx.foyerURL {
		return t.next.RoundTrip(r)
	}
	r = r.Clone(r.Context())
	for k, v := range t.header {
		r.Header[k] = v
	}
	if t.host != "" {
		r.Host = t.host
	}
	return t.next.RoundTrip(r)
}

// elsewhere is what a request can say, in every spelling, about the address it was sent to.
var elsewhere = http.Header{
	"X-Forwarded-Host":   {"evil.example"},
	"X-Forwarded-Proto":  {"http"},
	"X-Forwarded-Port":   {"80"},
	"X-Forwarded-Server": {"evil.example"},
	"X-Forwarded-Prefix": {"/evil"},
	"X-Original-Host":    {"evil.example"},
	"X-Original-Url":     {"https://evil.example/"},
	"X-Host":             {"evil.example"},
	"Forwarded":          {"for=192.0.2.1;host=evil.example;proto=http"},
}

// docs/ingress.md: an ingress in front of krm-foyer has to be transparent, and krm-foyer
// believes nothing it, or a browser behind it, says about its address. Through each ingress
// that has a recipe, and with none.
var _ = Describe("krm-foyer behind an ingress", Label("foyer"), func() {
	// Each entry is asked for when its spec runs: the fixture is not loaded before.
	ingresses := []TableEntry{
		Entry("nothing in front", func() http.RoundTripper { return fx.client.Transport }),
		Entry("Traefik", func() http.RoundTripper { return fx.frontDoorTransport }),
		Entry("nginx", func() http.RoundTripper { return fx.nginxTransport }),
		Entry("Envoy Gateway", func() http.RoundTripper { return fx.envoyTransport }),
	}

	DescribeTable("takes its redirect URI and CSRF origin from configuration, whatever the request says",
		func(ctx SpecContext, through func() http.RoundTripper) {
			ns := fx.namespace()
			fx.grant(ns, aliceK8sName, "configmaps", "create")
			list := "/k8s/api/v1/namespaces/" + ns + "/configmaps"
			redirectURI := fx.foyerURL + "/auth/callback"

			By("sending a whole login that claims another address back to the configured one")
			b := fx.browserVia(spoofing{next: through(), header: elsewhere})
			Expect(b.startLogin(ctx, "/").Query().Get("redirect_uri")).To(Equal(redirectURI))
			alice := signInWith(ctx, b, alice)

			By("accepting a write from the configured origin, and refusing one from the claimed address")
			ok := alice.b.do(ctx, http.MethodPost, list, configMap("from-the-origin"), alice.proof())
			Expect(ok.Code).To(Equal(http.StatusCreated), "%s", ok.Body)
			for _, origin := range []string{"https://evil.example", "http://evil.example", "http://evil.example:80"} {
				header := alice.proof()
				header.Set("Origin", origin)
				a := alice.b.do(ctx, http.MethodPost, list, configMap("from-elsewhere"), header)
				Expect(a.Code).To(Equal(http.StatusForbidden), "%s: %s", origin, a.Body)
				Expect(a.Header.Get("Krm-Foyer-Interruption")).To(Equal("CrossOriginRequest"), origin)
				assertNeverAudited(ctx, a.Marker)
			}

			By("and with another Host, either never reaching krm-foyer or getting the same answers")
			b = alice.b.by(spoofing{next: through(), host: "evil.example", header: elsewhere})
			login := b.get(ctx, "/auth/login?return_to=/")
			if login.Code == http.StatusFound {
				to, err := url.Parse(login.Header.Get("Location"))
				Expect(err).NotTo(HaveOccurred())
				Expect(to.Scheme + "://" + to.Host).To(Equal(fx.dexIssuer))
				Expect(to.Query().Get("redirect_uri")).To(Equal(redirectURI))
			} else {
				// The gateways route by host name, and have no route for this one.
				Expect(login.Code).To(Equal(http.StatusNotFound), "%s", login.Body)
			}
			header := alice.proof()
			header.Set("Origin", "https://evil.example")
			a := b.do(ctx, http.MethodPost, list, configMap("from-elsewhere"), header)
			Expect(a.Code).To(BeElementOf(http.StatusForbidden, http.StatusNotFound), "%s", a.Body)
			assertNeverAudited(ctx, a.Marker)
		}, ingresses)

	// An ingress that buffers keeps a small event until more of them fill its buffer, or the
	// response ends. So one event at a time, each of which has to arrive before the next.
	DescribeTable("delivers each event of a watch and of a stream when it happens",
		func(ctx SpecContext, through func() http.RoundTripper) {
			const promptly = 5 * time.Second
			ns := fx.namespace()
			fx.grant(ns, aliceK8sName, "configmaps", "get", "list", "watch")
			alice := signInWith(ctx, fx.browserVia(through()), alice)
			// An ingress may hold back the head of the answer too, until there is a body.
			opening, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			// Closing the response ends a read that would wait for ever, and fails its spec.
			arrives := func(s *stream, read func() string, name string) {
				GinkgoHelper()
				late := time.AfterFunc(promptly, func() { _ = s.resp.Body.Close() })
				defer late.Stop()
				Expect(read()).To(ContainSubstring(name))
			}

			watch := alice.watch(opening, "/api/v1/namespaces/"+ns+"/configmaps?watch=1")
			Expect(watch.resp.StatusCode).To(Equal(http.StatusOK))
			// The namespace's own, which a watch starts with.
			arrives(watch, watch.event, "kube-root-ca.crt")
			stream := alice.open(opening, configMapStream(ns))
			Expect(stream.resp.StatusCode).To(Equal(http.StatusOK))
			stream.until("synced")

			for i := range 3 {
				name := "one-at-a-time-" + strconv.Itoa(i)
				createConfigMaps(ns, name)
				arrives(watch, watch.event, name)
				arrives(stream, func() string {
					added := stream.until("added")
					return added[len(added)-1].Object.Metadata.Name
				}, name)
			}
		}, ingresses)
})
