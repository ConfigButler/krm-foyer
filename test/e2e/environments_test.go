//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/chromedp/chromedp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const environmentRequests = "/apis/environments.krm-foyer.example/v1/namespaces/environments/environmentrequests"

// environmentRequest is what a requester sends. A status in it is a forgery.
func environmentRequest(name, requester, size string, status map[string]any) []byte {
	body := map[string]any{
		"apiVersion": "environments.krm-foyer.example/v1", "kind": "EnvironmentRequest",
		"metadata": map[string]any{"name": name},
		"spec":     map[string]any{"requester": requester, "size": size},
	}
	if status != nil {
		body["status"] = status
	}
	return must(json.Marshal(body))
}

// environmentName is a name for a request, and cleans up what comes of it. The operator
// removes nothing.
func environmentName() string {
	name := "e2e-" + randomID()
	DeferCleanup(func() {
		fx.kubectl("-n", "environments", "delete", "environmentrequests", name, "--ignore-not-found")
		fx.kubectl("delete", "namespace", "env-"+name, "--ignore-not-found", "--wait=false")
	})
	return name
}

// environmentStage is what u reads, through krm-foyer, of how the request is doing: the
// reasons of its conditions, in order.
func environmentStage(ctx context.Context, u user, name string) string {
	GinkgoHelper()
	a := u.viaFoyer(ctx, http.MethodGet, environmentRequests+"/"+name, nil, nil)
	Expect(a.Code).To(Equal(http.StatusOK), "%s", a.Body)
	var r struct {
		Status struct {
			Conditions []struct{ Type, Status, Reason string }
		}
	}
	Expect(a.decode(&r)).To(Succeed())
	var said []string
	for _, c := range r.Status.Conditions {
		said = append(said, c.Type+"="+c.Status+" "+c.Reason)
	}
	return strings.Join(said, ", ")
}

