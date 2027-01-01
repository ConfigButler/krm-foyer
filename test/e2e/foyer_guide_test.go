//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// docs/gateway-api.md, followed as it is written (gateway-guide.sh): a Gateway of a platform
// team's, and krm-foyer and its application in a namespace of their own.
var _ = Describe("The guide to an existing Gateway", Label("foyer"), func() {
	It("leads to a krm-foyer where a person signs in and works as themselves", func(ctx SpecContext) {
		ns := fx.namespace()
		fx.grant(ns, aliceK8sName, "configmaps", "get", "list", "watch", "create")
		alice := signInWith(ctx, fx.browserVia(fx.guideTransport), alice)

		who := alice.b.get(ctx, "/auth/whoami")
		Expect(who.Code).To(Equal(http.StatusOK), "%s", who.Body)
		Expect(string(who.Body)).To(ContainSubstring(aliceK8sName))

		app := alice.b.get(ctx, "/")
		Expect(app.Code).To(Equal(http.StatusOK), "%s", app.Body)
		Expect(string(app.Body)).To(And(HavePrefix("workspaces-frontend "), HaveSuffix("cookie=no\n")))

		stream := alice.open(ctx, configMapStream(ns))
		opened := time.Now()
		Expect(stream.resp.StatusCode).To(Equal(http.StatusOK))
		stream.until("synced")
		time.Sleep(time.Until(opened.Add(envoyDefaultTimeout + 3*time.Second)))
		created := alice.b.do(ctx, http.MethodPost, "/k8s/api/v1/namespaces/"+ns+"/configmaps", configMap("by-the-guide"), alice.proof())
		Expect(created.Code).To(Equal(http.StatusCreated), "%s", created.Body)
		assertAuditedAs(ctx, created.Marker, aliceK8sName, http.StatusCreated)
		added := stream.until("added")
		Expect(added[len(added)-1].Object.Metadata.Name).To(Equal("by-the-guide"))
	})

	It("lets no other namespace put a page on the application's host", func(ctx SpecContext) {
		ns := fx.namespace()
		fx.kubectlApply(fmt.Sprintf(`apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: intruder, namespace: %s}
spec:
  parentRefs: [{name: public, namespace: platform}]
  hostnames: [foyer.localhost]
  rules:
    - matches: [{path: {type: PathPrefix, value: /intruder}}]
      filters: [{type: RequestRedirect, requestRedirect: {hostname: evil.example}}]
`, ns))
		eventually(ctx, func() string {
			return fx.kubectl("-n", ns, "get", "httproute", "intruder", "-o",
				`jsonpath={.status.parents[*].conditions[?(@.type=="Accepted")].reason}`)
		}).Should(Equal("NotAllowedByListeners"))
		a := fx.browserVia(fx.guideTransport).get(ctx, "/intruder")
		Expect(a.Code).To(Equal(http.StatusOK), "the application's own: %s", a.Body)
		Expect(string(a.Body)).To(HavePrefix("workspaces-frontend request=/intruder "))
	})

	It("lets only the Gateway's own pods reach krm-foyer", func() {
		var policy struct {
			Spec struct {
				Ingress []struct {
					From []json.RawMessage `json:"from"`
				} `json:"ingress"`
			} `json:"spec"`
		}
		Expect(json.Unmarshal([]byte(fx.kubectl("-n", "workspaces", "get", "networkpolicy", "krm-foyer", "-o", "json")), &policy)).To(Succeed())
		Expect(policy.Spec.Ingress).NotTo(BeEmpty())
		Expect(policy.Spec.Ingress[0].From).To(HaveLen(1))

		// From another pod, which reaches the main krm-foyer, and may not reach this one.
		directly := func(namespace string) string {
			return strings.TrimSpace(fx.kubectl("-n", "fixture", "exec", "deployment/hello-web", "--", "sh", "-c",
				`curl -sk -m 5 -o /dev/null -w "%{http_code} " "https://krm-foyer.$1.svc/auth/session"; echo "exit=$?"`, "sh", namespace))
		}
		Expect(directly("krm-foyer")).To(Equal("401 exit=0"))
		Expect(directly("workspaces")).To(MatchRegexp(`^000 exit=(7|28)$`))
	})
})
