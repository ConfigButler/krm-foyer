//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// How the krm-foyer that serves every workspace is addressed: the default path for several
// clusters.
func inWorkspace(c *cluster, path string) string { return "/k8s/clusters/" + c.name + path }

// cutLast is strings.Cut around the last sep.
func cutLast(s, sep string) (before, after string, found bool) {
	if i := strings.LastIndex(s, sep); i >= 0 {
		return s[:i], s[i+len(sep):], true
	}
	return s, "", false
}

func configMapsOf(ns string) string { return "/api/v1/namespaces/" + ns + "/configmaps" }

// canary is what an object of another customer holds. It must never reach someone who may
// not read it, in whatever answer.
const canary = "canary-of-"

// krm-foyer in front of a real kcp, in the two ways it would be used there: a customer's site,
// with a krm-foyer for one workspace, and an editor, with one for all. docs/kcp.md tells the
// same story in the same order, and has the picture.
//
// Every workspace is behind one address and krm-foyer keeps no list of them, so what stands
// between a person and another customer's workspace is kcp's own answer, and krm-foyer passing
// on the right question. Three things make a mistake show: alice has another username in each
// workspace, every object says whose it is, and krm-foyer's own service account may do
// everything everywhere (the bait).
var _ = Describe("krm-foyer in front of kcp", Label("kcp"), Ordered, ContinueOnFailure, func() {
	const (
		aliceAcme, bobAcme     = "acme:" + alice, "acme:" + bob
		aliceGlobex, bobGlobex = "globex:" + alice, "globex:" + bob
		// The recheck interval, the reuse of an answer, and a generous margin for the review
		// and for kubectl (foyer-kcp-values.yaml). At the defaults this is within a minute.
		within = 8 * time.Second
		// An answer that wrongly stays open must fail its spec, not hold up the suite.
		specTimeout = 90 * time.Second
	)
	var (
		acme, globex, initech *cluster
		// began is when the suite had last used the bait's token itself.
		began time.Time
	)

	// shop makes a namespace in each of cs, with one name, and in it a ConfigMap and a Secret
	// with one name too, that say whose they are.
	shop := func(cs ...*cluster) string {
		GinkgoHelper()
		ns := "e2e-" + randomID()
		for _, c := range cs {
			c.createNamespace(ns)
			c.kubectl("-n", ns, "create", "configmap", "menu", "--from-literal=text="+canary+c.name)
			c.kubectl("-n", ns, "create", "secret", "generic", "safe", "--from-literal=text="+canary+c.name)
		}
		return ns
	}
	site := func(ctx context.Context, email string) user {
		return signInWith(ctx, fx.browserVia(fx.kcp.siteTransport), email)
	}
	editor := func(ctx context.Context, email string) user {
		return signInWith(ctx, fx.browserVia(fx.kcp.editorTransport), email)
	}
	// expectAudited finds a request in the log of the workspace it was for, as username's, and
	// in no other workspace's.
	expectAudited := func(ctx SpecContext, c *cluster, marker, username string, code int) auditEvent {
		GinkgoHelper()
		var events []auditEvent
		eventually(ctx, func() []auditEvent { events = c.audited(marker); return events }).ShouldNot(BeEmpty(), "%s never saw it", c.name)
		for _, e := range events {
			Expect(e.User.Username).To(Equal(username), "%s %s", e.Verb, e.RequestURI)
			Expect(e.ImpersonatedUser).To(BeNil())
			Expect(e.ResponseStatus.Code).To(Equal(code), "%s %s", e.Verb, e.RequestURI)
		}
		Expect(fx.kcp.shard.audited(marker)).To(HaveLen(len(events)), "another workspace saw it too")
		return events[0]
	}
	// expectUnseen checks that none of the requests in sent, by marker, reached kcp: once a later
	// request of u's is in its log, theirs would be.
	expectUnseen := func(ctx SpecContext, later func() answer, sent map[string]string) {
		GinkgoHelper()
		a := later()
		eventually(ctx, func() []auditEvent { return fx.kcp.shard.audited(a.Marker) }).ShouldNot(BeEmpty())
		for _, e := range fx.kcp.shard.audited("krm-foyer-e2e/") {
			Expect(sent).NotTo(HaveKey(e.UserAgent), "kcp saw %s, as %s %s", sent[e.UserAgent], e.Verb, e.RequestURI)
		}
	}
	// sameAnswer sends one request to c directly, with u's own token, and through krm-foyer, and
	// expects the same answer from both, with code.
	sameAnswer := func(ctx SpecContext, u user, c *cluster, method, base, path string, body []byte, code int) answer {
		GinkgoHelper()
		direct := fx.directTo(ctx, c, u.token, method, path, body, nil)
		Expect(direct.Code).To(Equal(code), "kcp itself, %s %s: %s", method, path, direct.Body)
		var h http.Header
		if method != http.MethodGet {
			h = u.proof()
		}
		via := u.b.do(ctx, method, base+path, body, h)
		expectSame(method, path, direct, via)
		return via
	}
	textsOf := func(events []krmEvent) (texts []any) {
		for _, e := range events {
			if e.Object.Metadata.Name == "menu" {
				texts = append(texts, e.Object.Data["text"])
			}
		}
		return texts
	}
	change := func(c *cluster, ns, text string) {
		GinkgoHelper()
		c.kubectl("-n", ns, "patch", "configmap", "menu", "--type=merge", "-p", `{"data":{"text":"`+text+`"}}`)
	}

	BeforeAll(func(ctx SpecContext) {
		Expect(fx.kcp).NotTo(BeNil(), "no kcp in the fixture; run `task test-e2e-kcp`, or test/e2e/cluster/kcp.sh")
		acme, globex, initech = fx.kcp.acme, fx.kcp.globex, fx.kcp.initech

		By("waiting for both krm-foyers, and no pod of an earlier one: kcp.sh may just have replaced them")
		for release, transport := range map[string]http.RoundTripper{
			"krm-foyer-kcp-site": fx.kcp.siteTransport, "krm-foyer-kcp": fx.kcp.editorTransport,
		} {
			fx.settled(ctx, release)
			eventually(ctx, func() error {
				resp, err := fx.browserVia(transport).client.Get(fx.foyerURL + "/healthz")
				if err == nil {
					err = resp.Body.Close()
				}
				return err
			}).WithTimeout(time.Minute).Should(Succeed(), release)
		}

		By("checking the bait: with the token in krm-foyer's pods, everything is allowed everywhere")
		token := fx.kubectl("-n", fx.foyerNamespace, "create", "token", "krm-foyer")
		fx.remember(token)
		for _, c := range []*cluster{acme, globex, initech} {
			c.answers(ctx, token, "/api/v1/secrets", http.StatusOK)
		}
		began = time.Now()
	}, NodeTimeout(3*time.Minute))

	Context("a customer's site: one krm-foyer, one workspace", func() {
		It("lets a person read, save and follow live, as themselves", func(ctx SpecContext) {
			ns := shop(acme)
			acme.letIn(aliceAcme)
			acme.grant(ns, aliceAcme, "configmaps", "get", "list", "watch", "create", "patch")
			alice := site(ctx, alice)
			acme.answers(ctx, alice.token, configMapsOf(ns), http.StatusOK)

			By("kcp naming the person, by the name this customer's workspace gives them")
			a := alice.b.get(ctx, "/auth/whoami")
			Expect(a.Code).To(Equal(http.StatusOK), "%s", a.Body)
			var who whoamiAnswer
			Expect(json.Unmarshal(a.Body, &who)).To(Succeed())
			Expect(who.UserInfo.Username).To(Equal(aliceAcme))

			By("reads getting kcp's own answers")
			for _, path := range []string{"/version", "/api/v1", configMapsOf(ns), configMapsOf(ns) + "/menu"} {
				via := sameAnswer(ctx, alice, acme, http.MethodGet, "/k8s", path, nil, http.StatusOK)
				expectAudited(ctx, acme, via.Marker, aliceAcme, http.StatusOK)
			}

			By("a stream and a native watch showing what is there")
			live := alice.open(ctx, configMapStream(ns))
			Expect(textsOf(live.until("synced"))).To(Equal([]any{canary + acme.name}))
			native := alice.watch(ctx, configMapsOf(ns)+"?watch=1&fieldSelector=metadata.name%3Dmenu")
			Expect(native.resp.StatusCode).To(Equal(http.StatusOK))
			Expect(native.event()).To(ContainSubstring(canary + acme.name))

			By("a save, with the Audit-ID that ties it to its commit, showing in both")
			auditID := "chg-" + randomID() + ".1"
			h := alice.proof()
			h.Set("Audit-ID", auditID)
			h.Set("Content-Type", "application/merge-patch+json")
			saved := alice.b.do(ctx, http.MethodPatch, "/k8s"+configMapsOf(ns)+"/menu", []byte(`{"data":{"text":"soup"}}`), h)
			Expect(saved.Code).To(Equal(http.StatusOK), "%s", saved.Body)
			Expect(textsOf(live.until("modified"))).To(ContainElement("soup"))
			Expect(native.event()).To(ContainSubstring("soup"))

			By("kcp's audit log having what gitops-reverser makes the commit's author of")
			e := expectAudited(ctx, acme, saved.Marker, aliceAcme, http.StatusOK)
			Expect(e.AuditID).To(Equal(auditID))
			Expect(e.User.Extra).To(HaveKeyWithValue("configbutler.ai/claims/email", []string{alice.name}))
			Expect(e.User.Extra).To(HaveKeyWithValue("configbutler.ai/claims/display-name", []string{"alice"}))
		}, SpecTimeout(specTimeout))

		It("reaches no other workspace, not even for someone who may do everything there", func(ctx SpecContext) {
			ns := shop(acme, globex)
			acme.letIn(aliceAcme)
			acme.grant(ns, aliceAcme, "configmaps", "get", "list", "watch")
			globex.kubectl("create", "clusterrolebinding", ns, "--clusterrole=cluster-admin", "--user="+aliceGlobex)
			DeferCleanup(func() { globex.kubectl("delete", "clusterrolebinding", ns) })
			alice := site(ctx, alice)
			acme.answers(ctx, alice.token, configMapsOf(ns), http.StatusOK)
			globex.answers(ctx, alice.token, "/api/v1/namespaces/"+ns+"/secrets", http.StatusOK)
			own := func() answer { return alice.b.get(ctx, "/k8s"+configMapsOf(ns)) }

			By("refusing every path that leads out of acme, before kcp hears of it")
			sent := map[string]string{}
			secrets := "/api/v1/namespaces/" + ns + "/secrets"
			for _, path := range []string{
				"/k8s/clusters/" + globex.name + secrets, "/k8s/clusters/root:globex" + secrets, "/k8s/clusters/*" + secrets,
				"/k8s/../" + globex.name + secrets, "/k8s/%2E%2E/" + globex.name + secrets, "/k8s/..%2F" + globex.name + secrets,
				"/k8s/api/../../" + globex.name + secrets, "/k8s/api/%2E%2E/%2E%2E/" + globex.name + secrets,
				"/k8s//clusters/" + globex.name + secrets, "/clusters/" + globex.name + secrets,
				// Where kcp serves an API provider the objects of all its customers.
				"/k8s/services/apiexport/root/tenancy.kcp.io/clusters/*" + secrets, "/services/apiexport/root/tenancy.kcp.io/clusters/*" + secrets,
			} {
				a := alice.b.get(ctx, path)
				Expect(a.Code).To(BeElementOf(http.StatusBadRequest, http.StatusNotFound), "%s: %s", path, a.Body)
				Expect(string(a.Body)).NotTo(ContainSubstring(canary), path)
				sent[a.Marker] = path
			}
			for _, target := range []string{globex.name, "root:globex", "*"} {
				s := alice.open(ctx, configMapStream(ns)+"&target="+url.QueryEscape(target))
				if s.resp.StatusCode == http.StatusOK {
					Expect(s.krmEvent().Code).To(Equal("SCOPE_INVALID"), target)
				} else {
					Expect(s.resp.StatusCode).To(Equal(http.StatusBadRequest), target)
				}
				sent[s.Marker] = "a stream with target " + target
			}
			expectUnseen(ctx, own, sent)

			By("ignoring headers that would name another person or another workspace")
			a := alice.b.do(ctx, http.MethodGet, "/k8s"+configMapsOf(ns), nil, http.Header{
				"Authorization":        {"Bearer " + alice.token},
				"Impersonate-User":     {bobAcme},
				"Impersonate-Group":    {"system:kcp:admin"},
				"X-Remote-User":        {"kcp-admin"}, // how kcp's front-proxy tells the shard who asks
				"X-Remote-Group":       {"system:kcp:admin"},
				"X-Kubernetes-Cluster": {globex.name}, // how kcp was told the workspace, once
			})
			Expect(a.Code).To(Equal(http.StatusOK), "%s", a.Body)
			Expect(string(a.Body)).To(ContainSubstring(canary + acme.name))
			Expect(string(a.Body)).NotTo(ContainSubstring(canary + globex.name))
			expectAudited(ctx, acme, a.Marker, aliceAcme, http.StatusOK)
		}, SpecTimeout(specTimeout))
	})

	Context("an editor: one krm-foyer, every workspace", func() {
		It("keeps two workspaces apart for a person who is in both", func(ctx SpecContext) {
			ns := shop(acme, globex)
			alice := editor(ctx, alice)
			for c, username := range map[*cluster]string{acme: aliceAcme, globex: aliceGlobex} {
				c.letIn(username)
				c.grant(ns, username, "configmaps", "get", "list", "watch", "create")
				c.answers(ctx, alice.token, configMapsOf(ns), http.StatusOK)
			}
			// Twice, in turn: nothing krm-foyer remembers about one is used for the other.
			for range 2 {
				for c, username := range map[*cluster]string{acme: aliceAcme, globex: aliceGlobex} {
					via := sameAnswer(ctx, alice, c, http.MethodGet, inWorkspace(c, ""), configMapsOf(ns)+"/menu", nil, http.StatusOK)
					Expect(string(via.Body)).To(ContainSubstring(canary + c.name))
					expectAudited(ctx, c, via.Marker, username, http.StatusOK)

					var who struct {
						Cluster string `json:"cluster"`
						whoamiAnswer
					}
					Expect(json.Unmarshal(alice.b.get(ctx, "/auth/whoami?cluster="+c.name).Body, &who)).To(Succeed())
					Expect(who.Cluster).To(Equal(c.name))
					Expect(who.UserInfo.Username).To(Equal(username))

					s := alice.open(ctx, configMapStream(ns)+"&target="+c.name)
					Expect(textsOf(s.until("synced"))).To(Equal([]any{canary + c.name}))
				}
			}

			By("a write landing in the workspace it names alone")
			created := alice.b.do(ctx, http.MethodPost, inWorkspace(acme, configMapsOf(ns)), configMap("written"), alice.proof())
			Expect(created.Code).To(Equal(http.StatusCreated), "%s", created.Body)
			Expect(acme.kubectl("-n", ns, "get", "configmap", "written", "-o", "name")).NotTo(BeEmpty())
			Expect(globex.kubectl("-n", ns, "get", "configmap", "written", "-o", "name", "--ignore-not-found")).To(BeEmpty())
		}, SpecTimeout(specTimeout))

		It("gives nothing from a workspace the person may not enter", func(ctx SpecContext) {
			ns := shop(acme, globex)
			acme.letIn(aliceAcme)
			acme.grant(ns, aliceAcme, "configmaps", "get", "list")
			// Alice is not let into globex. Two grants there that must not help: a role without
			// the access it needs, and everything for the name acme knows alice by.
			globex.grant(ns, aliceGlobex, "configmaps,secrets", "get", "list", "watch", "create", "patch", "delete")
			globex.letIn(aliceAcme)
			globex.grant(ns, aliceAcme, "configmaps,secrets", "get", "list", "watch", "create", "patch", "delete")
			// Bob is, so there is something to see.
			globex.letIn(bobGlobex)
			globex.grant(ns, bobGlobex, "configmaps,secrets", "get", "list")
			alice, bob := editor(ctx, alice), editor(ctx, bob)
			acme.answers(ctx, alice.token, configMapsOf(ns), http.StatusOK)
			globex.answers(ctx, bob.token, configMapsOf(ns), http.StatusOK)

			By("refusing every request with kcp's own 403, and nothing of globex in it")
			secrets := "/api/v1/namespaces/" + ns + "/secrets"
			for _, tc := range []struct {
				method, path string
				body         []byte
			}{
				{http.MethodGet, configMapsOf(ns), nil},
				{http.MethodGet, configMapsOf(ns) + "/menu", nil},
				{http.MethodGet, configMapsOf(ns) + "?watch=1", nil},
				{http.MethodGet, "/api/v1/watch/namespaces/" + ns + "/configmaps", nil},
				{http.MethodGet, secrets, nil},
				{http.MethodGet, secrets + "/safe", nil},
				{http.MethodGet, "/api/v1/secrets", nil},
				{http.MethodGet, "/api/v1/namespaces", nil},
				{http.MethodGet, "/apis/core.kcp.io/v1alpha1/logicalclusters/cluster", nil},
				{http.MethodGet, "/version", nil},
				{http.MethodGet, "/api", nil},
				{http.MethodPost, configMapsOf(ns), configMap("smuggled")},
				{http.MethodDelete, configMapsOf(ns) + "/menu", nil},
			} {
				via := sameAnswer(ctx, alice, globex, tc.method, inWorkspace(globex, ""), tc.path, tc.body, http.StatusForbidden)
				Expect(string(via.Body)).NotTo(ContainSubstring(canary), tc.path)
				expectAudited(ctx, globex, via.Marker, aliceGlobex, http.StatusForbidden)
			}

			By("refusing a stream, and saying nothing about who alice is there")
			s := alice.open(ctx, configMapStream(ns)+"&target="+globex.name)
			e := s.krmEvent()
			Expect(e.Code).To(Equal("FORBIDDEN"))
			Expect(e.Terminal).To(BeTrue())
			_, _ = s.end(within)
			Expect(s.read.String()).NotTo(ContainSubstring(canary))
			for _, path := range []string{"/auth/whoami?", "/auth/check?identity=true&"} {
				a := alice.b.get(ctx, path+"cluster="+globex.name)
				Expect(a.Code).To(Equal(http.StatusForbidden), "%s: %s", path, a.Body)
				Expect(a.Header.Get("Krm-Foyer-Identity")).To(BeEmpty(), path)
			}

			By("the same requests working for bob, and the objects being as they were")
			for _, path := range []string{configMapsOf(ns) + "/menu", secrets} {
				sameAnswer(ctx, bob, globex, http.MethodGet, inWorkspace(globex, ""), path, nil, http.StatusOK)
			}
			Expect(string(bob.b.get(ctx, inWorkspace(globex, configMapsOf(ns))).Body)).To(ContainSubstring(canary + globex.name))
			Expect(globex.kubectl("-n", ns, "get", "configmap", "smuggled", "-o", "name", "--ignore-not-found")).To(BeEmpty())

			By("and alice's own workspace still working in the same session")
			sameAnswer(ctx, alice, acme, http.MethodGet, inWorkspace(acme, ""), configMapsOf(ns), nil, http.StatusOK)
		}, SpecTimeout(specTimeout))

		It("gives a person who is let in only what their role says", func(ctx SpecContext) {
			ns, neighbour := shop(globex), shop(globex)
			globex.letIn(aliceGlobex)
			globex.grant(ns, aliceGlobex, "configmaps", "get", "list")
			alice := editor(ctx, alice)
			globex.answers(ctx, alice.token, configMapsOf(ns), http.StatusOK)
			for path, code := range map[string]int{
				configMapsOf(ns):                                         http.StatusOK,
				configMapsOf(ns) + "?watch=1":                            http.StatusForbidden,
				"/api/v1/namespaces/" + ns + "/secrets":                  http.StatusForbidden,
				configMapsOf(neighbour):                                  http.StatusForbidden,
				configMapsOf(neighbour) + "/menu":                        http.StatusForbidden,
				"/api/v1/configmaps":                                     http.StatusForbidden,
				"/apis/rbac.authorization.k8s.io/v1/clusterrolebindings": http.StatusForbidden,
			} {
				via := sameAnswer(ctx, alice, globex, http.MethodGet, inWorkspace(globex, ""), path, nil, code)
				expectAudited(ctx, globex, via.Marker, aliceGlobex, code)
				if code != http.StatusOK {
					Expect(string(via.Body)).NotTo(ContainSubstring(canary), path)
				}
			}
			By("the access page saying the same")
			for q, want := range map[string]string{
				"verb=list&resource=configmaps&namespace=" + ns:        "Yes.",
				"verb=list&resource=secrets&namespace=" + ns:           "No.",
				"verb=list&resource=configmaps&namespace=" + neighbour: "No.",
			} {
				question := must(url.ParseQuery(q + "&cluster=" + globex.name))
				got, _ := canI(ctx, alice.b, question)
				Expect(got).To(Equal(want), q)
			}
		}, SpecTimeout(specTimeout))

		It("is nobody in a workspace that does not trust their login", func(ctx SpecContext) {
			ns := shop(acme, initech)
			acme.letIn(aliceAcme)
			acme.grant(ns, aliceAcme, "configmaps", "get", "list")
			// initech's own login says somebody is alice@example.com too, and lets them read.
			initech.letIn("initech:" + alice)
			initech.grant(ns, "initech:"+alice, "configmaps", "get", "list")
			theirs := fx.mint(map[string]any{"email": alice, "email_verified": true})
			initech.answers(ctx, theirs, configMapsOf(ns), http.StatusOK)
			acme.answers(ctx, theirs, configMapsOf(ns), http.StatusUnauthorized)

			alice := editor(ctx, alice)
			acme.answers(ctx, alice.token, configMapsOf(ns), http.StatusOK)
			for _, path := range []string{configMapsOf(ns), configMapsOf(ns) + "/menu", "/version"} {
				via := sameAnswer(ctx, alice, initech, http.MethodGet, inWorkspace(initech, ""), path, nil, http.StatusUnauthorized)
				Expect(string(via.Body)).NotTo(ContainSubstring(canary), path)
				Expect(via.Header.Values("Krm-Foyer-Interruption")).To(BeEmpty(), "the browser helper would call this signed out")
			}
			s := alice.open(ctx, configMapStream(ns)+"&target="+initech.name)
			Expect(s.krmEvent().Code).To(Equal("UNAUTHENTICATED"))
			_, _ = s.end(within)
			Expect(s.read.String()).NotTo(ContainSubstring(canary))

			By("the session being as good as before, where it is trusted")
			sameAnswer(ctx, alice, acme, http.MethodGet, inWorkspace(acme, ""), configMapsOf(ns), nil, http.StatusOK)
			Expect(alice.b.session(ctx).Authenticated).To(BeTrue())
		}, SpecTimeout(specTimeout))

		It("cannot be steered to kcp's own workspaces, to all of them, or past the name", func(ctx SpecContext) {
			ns := shop(acme, globex)
			acme.letIn(aliceAcme)
			acme.grant(ns, aliceAcme, "configmaps", "get", "list")
			alice := editor(ctx, alice)
			acme.answers(ctx, alice.token, configMapsOf(ns), http.StatusOK)

			By("refusing what is no name, before kcp hears of it")
			sent := map[string]string{}
			secrets := "/api/v1/namespaces/" + ns + "/secrets"
			for _, name := range []string{
				"*", "%2A", "root:globex", "root%3Aglobex", "system:admin", "system%3Aadmin", "..", "%2E%2E", "",
				acme.name + "%2F..%2F" + globex.name, strings.ToUpper(globex.name), globex.name + "%00", strings.Repeat("a", 254),
			} {
				a := alice.b.get(ctx, "/k8s/clusters/"+name+secrets)
				Expect(a.Code).To(BeElementOf(http.StatusBadRequest, http.StatusNotFound), "%q: %s", name, a.Body)
				Expect(string(a.Body)).NotTo(ContainSubstring(canary), name)
				sent[a.Marker] = "a request to " + name
			}
			for _, path := range []string{
				inWorkspace(acme, "/../"+globex.name+secrets), inWorkspace(acme, "/%2E%2E/"+globex.name+secrets),
				inWorkspace(acme, "/api/../../"+globex.name+secrets), inWorkspace(acme, "/clusters/"+globex.name+secrets),
				inWorkspace(acme, "/services/apiexport/root/tenancy.kcp.io/clusters/*"+secrets),
			} {
				a := alice.b.get(ctx, path)
				Expect(a.Code).To(BeElementOf(http.StatusBadRequest, http.StatusNotFound), "%s: %s", path, a.Body)
				sent[a.Marker] = path
			}
			for _, target := range []string{"", "*", "root:globex", "system:admin", "..", acme.name + "/../" + globex.name} {
				s := alice.open(ctx, configMapStream(ns)+"&target="+url.QueryEscape(target))
				if s.resp.StatusCode == http.StatusOK {
					Expect(s.krmEvent().Code).To(Equal("SCOPE_INVALID"), "%q", target)
				} else {
					Expect(s.resp.StatusCode).To(Equal(http.StatusBadRequest), "%q", target)
				}
				sent[s.Marker] = "a stream with target " + target
			}
			expectUnseen(ctx, func() answer { return alice.b.get(ctx, inWorkspace(acme, configMapsOf(ns))) }, sent)

			By("a name that could be a workspace's getting kcp's refusal")
			for name, code := range map[string]int{
				"root":             http.StatusUnauthorized, // where the workspaces are: Dex is not trusted
				"system":           http.StatusForbidden,
				"zzzzzzzzzzzzzzzz": http.StatusForbidden, // nobody's
				globex.name[:15]:   http.StatusForbidden, // almost globex
			} {
				for _, path := range []string{"/apis/tenancy.kcp.io/v1alpha1/workspaces", "/api/v1/secrets"} {
					a := alice.b.get(ctx, "/k8s/clusters/"+name+path)
					Expect(a.Code).To(Equal(code), "%s%s: %s", name, path, a.Body)
					Expect(string(a.Body)).NotTo(Or(ContainSubstring(canary), ContainSubstring(globex.name+`"`)), name)
				}
			}
		}, SpecTimeout(specTimeout))
	})

	Context("access that ends while a page is open", func() {
		type page struct {
			*cluster
			live, native *stream
		}
		openPage := func(ctx SpecContext, u user, c *cluster, ns string) page {
			GinkgoHelper()
			c.answers(ctx, u.token, configMapsOf(ns), http.StatusOK)
			p := page{cluster: c, live: u.open(ctx, configMapStream(ns)+"&target="+c.name)}
			Expect(textsOf(p.live.until("synced"))).To(Equal([]any{canary + c.name}))
			p.native = u.open(ctx, fx.foyerURL+inWorkspace(c, configMapsOf(ns)+"?watch=1&fieldSelector=metadata.name%3Dmenu"))
			Expect(p.native.resp.StatusCode).To(Equal(http.StatusOK))
			Expect(p.native.event()).To(ContainSubstring(canary + c.name))
			return p
		}
		follows := func(p page, ns, text string) {
			GinkgoHelper()
			change(p.cluster, ns, text)
			Expect(textsOf(p.live.until("modified"))).To(ContainElement(text))
			Expect(p.native.event()).To(ContainSubstring(text))
		}
		// ended waits for both open answers in p to end within a time after since. It returns the
		// stream's last event, and how the watch ended: with an error if krm-foyer cut it short.
		ended := func(p page, since time.Time, within time.Duration) (last krmEvent, cut error) {
			GinkgoHelper()
			_, _ = p.live.end(time.Until(since.Add(within)))
			_, data, _ := cutLast(p.live.read.String(), "data: ")
			Expect(json.NewDecoder(strings.NewReader(data)).Decode(&last)).To(Succeed(), "%s", p.live.read.String())
			Expect(last.Type).To(Equal("error"), "%s", p.live.read.String())
			_, cut = p.native.end(time.Until(since.Add(within)))
			return last, cut
		}

		// In kcp there are two things to take away, and they do not look the same to krm-foyer.
		// Without the role, kcp answers the review with no. Without access to the workspace, it
		// refuses the review itself, as it refuses everything: that is no answer, so the stream
		// ends as one to try again, and the browser's retry gets the final no.
		for _, tc := range []struct {
			taken    string
			code     string
			terminal bool
		}{
			{"their role", "FORBIDDEN", true},
			{"access to the workspace", "UPSTREAM_UNAVAILABLE", false},
		} {
			It("ends everything open in that workspace when a person loses "+tc.taken+", and nothing elsewhere", func(ctx SpecContext) {
				ns := shop(acme, globex)
				acme.letIn(aliceAcme)
				acme.grant(ns, aliceAcme, "configmaps", "get", "list", "watch")
				shutOut := globex.letIn(aliceGlobex)
				revoke := globex.grant(ns, aliceGlobex, "configmaps", "get", "list", "watch")
				alice := editor(ctx, alice)
				kept, lost := openPage(ctx, alice, acme, ns), openPage(ctx, alice, globex, ns)

				By("both outliving several checks")
				time.Sleep(6 * time.Second)
				follows(kept, ns, "still in acme")
				follows(lost, ns, "still in globex")

				By("globex taking it away")
				if tc.taken == "their role" {
					revoke()
				} else {
					shutOut()
				}
				gone := time.Now()
				last, cut := ended(lost, gone, within)
				Expect(cut).To(HaveOccurred(), "the watch ended cleanly; a response cut short is aborted")
				Expect(last.Code).To(Equal(tc.code))
				Expect(last.Terminal).To(Equal(tc.terminal))

				By("a change made since reaching nobody, and a retry getting kcp's own no")
				change(globex, ns, "after-the-end")
				s := alice.open(ctx, configMapStream(ns)+"&target="+globex.name)
				e := s.krmEvent()
				Expect(e.Code).To(Equal("FORBIDDEN"))
				Expect(e.Terminal).To(BeTrue())
				again := alice.b.get(ctx, inWorkspace(globex, configMapsOf(ns)))
				Expect(again.Code).To(Equal(http.StatusForbidden))
				for _, read := range []string{lost.live.read.String(), lost.native.read.String(), s.read.String(), string(again.Body)} {
					Expect(read).NotTo(ContainSubstring("after-the-end"))
				}

				By("acme carrying on")
				time.Sleep(time.Until(gone.Add(within)))
				follows(kept, ns, "still open in acme")
			}, SpecTimeout(specTimeout))
		}

		It("ends everything open in a workspace that is deleted", func(ctx SpecContext) {
			gone, remove := fx.kcp.workspaceOfType(ctx, "acme")
			ns := "e2e-" + randomID()
			gone.kubectl("create", "namespace", ns)
			gone.kubectl("-n", ns, "create", "configmap", "menu", "--from-literal=text="+canary+gone.name)
			// Not with letIn and grant, which would clean up in a workspace that is no more.
			gone.kubectl("create", "clusterrolebinding", ns, "--clusterrole=cluster-admin", "--user="+aliceAcme)
			alice := editor(ctx, alice)
			p := openPage(ctx, alice, gone, ns)
			remove()
			// kcp ends the watches itself here, or a check gets there first. Neither is a last word.
			last, _ := ended(p, time.Now(), 40*time.Second)
			Expect(last.Code).To(BeElementOf("RESYNC_REQUIRED", "UPSTREAM_UNAVAILABLE"))
			Expect(last.Terminal).To(BeFalse())

			By("a retry getting kcp's no: a workspace that is gone is one nobody is let into")
			// Until the workspace is gone, kcp can answer a watch with an empty 200, also after a no.
			eventually(ctx, func() string {
				return fx.kcp.root.kubectl("get", "workspaces", "-o", "jsonpath={.items[*].spec.cluster}")
			}).ShouldNot(ContainSubstring(gone.name))
			gone.answers(ctx, alice.token, configMapsOf(ns), http.StatusForbidden)
			sameAnswer(ctx, alice, gone, http.MethodGet, inWorkspace(gone, ""), configMapsOf(ns), nil, http.StatusForbidden)
			e := alice.open(ctx, configMapStream(ns)+"&target="+gone.name).krmEvent()
			Expect(e.Code).To(Equal("FORBIDDEN"))
			Expect(e.Terminal).To(BeTrue())
		}, SpecTimeout(specTimeout))
	})

	Context("krm-foyer itself", func() {
		It("asks kcp nothing for a browser that is not signed in", func(ctx SpecContext) {
			ns := shop(acme)
			acme.letIn(aliceAcme)
			acme.grant(ns, aliceAcme, "configmaps", "get", "list")
			alice := editor(ctx, alice)
			acme.answers(ctx, alice.token, configMapsOf(ns), http.StatusOK)
			strangers := map[string]*browser{"nobody": fx.browserVia(fx.kcp.editorTransport)}
			// A session of the site is none here: each krm-foyer has keys of its own.
			strangers["a session of the site"] = fx.browserVia(fx.kcp.editorTransport)
			strangers["a session of the site"].setCookie(sessionCookie, site(ctx, bob).b.cookie(sessionCookie))
			sent := map[string]string{}
			for who, b := range strangers {
				for _, target := range []string{
					inWorkspace(acme, configMapsOf(ns)), inWorkspace(acme, configMapsOf(ns)+"?watch=1"), inWorkspace(acme, "/version"),
					"/auth/whoami?cluster=" + acme.name, "/stream/v1?version=v1&resource=configmaps&namespace=" + ns + "&target=" + acme.name,
				} {
					// With a good token of alice's, which is not how a browser signs in.
					a := b.do(ctx, http.MethodGet, target, nil, http.Header{"Authorization": {"Bearer " + alice.token}})
					Expect(a.Code).To(Equal(http.StatusUnauthorized), "%s, %s: %s", who, target, a.Body)
					Expect(string(a.Body)).NotTo(ContainSubstring(canary))
					sent[a.Marker] = who + ": " + target
				}
			}
			expectUnseen(ctx, func() answer { return alice.b.get(ctx, inWorkspace(acme, configMapsOf(ns))) }, sent)
		}, SpecTimeout(specTimeout))

		// Last, so that it is about every request the specs above made.
		It("never asked kcp anything as itself, or as somebody else", func(ctx SpecContext) {
			since := func(text string) (events []auditEvent) {
				for _, e := range fx.kcp.shard.audited(text) {
					if e.RequestReceivedTimestamp.After(began) {
						events = append(events, e)
					}
				}
				return events
			}
			// Whatever it called itself. The name is only in the log if the token was used.
			for _, e := range since("bait:krm-foyer") {
				Expect(e.User.Username).NotTo(Equal("bait:krm-foyer"), "krm-foyer used its own service account: %s %s", e.Verb, e.RequestURI)
			}
			people := []string{aliceAcme, bobAcme, aliceGlobex, bobGlobex, "initech:" + alice, "system:anonymous", ""}
			fromFoyer := since(`"userAgent":"krm-foyer`)
			for _, e := range fromFoyer {
				Expect(people).To(ContainElement(e.User.Username), "%s %s", e.Verb, e.RequestURI)
				Expect(e.ImpersonatedUser).To(BeNil(), "%s %s", e.Verb, e.RequestURI)
				if e.UserAgent == recheckAgent {
					Expect(e.RequestURI).To(HaveSuffix("/selfsubjectaccessreviews"))
				}
			}
			Expect(len(fromFoyer)).To(BeNumerically(">", 100), "too few requests in the log to say anything")
		}, SpecTimeout(specTimeout))
	})
})
