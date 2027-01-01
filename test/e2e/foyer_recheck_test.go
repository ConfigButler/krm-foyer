//go:build e2e

package e2e

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The series that rechecks of open answers are read by.
const (
	cutForAccessEnded = `krm_foyer_responses_cut_short_total{cause="access_ended"}`
	selfChecksAsked   = `krm_foyer_access_checks_total{identity="user",result="allowed",source="api_server"}`
	selfChecksReused  = `krm_foyer_access_checks_total{identity="user",result="allowed",source="cache"}`
)

// recheckAgent is the User-Agent of krm-foyer's own questions, which finds them in the
// audit log.
const recheckAgent = "krm-foyer recheck"

// Kubernetes checks a watch when it starts and never again. krm-foyer asks again while an
// answer is open (docs/bounds.md, "The recheck"), so lost access ends it. These use the
// brief instance, which asks every 2 seconds and reuses an answer for 1; it cuts any
// response short after 20 seconds, so each spec ends well before that.
var _ = Describe("krm-foyer's rechecks", Label("foyer"), func() {
	// within is the interval, the reuse of an answer, and a generous margin for the review
	// and for kubectl.
	const within = 8 * time.Second

	It("ends a native watch in every spelling, a followed log and a stream once RBAC no longer allows them", func(ctx SpecContext) {
		ns := fx.namespace()
		createConfigMaps(ns, "first")
		revoke := fx.grant(ns, bobK8sName, "configmaps", "get", "list", "watch")
		revokeLog := fx.grant("fixture", bobK8sName, "pods/log", "get")
		DeferCleanup(revokeLog) // That namespace stays, and so would a grant of a spec that failed.
		pod := strings.TrimSpace(fx.kubectl("-n", "fixture", "get", "pods", "-l", "app=hello-web", "-o", "jsonpath={.items[0].metadata.name}"))
		Expect(pod).NotTo(BeEmpty())

		configMaps := "/api/v1/namespaces/" + ns + "/configmaps"
		native := []string{ // the spellings docs/bounds.md lists
			configMaps + "?watch=1",
			configMaps + "?watch=yes",
			configMaps + "?watch",
			configMaps + "?%77atch=1",
			configMaps + "?watch=0;x&watch=TRUE",
			"/api/v1/watch/namespaces/" + ns + "/configmaps",
			"/api/v1/namespaces/fixture/pods/" + pod + "/log?follow=true&tailLines=1",
		}
		cutBefore := fx.briefMetric(cutForAccessEnded)
		// The brief instance allows a session two requests at once, so each pair has a
		// session of its own.
		users := make([]user, (len(native)+1)/2)
		inParallel(len(users), len(users), func(i int) { users[i] = signInBrief(ctx, bob) })
		opened := time.Now()
		open := make([]*stream, len(native))
		for i, path := range native {
			open[i] = users[i/2].watch(ctx, path)
			Expect(open[i].resp.StatusCode).To(Equal(http.StatusOK), path)
		}
		live := users[0].open(ctx, configMapStream(ns))
		live.until("synced")

		By("each of them outliving several checks while bob may read it")
		time.Sleep(time.Until(opened.Add(6 * time.Second)))
		Expect(fx.briefMetric(cutForAccessEnded)).To(Equal(cutBefore), "an answer was cut short while its user may read it")
		fx.kubectl("-n", ns, "patch", "configmap", "first", "--type=merge", "-p", `{"data":{"text":"still allowed"}}`)
		live.until("modified")

		revoke()
		revokeLog()
		revoked := time.Now()

		By("the stream ending with FORBIDDEN, and the rest cut short")
		seen := live.until("error")
		last := seen[len(seen)-1]
		Expect(last.Code).To(Equal("FORBIDDEN"))
		Expect(last.Terminal).To(BeTrue())
		Expect(time.Since(revoked)).To(BeNumerically("<", within))
		_, err := live.end(5 * time.Second)
		Expect(err).NotTo(HaveOccurred(), "a terminal event ends the stream cleanly")
		for i, s := range open {
			at, err := s.end(within)
			Expect(err).To(HaveOccurred(), "%s ended cleanly; a response cut short is aborted", native[i])
			Expect(at.Sub(revoked)).To(BeNumerically("<", within), native[i])
		}
		Expect(fx.briefMetric(cutForAccessEnded)).To(Equal(cutBefore+float64(len(native))), "something else ended one of them")

		By("a retry getting Kubernetes' own 403")
		again := users[0].b.do(ctx, http.MethodGet, "/k8s"+native[0], nil, nil)
		Expect(again.Code).To(Equal(http.StatusForbidden))
		Expect(again.Header.Get("Krm-Foyer-Interruption")).To(BeEmpty())

		By("the audit log: each watch was cancelled there, and every question was bob's own")
		for _, s := range open {
			assertCancelledUpstream(ctx, s.Marker, bobK8sName)
		}
		var questions []auditEvent
		eventually(ctx, func() []auditEvent {
			questions = nil
			for _, e := range fx.audited(recheckAgent) {
				if e.RequestReceivedTimestamp.After(opened) {
					questions = append(questions, e)
				}
			}
			return questions
		}).ShouldNot(BeEmpty())
		for _, e := range questions {
			Expect(e.RequestURI).To(HavePrefix("/apis/authorization.k8s.io/v1/selfsubjectaccessreviews"))
			Expect(e.User.Username).To(Equal(bobK8sName))
			Expect(e.ImpersonatedUser).To(BeNil())
		}
	})

	It("leaves a user whose role names one object their watch and their stream of it", func(ctx SpecContext) {
		ns := fx.namespace()
		createConfigMaps(ns, "menu", "secret-to-bob")
		fx.kubectl("-n", ns, "create", "role", "menu", "--verb=list,watch", "--resource=configmaps", "--resource-name=menu")
		fx.kubectl("-n", ns, "create", "rolebinding", "menu", "--role=menu", "--user="+bobK8sName)
		bob := signInBrief(ctx, bob)
		askedBefore, cutBefore := fx.briefMetric(selfChecksAsked), fx.briefMetric(cutForAccessEnded)

		native := bob.watch(ctx, "/api/v1/namespaces/"+ns+"/configmaps?watch=1&fieldSelector="+url.QueryEscape("metadata.name=menu"))
		Expect(native.resp.StatusCode).To(Equal(http.StatusOK))
		Expect(native.event()).To(ContainSubstring(`"name":"menu"`))
		live := bob.open(ctx, configMapStream(ns)+"&name=menu")
		live.until("synced")

		By("the same role allowing no watch of them all")
		all := bob.b.do(ctx, http.MethodGet, "/k8s/api/v1/namespaces/"+ns+"/configmaps?watch=1", nil, nil)
		Expect(all.Code).To(Equal(http.StatusForbidden))

		By("past several checks")
		eventually(ctx, func() float64 { return fx.briefMetric(selfChecksAsked) - askedBefore }).Should(BeNumerically(">=", 3))
		fx.kubectl("-n", ns, "patch", "configmap", "menu", "--type=merge", "-p", `{"data":{"text":"still open"}}`)
		Expect(native.event()).To(ContainSubstring("still open"))
		changed := live.until("modified")
		Expect(changed[len(changed)-1].Object.Data).To(HaveKeyWithValue("text", "still open"))
		Expect(fx.briefMetric(cutForAccessEnded)).To(Equal(cutBefore))
		_ = native.resp.Body.Close()
		_ = live.resp.Body.Close()
		_, _ = io.Copy(io.Discard, live.body)
	})
})