// A second application, whose resource krm-foyer has never heard of and whose work is done by
// a controller of its own. What it adds to the claims is that a request made through krm-foyer
// is its maker's, that its answer is the operator's alone, and that krm-foyer needed nothing
// for either (docs/vision.md, "A person asks, a controller answers").
var _ = Describe("The environments example's resource and operator", Label("foyer"), func() {
	const made = "Accepted=True WithinLimits, Ready=True Created"

	It("gives a requester an environment that is theirs alone", func(ctx SpecContext) {
		alice, bob := signIn(ctx, alice), signIn(ctx, bob)
		name := environmentName()
		at := "/api/v1/namespaces/env-" + name + "/configmaps"
		Expect(alice.viaFoyer(ctx, http.MethodPost, at, configMap("mine"), nil).Code).To(Equal(http.StatusForbidden))

		a := alice.viaFoyer(ctx, http.MethodPost, environmentRequests, environmentRequest(name, aliceK8sName, "small", nil), nil)
		Expect(a.Code).To(Equal(http.StatusCreated), "%s", a.Body)
		eventually(ctx, func() string { return environmentStage(ctx, alice, name) }).Should(Equal(made))

		eventually(ctx, func() int { return alice.viaFoyer(ctx, http.MethodPost, at, configMap("mine"), nil).Code }).Should(Equal(http.StatusCreated))
		Expect(bob.viaFoyer(ctx, http.MethodGet, at, nil, nil).Code).To(Equal(http.StatusForbidden))
	})

	It("takes a request only in the name of whoever makes it", func(ctx SpecContext) {
		bob := signIn(ctx, bob)
		name := environmentName()
		for _, requester := range []string{aliceK8sName, bob.name, ""} {
			a := bob.viaFoyer(ctx, http.MethodPost, environmentRequests, environmentRequest(name, requester, "small", nil), spoofedIdentity)
			Expect(a.Code).To(Equal(http.StatusForbidden), "as %q: %s", requester, a.Body)
			Expect(string(a.Body)).To(ContainSubstring("must be you, " + bobK8sName))
		}
	})

	It("leaves the answer to the operator", func(ctx SpecContext) {
		alice := signIn(ctx, alice)
		name := environmentName()
		now := time.Now().UTC().Format(time.RFC3339)
		forged := map[string]any{"namespace": "kube-system", "conditions": []map[string]any{
			{"type": "Accepted", "status": "True", "reason": "Forged", "message": "-", "lastTransitionTime": now},
			{"type": "Ready", "status": "True", "reason": "Forged", "message": "-", "lastTransitionTime": now},
		}}
		// A large one, which the operator rejects: the forgery must not get past that.
		a := alice.viaFoyer(ctx, http.MethodPost, environmentRequests, environmentRequest(name, aliceK8sName, "large", forged), nil)
		Expect(a.Code).To(Equal(http.StatusCreated), "%s", a.Body)
		Expect(string(a.Body)).NotTo(ContainSubstring("Forged"))

		merge := http.Header{"Content-Type": {"application/merge-patch+json"}}
		patch := must(json.Marshal(map[string]any{"status": forged}))
		for _, path := range []string{"/" + name + "/status", "/" + name} {
			a = alice.viaFoyer(ctx, http.MethodPatch, environmentRequests+path, patch, merge)
			Expect(a.Code).To(Equal(http.StatusForbidden), "%s: %s", path, a.Body)
		}
		eventually(ctx, func() string { return environmentStage(ctx, alice, name) }).Should(Equal("Accepted=False TooLarge"))
	})

	// The operator stops between the decision and the work, and starts again with nothing but
	// what the cluster says. A second request under a name whose environment exists gets no
	// part of it.
	It("finishes after its operator restarts, and never gives one environment twice", func(ctx SpecContext) {
		alice, bob := signIn(ctx, alice), signIn(ctx, bob)
		name := environmentName()
		operator := func(replicas string) {
			fx.kubectl("-n", "environments", "scale", "deployment/environments-operator", "--replicas="+replicas)
			fx.kubectl("-n", "environments", "rollout", "status", "deployment/environments-operator", "--timeout=60s")
		}
		DeferCleanup(func() { operator("1") })
		stop := func() {
			operator("0")
			fx.kubectl("-n", "environments", "wait", "--for=delete", "pod", "-l", "app=environments-operator", "--timeout=30s")
		}

		stop()
		a := alice.viaFoyer(ctx, http.MethodPost, environmentRequests, environmentRequest(name, aliceK8sName, "small", nil), nil)
		Expect(a.Code).To(Equal(http.StatusCreated), "%s", a.Body)
		Consistently(func() string { return environmentStage(ctx, alice, name) }).WithTimeout(2*time.Second).WithPolling(250*time.Millisecond).
			Should(BeEmpty(), "a request nobody answers is pending")

		operator("1")
		eventually(ctx, func() string { return environmentStage(ctx, alice, name) }).WithPolling(100 * time.Millisecond).
			Should(HavePrefix("Accepted=True"))
		stop()
		operator("1")
		eventually(ctx, func() string { return environmentStage(ctx, alice, name) }).Should(Equal(made))

		fx.kubectl("-n", "environments", "delete", "environmentrequests", name)
		a = bob.viaFoyer(ctx, http.MethodPost, environmentRequests, environmentRequest(name, bobK8sName, "small", nil), nil)
		Expect(a.Code).To(Equal(http.StatusCreated), "%s", a.Body)
		eventually(ctx, func() string { return environmentStage(ctx, bob, name) }).
			Should(Equal("Accepted=True WithinLimits, Ready=False NameTaken"))
		Expect(bob.viaFoyer(ctx, http.MethodGet, "/api/v1/namespaces/env-"+name+"/configmaps", nil, nil).Code).
			To(Equal(http.StatusForbidden))
	}, NodeTimeout(3*time.Minute))
})

// expectStage waits for the page to show the request name at stage, and returns its text.
func expectStage(tab context.Context, name, stage string) string {
	GinkgoHelper()
	sel := `#requests li[data-name="` + name + `"][data-stage="` + stage + `"]`
	run(tab, chromedp.WaitVisible(chromedp.CSS(sel)))
	return read(tab, chromedp.Text(chromedp.CSS(sel)))
}

