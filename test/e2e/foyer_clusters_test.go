//go:build e2e

package e2e

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// How the krm-foyer that serves both API servers (foyer-clusters-values.yaml) is addressed:
// -api-path=/workspaces/{cluster}/data.
func inCluster(c *cluster, path string) string { return "/workspaces/" + c.name + "/data" + path }

func streamIn(c *cluster, ns string) string { return configMapStream(ns) + "&target=" + c.name }

// One krm-foyer in front of two real API servers behind one host (docs/clusters.md), which
// give the same token different usernames: e2e knows alice as oidc:<email>, and other as
// other:<email>. So an answer, an object or a decision from the wrong one always shows, and
// each audit log says which requests came to which.
var _ = Describe("krm-foyer with several clusters", Label("foyer"), func() {
	// both creates a namespace with one name on both clusters, with a ConfigMap "menu" in
	// it that says where it is.
	both := func() string {
		GinkgoHelper()
		ns := "e2e-" + randomID()
		for _, c := range []*cluster{fx.cluster, fx.other} {
			c.createNamespace(ns)
			c.kubectl("-n", ns, "create", "configmap", "menu", "--from-literal=text=on "+c.name)
		}
		return ns
	}
	expectAudited := func(ctx SpecContext, c *cluster, marker, username string, code int) {
		GinkgoHelper()
		var events []auditEvent
		eventually(ctx, func() []auditEvent { events = c.audited(marker); return events }).ShouldNot(BeEmpty(), "%s never saw it", c.name)
		for _, e := range events {
			Expect(e.User.Username).To(Equal(username), "%s: %s %s", c.name, e.Verb, e.RequestURI)
			Expect(e.ImpersonatedUser).To(BeNil())
			Expect(e.ResponseStatus.Code).To(Equal(code), "%s: %s %s", c.name, e.Verb, e.RequestURI)
		}
	}

	// The story docs/roadmap.md told under "The next step".
	It("ends what a user has open on the cluster they lost, and leaves the other alone", func(ctx SpecContext) {
		// The interval, the reuse of an answer, and a generous margin for the review and for
		// kubectl. At the defaults this is within a minute (docs/bounds.md).
		const within = 8 * time.Second
		type page struct {
			*cluster
			username     string
			revoke       func()
			live, native *stream
		}
		ns := both()
		alice := signInWith(ctx, fx.clustersBrowser(), alice)
		kept := &page{cluster: fx.cluster, username: aliceK8sName}
		lost := &page{cluster: fx.other, username: aliceOtherName}
		opened := time.Now()
		for _, p := range []*page{kept, lost} {
			p.revoke = p.grant(ns, p.username, "configmaps", "get", "list", "watch")
			p.live = alice.open(ctx, streamIn(p.cluster, ns))
			seen := p.live.until("synced")
			texts := []any{}
			for _, e := range seen {
				if e.Type == "added" && e.Object.Metadata.Name == "menu" {
					texts = append(texts, e.Object.Data["text"])
				}
			}
			Expect(texts).To(Equal([]any{"on " + p.name}), "another cluster's object in the stream")
			p.native = alice.open(ctx, fx.foyerURL+inCluster(p.cluster, "/api/v1/namespaces/"+ns+"/configmaps?watch=1&fieldSelector=metadata.name%3Dmenu"))
			Expect(p.native.resp.StatusCode).To(Equal(http.StatusOK))
			Expect(p.native.event()).To(ContainSubstring("on " + p.name))
		}

		By("all four outliving several checks, and each change reaching its own cluster's two")
		time.Sleep(time.Until(opened.Add(6 * time.Second)))
		change := func(p *page, text string) {
			GinkgoHelper()
			p.kubectl("-n", ns, "patch", "configmap", "menu", "--type=merge", "-p", `{"data":{"text":"`+text+`"}}`)
			changed := p.live.until("modified")
			Expect(changed[len(changed)-1].Object.Data).To(HaveKeyWithValue("text", text))
			Expect(p.native.event()).To(ContainSubstring(text))
		}
		change(kept, "changed on e2e")
		change(lost, "changed on other")

		By("other taking alice's access away: both end there, the stream with FORBIDDEN")
		lost.revoke()
		revoked := time.Now()
		seen := lost.live.until("error")
		Expect(seen[len(seen)-1].Code).To(Equal("FORBIDDEN"))
		Expect(seen[len(seen)-1].Terminal).To(BeTrue())
		Expect(time.Since(revoked)).To(BeNumerically("<", within))
		at, err := lost.native.end(within)
		Expect(err).To(HaveOccurred(), "the watch ended cleanly; a response cut short is aborted")
		Expect(at.Sub(revoked)).To(BeNumerically("<", within))
		again := alice.b.get(ctx, inCluster(fx.other, "/api/v1/namespaces/"+ns+"/configmaps"))
		Expect(again.Code).To(Equal(http.StatusForbidden))
		Expect(again.Header.Get("Krm-Foyer-Interruption")).To(BeEmpty(), "Kubernetes' own refusal")

		By("both on e2e carrying on, past several more checks")
		time.Sleep(time.Until(revoked.Add(within)))
		change(kept, "still open on e2e")

		By("the audit logs of the two saying the same")
		for _, p := range []*page{kept, lost} {
			_ = p.live.resp.Body.Close() // a watch is in the audit log once it has ended
			_ = p.native.resp.Body.Close()
			_, _ = io.Copy(io.Discard, p.live.body)
			_, _ = io.Copy(io.Discard, p.native.body)
			for _, s := range []*stream{p.live, p.native} {
				expectAudited(ctx, p.cluster, s.Marker, p.username, http.StatusOK)
			}
		}
		for _, s := range []*stream{kept.live, kept.native} {
			Expect(fx.other.audited(s.Marker)).To(BeEmpty(), "a request for e2e reached other")
		}
		for _, s := range []*stream{lost.live, lost.native} {
			Expect(fx.audited(s.Marker)).To(BeEmpty(), "a request for other reached e2e")
		}
		// other was asked about alice until it said no, by the name it knows alice by, and
		// has nobody left to be asked about since.
		var last time.Time
		for _, e := range fx.other.audited(recheckAgent) {
			if e.RequestReceivedTimestamp.Before(opened) {
				continue
			}
			Expect(e.User.Username).To(Equal(aliceOtherName))
			if e.RequestReceivedTimestamp.After(last) {
				last = e.RequestReceivedTimestamp
			}
		}
		Expect(last).To(BeTemporally(">", opened), "other was never asked again")
		Expect(last).To(BeTemporally("<", revoked.Add(within)))
	})

	It("gives each cluster's own answers, a 403 from the one a user may not read included", func(ctx SpecContext) {
		ns := both()
		fx.grant(ns, aliceK8sName, "configmaps", "get", "list", "create")
		// What e2e calls alice means nothing on other: a mix-up of names would be let in.
		fx.other.grant(ns, aliceK8sName, "configmaps", "get", "list", "create")
		alice := signInWith(ctx, fx.clustersBrowser(), alice)
		path := "/api/v1/namespaces/" + ns + "/configmaps/menu"
		for _, tc := range []struct {
			*cluster
			username string
			code     int
		}{{fx.cluster, aliceK8sName, http.StatusOK}, {fx.other, aliceOtherName, http.StatusForbidden}} {
			direct := fx.directTo(ctx, tc.cluster, alice.token, http.MethodGet, path, nil, nil)
			via := alice.b.get(ctx, inCluster(tc.cluster, path))
			Expect(via.Code).To(Equal(tc.code), "%s", via.Body)
			Expect(via.Code).To(Equal(direct.Code))
			Expect(via.Body).To(MatchJSON(direct.Body), "krm-foyer's answer differs from %s's own", tc.name)
			Expect(via.Header.Get("Krm-Foyer-Interruption")).To(BeEmpty())
			expectAudited(ctx, tc.cluster, via.Marker, tc.username, tc.code)
		}

		By("a write landing in the cluster it names, and in no other")
		h := alice.proof()
		created := alice.b.do(ctx, http.MethodPost, inCluster(fx.cluster, "/api/v1/namespaces/"+ns+"/configmaps"), configMap("written"), h)
		Expect(created.Code).To(Equal(http.StatusCreated), "%s", created.Body)
		refused := alice.b.do(ctx, http.MethodPost, inCluster(fx.other, "/api/v1/namespaces/"+ns+"/configmaps"), configMap("written"), h)
		Expect(refused.Code).To(Equal(http.StatusForbidden), "%s", refused.Body)
		Expect(fx.kubectl("-n", ns, "get", "configmap", "written", "-o", "name")).NotTo(BeEmpty())
		Expect(fx.other.kubectl("-n", ns, "get", "configmap", "written", "-o", "name", "--ignore-not-found")).To(BeEmpty())

		By("a stream of the one refused with FORBIDDEN, with none of its objects")
		s := alice.open(ctx, streamIn(fx.other, ns))
		Expect(s.krmEvent().Code).To(Equal("FORBIDDEN"))
		Expect(s.read.String()).NotTo(ContainSubstring("on "))
	})

	It("sends nothing for a cluster it does not serve, however it is spelled", func(ctx SpecContext) {
		alice := signInWith(ctx, fx.clustersBrowser(), alice)
		const version = "/data/version"
		sent := map[string]string{} // by marker
		refused := []string{
			"/workspaces/gone" + version, // valid, and not in the pattern
			"/workspaces/e2e-2" + version, "/workspaces/xe2e" + version, "/workspaces/E2E" + version,
			"/workspaces/%2A" + version, "/workspaces/root:e2e" + version, "/workspaces/%65%32%65" + version,
			"/workspaces/.." + version, "/workspaces/%2E%2E" + version, "/workspaces/e2e%2F..%2Fgone" + version,
			"/workspaces//" + version, "/workspaces/" + strings.Repeat("e", 254) + version,
			"/workspaces/e2e/data/../../gone/version", "/workspaces/e2e/data/%2E%2E/%2E%2E/other/version",
			"/workspaces/e2e/version", "/workspaces/e2e/data", "/workspaces/{cluster}" + version,
			// The path it would have without -api-path, and with one cluster.
			"/k8s/version", "/k8s/clusters/e2e/version", "/k8s/clusters/other/version", "/clusters/e2e/version",
		}
		for _, path := range refused {
			// As it is written: a URL parsed and printed again could lose the disguise.
			a := alice.b.get(ctx, path)
			Expect(a.Code).To(BeElementOf(http.StatusBadRequest, http.StatusNotFound), "%s: %s", path, a.Body)
			Expect(string(a.Body)).NotTo(ContainSubstring("Neighbour"), path)
			Expect(string(a.Body)).NotTo(ContainSubstring("gitVersion"), path)
			sent[a.Marker] = path
		}
		for _, target := range []string{"", "&target=", "&target=gone", "&target=..", "&target=e2e%2F..%2Fother"} {
			s := alice.open(ctx, configMapStream("default")+target)
			if s.resp.StatusCode == http.StatusOK {
				e := s.krmEvent()
				Expect(e.Code).To(Equal("SCOPE_INVALID"), "%q", target)
				Expect(e.Terminal).To(BeTrue(), "%q", target)
			} else {
				Expect(s.resp.StatusCode).To(Equal(http.StatusBadRequest), "%q", target)
			}
			sent[s.Marker] = "a stream with " + target
		}
		for query, code := range map[string]int{
			"": 400, "cluster=": 400, "cluster=e2e&cluster=other": 400, "cluster=gone": 404, "cluster=..": 404, "cluster=e2e%2F..%2Fother": 404,
		} {
			Expect(alice.b.get(ctx, "/auth/whoami?"+query).Code).To(Equal(code), "whoami, %q", query)
			a := alice.b.get(ctx, "/auth/check?identity=true&"+query)
			Expect(a.Code).To(Equal(code), "check, %q", query)
			Expect(a.Header.Get("Krm-Foyer-Identity")).To(BeEmpty(), "%q", query)
			sent[a.Marker] = "a check with " + query
		}

		By("and neither API server having seen any of it, once a later request is in its audit log")
		for c, username := range map[*cluster]string{fx.cluster: aliceK8sName, fx.other: aliceOtherName} {
			a := alice.b.get(ctx, inCluster(c, "/version"))
			expectAudited(ctx, c, a.Marker, username, http.StatusOK)
			for _, e := range c.audited("krm-foyer-e2e/") {
				Expect(sent).NotTo(HaveKey(e.UserAgent), "%s saw %s", c.name, sent[e.UserAgent])
			}
		}
	})

	It("tells a backend who the user is on the cluster its route names, through nginx and Traefik", func(ctx SpecContext) {
		names := map[*cluster]string{fx.cluster: aliceK8sName, fx.other: aliceOtherName}
		direct := fx.clustersBrowser()
		direct.signedIn(ctx, alice)
		for c, username := range names {
			a := direct.get(ctx, "/auth/whoami?cluster="+c.name)
			Expect(a.Code).To(Equal(http.StatusOK), "%s", a.Body)
			var who struct {
				Cluster string `json:"cluster"`
				whoamiAnswer
			}
			Expect(json.Unmarshal(a.Body, &who)).To(Succeed())
			Expect(who.Cluster).To(Equal(c.name))
			Expect(who.UserInfo.Username).To(Equal(username))
		}

		// Traefik's front door has the main krm-foyer's login, and its routes for /teams/ ask
		// krm-foyer-clusters: so the session is made there, and used here.
		traefik := fx.frontDoorBrowser()
		traefik.jar.SetCookies(must(url.Parse(fx.foyerURL)), direct.jar.Cookies(must(url.Parse(fx.foyerURL))))
		nginx := fx.browserVia(fx.clustersNginxTransport)
		nginx.signedIn(ctx, alice)
		through := map[string]struct {
			*browser
			// identity finds the header the backend received in its answer.
			identity func(answer) string
			// unserved is what the browser gets for a cluster krm-foyer does not serve.
			unserved int
		}{
			"nginx": {nginx, func(a answer) string {
				line, _, _ := strings.Cut(string(a.Body), "\n")
				return strings.TrimPrefix(line, "identity=")
			}, http.StatusInternalServerError},
			"Traefik": {traefik, func(a answer) string {
				var saw backendSaw
				Expect(json.Unmarshal(a.Body, &saw)).To(Succeed(), "%s", a.Body)
				return saw.Identity
			}, http.StatusNotFound},
		}
		for ingress, b := range through {
			// Twice, in turn: the answer krm-foyer reuses for one cluster is not the other's.
			for range 2 {
				for c, username := range names {
					a := b.do(ctx, http.MethodGet, "/teams/"+c.name+"/whoami?cluster=gone&identity=false", nil, http.Header{"Krm-Foyer-Identity": {forgedIdentity}})
					Expect(a.Code).To(Equal(http.StatusOK), "%s, %s: %s", ingress, c.name, a.Body)
					raw, err := base64.RawURLEncoding.DecodeString(b.identity(a))
					Expect(err).NotTo(HaveOccurred(), "%s, %s: %s", ingress, c.name, a.Body)
					var id struct {
						Cluster string `json:"cluster"`
						whoamiAnswer
					}
					Expect(json.Unmarshal(raw, &id)).To(Succeed())
					Expect(id.Cluster).To(Equal(c.name), ingress)
					Expect(id.UserInfo.Username).To(Equal(username), ingress)
				}
			}
			a := b.get(ctx, "/teams/gone/whoami")
			Expect(a.Code).To(Equal(b.unserved), "%s: %s", ingress, a.Body)
			Expect(string(a.Body)).NotTo(ContainSubstring("identity"), "%s: the backend was reached", ingress)
		}
	})
})

func must[T any](v T, err error) T {
	GinkgoHelper()
	Expect(err).NotTo(HaveOccurred())
	return v
}
