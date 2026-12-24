//go:build e2e

package e2e

import (
	"encoding/json"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// A krm-foyer whose -kubernetes-server has a path (foyer-path-values.yaml): the suite's
// API server, behind a front that has it at /clusters/e2e and answers anything outside
// that path with a success of its own (api-path-nginx.conf). Everything krm-foyer asks
// must go to that path, as the user or the shared identity, and the API server's audit
// log shows that it did.
var _ = Describe("krm-foyer with its API server at a path", Label("foyer"), func() {
	It("gives the API server's own answers, refusals and writes included", func(ctx SpecContext) {
		ns := fx.namespace()
		fx.grant(ns, aliceK8sName, "configmaps", "get", "list", "create")
		alice := signInWith(ctx, fx.pathBrowser(), alice)
		for _, path := range []string{
			"/version", "/openapi/v3", "/apis/apps/v1",
			"/api/v1/namespaces/" + ns + "/configmaps?limit=5",
			"/api/v1/namespaces/" + ns + "/configmaps?fieldSelector=metadata.name%3Dkube-root-ca.crt",
			"/apis/rbac.authorization.k8s.io/v1/clusterroles/system%3Aaggregate-to-admin",
			"/api/v1/namespaces/" + ns + "/secrets",
		} {
			_, via := alice.compare(ctx, http.MethodGet, path, nil, nil)
			Expect(string(via.Body)).NotTo(ContainSubstring("Neighbour"), path)
			assertAuditedAs(ctx, via.Marker, aliceK8sName, via.Code)
			Expect(fx.audited(via.Marker)[0].RequestURI).To(Equal(path))
		}
		created := alice.viaFoyer(ctx, http.MethodPost, "/api/v1/namespaces/"+ns+"/configmaps", configMap("at-a-path"), nil)
		Expect(created.Code).To(Equal(http.StatusCreated), "%s", created.Body)
		assertAuditedAs(ctx, created.Marker, aliceK8sName, http.StatusCreated)
	})

	It("lets no request out of the path", func(ctx SpecContext) {
		alice := signInWith(ctx, fx.pathBrowser(), alice)
		for _, path := range []string{
			"/clusters/other/api/v1/secrets", "/clusters/e2e/api/v1/secrets", "/other",
			"/api/%2E%2E/%2E%2E/other/api/v1/secrets", "/api/..%2F..%2Fother/api/v1/secrets", "//other/api/v1/secrets",
		} {
			a := alice.viaFoyer(ctx, http.MethodGet, path, nil, nil)
			Expect(a.Code).To(BeElementOf(http.StatusBadRequest, http.StatusNotFound), "%s: %s", path, a.Body)
			Expect(a.Header.Get("Krm-Foyer-Interruption")).NotTo(BeEmpty(), "%s was answered past krm-foyer: %s", path, a.Body)
			assertNeverAudited(ctx, a.Marker)
		}
	})

	It("names the user, and streams, from there", func(ctx SpecContext) {
		ns := fx.namespace()
		fx.grant(ns, bobK8sName, "configmaps", "get", "list", "watch")
		fx.grant(ns, bobK8sName, "notes.hello.krm-foyer.example", "get", "list", "watch")
		createConfigMaps(ns, "own")
		createNotes(ns, "shared")
		bob := signInWith(ctx, fx.pathBrowser(), bob)

		a := bob.b.get(ctx, "/auth/whoami")
		Expect(a.Code).To(Equal(http.StatusOK), "%s", a.Body)
		var who whoamiAnswer
		Expect(json.Unmarshal(a.Body, &who)).To(Succeed())
		Expect(who.UserInfo.Username).To(Equal(bobK8sName))

		By("bob's own watch of ConfigMaps, and the shared one of notes, live")
		own, shared := bob.open(ctx, configMapStream(ns)), bob.open(ctx, noteStream(ns))
		own.until("synced")
		shared.until("synced")
		fx.kubectl("-n", ns, "patch", "configmap", "own", "--type=merge", "-p", `{"data":{"text":"changed"}}`)
		fx.kubectl("-n", ns, "patch", "notes.hello.krm-foyer.example", "shared", "--type=merge", "-p", `{"spec":{"text":"changed"}}`)
		changed := own.until("modified")
		Expect(changed[len(changed)-1].Object.Data).To(HaveKeyWithValue("text", "changed"))
		changed = shared.until("modified")
		Expect(changed[len(changed)-1].Object.Spec).To(HaveKeyWithValue("text", "changed"))

		By("the notes watched as the shared identity, not as bob")
		// A watch is in the audit log once it has ended.
		_ = shared.resp.Body.Close()
		_, _ = shared.end(10 * time.Second)
		var events []auditEvent
		eventually(ctx, func() []auditEvent {
			events = fx.audited("/apis/hello.krm-foyer.example/v1/namespaces/" + ns + "/notes?")
			return events
		}).ShouldNot(BeEmpty())
		for _, e := range events {
			Expect(e.User.Username).To(Equal(fx.sharedAccount), "%s %s", e.Verb, e.RequestURI)
		}
	})

	It("refuses a shared stream to a user RBAC does not let watch, from there too", func(ctx SpecContext) {
		ns := fx.namespace() // no grant for alice here
		createNotes(ns, "hidden")
		alice := signInWith(ctx, fx.pathBrowser(), alice)
		s := alice.open(ctx, noteStream(ns))
		e := s.krmEvent()
		Expect(e.Type).To(Equal("error"))
		Expect(e.Code).To(Equal("FORBIDDEN"))
		Expect(s.read.String()).NotTo(ContainSubstring("hidden"))

		By("alice's token went with the review of who alice is, and nothing else")
		var events []auditEvent
		eventually(ctx, func() []auditEvent { events = fx.audited(s.Marker); return events }).ShouldNot(BeEmpty())
		for _, ev := range events {
			Expect(ev.User.Username).To(Equal(aliceK8sName))
			Expect(ev.RequestURI).To(Equal("/apis/authentication.k8s.io/v1/selfsubjectreviews"))
		}
	})
})