// The page, used as a person uses it. Its subject is what a page must not say: that something
// was done when it was only received, and that something failed when nobody knows.
var _ = Describe("The environments example", Label("browser"), Ordered, func() {
	var tab context.Context

	BeforeAll(func(ctx SpecContext) { tab = startBrowser(ctx) }, NodeTimeout(time.Minute))

	fill := func(name, size, purpose string) {
		GinkgoHelper()
		run(tab, typeInto("#name", name), typeInto("#size", size), typeInto("#purpose", purpose))
	}
	field := func(id string) string {
		GinkgoHelper()
		return read(tab, chromedp.Value(chromedp.ID(id)))
	}
	// The button takes no click while a request is on its way, and the answer to an earlier
	// request must not pass for the answer to this one.
	ask := chromedp.Steps(
		chromedp.WaitEnabled(chromedp.ID("ask")),
		chromedp.Evaluate[chromedp.Void](`(() => {
			const status = document.getElementById('status');
			status.textContent = '';
			status.dataset.outcome = '';
		})()`),
		chromedp.Click(chromedp.ID("ask")),
	)
	signInHere := func(who string) {
		GinkgoHelper()
		run(tab, chromedp.WaitVisible(chromedp.ID("sign-in")), chromedp.Click(chromedp.ID("sign-in")))
		signInAtDex(tab, who)
		run(tab, chromedp.WaitVisible(chromedp.ID("signed-in")))
		expectLive(tab, "live")
	}
	uid := func(name string) string {
		GinkgoHelper()
		return fx.kubectl("-n", "environments", "get", "environmentrequests", name, "-o", "jsonpath={.metadata.uid}")
	}

	It("shows every stage of a request as its operator reports it", func() {
		run(tab, chromedp.Navigate(fx.foyerURL+"/environments/"))
		signInHere(alice)
		name := environmentName()
		fill(name, "small", "to try it")
		run(tab, ask)
		expectStatus(tab, "ok", "was received")
		expectStage(tab, name, "accepted")
		Expect(expectStage(tab, name, "ready")).To(ContainSubstring("What you may do in env-" + name))
		Expect(field("name")).To(BeEmpty())

		By("a rejection, with the operator's reason")
		large := environmentName()
		fill(large, "large", "")
		run(tab, ask)
		Expect(expectStage(tab, large, "rejected")).To(ContainSubstring("TooLarge"))

		By("a failure, which is another thing")
		taken := environmentName()
		fx.kubectl("create", "namespace", "env-"+taken)
		fill(taken, "small", "")
		run(tab, ask)
		Expect(expectStage(tab, taken, "failed")).To(ContainSubstring("NameTaken"))
	})

	// The answer is lost on the way back: the request is stored, and the page is not told.
	It("finds out what became of a request whose answer was lost", func() {
		name := environmentName()
		fill(name, "small", "sent once")
		run(tab, chromedp.Evaluate[chromedp.Void](`(() => {
			const real = window.fetch;
			window.fetch = async (url, init) => {
				const res = await real(url, init);
				if (init?.method !== 'POST') return res;
				window.fetch = real;
				throw new TypeError('the connection broke');
			};
		})()`), ask)
		expectStatus(tab, "ok", "was received")
		Expect(uid(name)).NotTo(BeEmpty())
		expectStage(tab, name, "ready")
	})

	// The request is held until the next one is half typed.
	It("does not clear away what was typed while a request was on its way", func() {
		name := environmentName()
		fill(name, "small", "the first")
		run(tab, chromedp.Evaluate[chromedp.Void](`(() => {
			const real = window.fetch;
			const held = new Promise((release) => { window.release = release; });
			window.fetch = async (url, init) => {
				if (init?.method !== 'POST') return real(url, init);
				window.fetch = real;
				await held;
				return real(url, init);
			};
		})()`), ask)
		fill("the-next", "large", "half a sentence")
		run(tab, chromedp.Evaluate[chromedp.Void](`window.release()`))
		expectStatus(tab, "ok", name+" was received")
		Expect([]string{field("name"), field("size"), field("purpose")}).
			To(Equal([]string{"the-next", "large", "half a sentence"}))
		Expect(inPage(tab, `JSON.stringify(sessionStorage)`)).To(ContainSubstring("half a sentence"))
	})

	It("works without its draft, when the browser refuses storage or the draft is broken", func() {
		name := environmentName()
		run(tab, chromedp.Evaluate[chromedp.Void](`(() => {
			for (const f of ['getItem', 'setItem', 'removeItem']) {
				Storage.prototype[f] = () => { throw new DOMException('refused', 'SecurityError'); };
			}
		})()`))
		fill(name, "small", "")
		run(tab, ask)
		expectStatus(tab, "ok", name+" was received")
		Expect(field("name")).To(BeEmpty())

		// Loading the page again gives storage back.
		for _, broken := range []string{`{`, `{"me":"` + aliceK8sName + `"}`, `{"me":"` + aliceK8sName + `","typed":{"name":7}}`} {
			run(tab, chromedp.Navigate(fx.foyerURL+"/environments/"), chromedp.WaitVisible(chromedp.ID("signed-in")))
			Expect(inPage(tab, `sessionStorage.setItem('environments-draft', `+strconv.Quote(broken)+`), 'set'`)).To(Equal("set"))
			run(tab, chromedp.Navigate(fx.foyerURL+"/environments/"), chromedp.WaitVisible(chromedp.ID("signed-in")))
			expectLive(tab, "live")
			Expect(field("name")).To(BeEmpty(), "%s", broken)
		}
	})

	It("keeps what was typed when a request is not there, and sends it once when asked again", func() {
		name := environmentName()
		fill(name, "small", "kept")
		run(tab, chromedp.Evaluate[chromedp.Void](`(() => {
			const real = window.fetch;
			window.fetch = async (url, init) => {
				if (init?.method !== 'POST') return real(url, init);
				window.fetch = real;
				throw new TypeError('the connection broke');
			};
		})()`), ask)
		expectStatus(tab, "unknown", "may still arrive")
		Expect(field("purpose")).To(Equal("kept"))
		run(tab, ask)
		expectStatus(tab, "ok", "was received")
		first := uid(name)

		// The same again is the same request, and another under its name is refused.
		fill(name, "small", "kept")
		run(tab, ask)
		expectStatus(tab, "ok", "was received")
		fill(name, "small", "something else")
		run(tab, ask)
		expectStatus(tab, "conflict", "another request")
		Expect(uid(name)).To(Equal(first))
	})

	It("keeps what alice typed across signing in again, and shows bob neither that nor her requests", func() {
		signOutElsewhere := func() {
			GinkgoHelper()
			other, closeOther := chromedp.NewContext(tab)
			defer closeOther()
			Expect(chromedp.Do(other)).To(Succeed())
			run(other,
				chromedp.Navigate(fx.foyerURL+"/environments/"),
				chromedp.WaitVisible(chromedp.ID("logout")),
				chromedp.Click(chromedp.ID("logout")),
				chromedp.WaitVisible(chromedp.ID("sign-out-here")),
				chromedp.Click(chromedp.ID("sign-out-here")),
			)
			expectStatus(tab, "signed-out", "signed out")
		}
		// A request of alice's that is there all along, for bob not to see.
		hers := environmentName()
		fill(hers, "large", "")
		run(tab, ask)
		expectStage(tab, hers, "rejected")

		fill("not-sent-yet", "large", "half a sentence")
		signOutElsewhere()
		signInHere(alice)
		Expect([]string{field("name"), field("size"), field("purpose")}).
			To(Equal([]string{"not-sent-yet", "large", "half a sentence"}))
		expectStage(tab, hers, "rejected")

		signOutElsewhere()
		signInHere(bob)
		Expect(field("name")).To(BeEmpty())
		Expect(field("purpose")).To(BeEmpty())
		Expect(inPage(tab, `JSON.stringify(sessionStorage)`)).To(Equal("{}"))
		Expect(read(tab, chromedp.Evaluate[int](`document.querySelectorAll('#requests li').length`))).
			To(BeZero(), "bob made no request, and sees alice's")
	})

	// The live view is a native watch, so what stops it is Kubernetes' own 403.
	It("says that Kubernetes refuses, where bob may not read, instead of showing nothing", func() {
		ns := fx.namespace()
		run(tab, chromedp.Navigate(fx.foyerURL+"/environments/?namespace="+ns))
		expectStatus(tab, "refused", `User "oidc:bob@example.com" cannot list resource "environmentrequests"`)
		expectLive(tab, "terminal")
	})
})
