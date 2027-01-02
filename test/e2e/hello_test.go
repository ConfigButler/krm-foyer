//go:build e2e

package e2e

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// headlessShell is Chromium for the browser specs, driven over the DevTools protocol.
const headlessShell = "chromedp/headless-shell:162.0.8222.0@sha256:5bac7fd95484852a284ca0887232e8792d7c4cd9919f97a29c2ec9a501223a08"

// The hello example, used the way a person uses it: in a real browser, through the front
// door, with Dex's own login form. This is the claim that krm-foyer is usable, not only
// correct: an application with no backend of its own signs in, reads and changes a
// resource, and shows Kubernetes' 403 and 409 answers, and its script never holds a
// credential.
//
// The browser shares this container's network namespace, so foyer.localhost and
// dex.localhost resolve to loopback and reach the port-forwards (port-forward.sh), exactly
// as a person's browser does through VS Code's forwarding.
var _ = Describe("The hello example", Label("browser"), Ordered, func() {
	var (
		tab context.Context
		ns  string
	)

	BeforeAll(func(ctx SpecContext) {
		tab = startBrowser(ctx)
		ns = fx.namespace()
		fx.grant(ns, aliceK8sName, "notes.hello.krm-foyer.example", "get", "list", "watch", "create", "patch")
		fx.grant(ns, bobK8sName, "notes.hello.krm-foyer.example", "get", "list", "watch")
	}, NodeTimeout(2*time.Minute))

	noteText := func(name string) string {
		return fx.kubectl("-n", ns, "get", "notes.hello.krm-foyer.example", name, "-o", "jsonpath={.spec.text}")
	}

	It("signs alice in through Dex and lists the notes she may read", func() {
		run(tab, chromedp.Navigate(fx.foyerURL+"/?namespace="+ns))
		run(tab, chromedp.WaitVisible(chromedp.ID("sign-in")), chromedp.Click(chromedp.ID("sign-in")))
		signInAtDex(tab, alice)

		// Back where she started, namespace included: the return path survived the trip.
		run(tab, chromedp.WaitVisible(chromedp.ID("signed-in")))
		Expect(read(tab, chromedp.Location())).To(Equal(fx.foyerURL + "/?namespace=" + ns))
		Expect(read(tab, chromedp.Text(chromedp.ID("who")))).To(Equal(alice))
		expectStatus(tab, "ok", "0 notes")
	})

	It("keeps every credential out of the page's reach", func() {
		Expect(inPage(tab, `document.cookie`)).To(BeEmpty(), "the session cookie must be HttpOnly")
		Expect(inPage(tab, `JSON.stringify([localStorage, sessionStorage])`)).To(Equal("[{},{}]"))
		sessionAnswer := inPage(tab, `fetch('/auth/session').then(r => r.text())`)
		Expect(sessionAnswer).To(ContainSubstring(`"authenticated":true`))
		Expect(sessionAnswer).NotTo(MatchRegexp(jwtShape))
	})

	It("creates and edits a note as alice", func() {
		run(tab,
			chromedp.SetValue(chromedp.ID("new-name"), "groceries"),
			chromedp.SetValue(chromedp.ID("new-text"), "milk"),
			chromedp.Click(chromedp.ID("create")),
		)
		expectStatus(tab, "ok", "Created groceries.")
		Expect(noteText("groceries")).To(Equal("milk"))
		// The new note reaches the list through the stream, like anyone else's.
		expectEditor(tab, "groceries", "milk")

		run(tab,
			typeInto(`li[data-name="groceries"] textarea`, "milk, eggs"),
			chromedp.Click(chromedp.CSS(`li[data-name="groceries"] .save`)),
		)
		expectStatus(tab, "ok", "Saved groceries.")
		Expect(noteText("groceries")).To(Equal("milk, eggs"))
	})

	It("shows a change made elsewhere as it happens, without reloading", func() {
		fx.kubectl("-n", ns, "patch", "notes.hello.krm-foyer.example", "groceries",
			"--type=merge", "-p", `{"spec":{"text":"bread"}}`)
		expectEditor(tab, "groceries", "bread")
	})

	// krm-stream's store merges what arrives into what the user is typing: a change to
	// the same text is a conflict the page shows, and nothing is overwritten either way
	// until the user decides.
	It("shows a change to a note alice is editing as a conflict, and lets her take it", func() {
		run(tab, typeInto(`li[data-name="groceries"] textarea`, "bread, unsaved"))
		fx.kubectl("-n", ns, "patch", "notes.hello.krm-foyer.example", "groceries",
			"--type=merge", "-p", `{"spec":{"text":"bread, butter"}}`)

		run(tab, chromedp.WaitVisible(chromedp.CSS(`li[data-name="groceries"] .conflict`)))
		Expect(read(tab, chromedp.Text(chromedp.CSS(`li[data-name="groceries"] .conflict`)))).To(ContainSubstring("bread, butter"))
		Expect(read(tab, chromedp.Value(chromedp.CSS(`li[data-name="groceries"] textarea`)))).To(Equal("bread, unsaved"), "a change from elsewhere replaced what alice typed")
		Expect(noteText("groceries")).To(Equal("bread, butter"))

		run(tab,
			chromedp.Click(chromedp.CSS(`li[data-name="groceries"] .take-theirs`)),
			chromedp.WaitNotVisible(chromedp.CSS(`li[data-name="groceries"] .conflict`)),
		)
		expectEditor(tab, "groceries", "bread, butter")
	})

	// A change to what the stream does not show (the last-applied-configuration
	// annotation, which every projection removes) moves the resourceVersion without an
	// event, so the page holds an older one. Kubernetes answers the save with 409; the
	// page keeps alice's text, saves nothing behind her back, and catches up.
	It("shows a 409 when the note changed out of sight, and saves only when asked again", func() {
		fx.kubectl("-n", ns, "annotate", "notes.hello.krm-foyer.example", "groceries", "--overwrite",
			`kubectl.kubernetes.io/last-applied-configuration={"note":"changed out of sight"}`)
		run(tab,
			typeInto(`li[data-name="groceries"] textarea`, "milk, eggs, flour"),
			chromedp.Click(chromedp.CSS(`li[data-name="groceries"] .save`)),
		)
		expectStatus(tab, "conflict", "failed with 409")
		expectStatus(tab, "conflict", "save again")
		Expect(read(tab, chromedp.Value(chromedp.CSS(`li[data-name="groceries"] textarea`)))).To(Equal("milk, eggs, flour"))
		Expect(noteText("groceries")).To(Equal("bread, butter"))

		run(tab, chromedp.Click(chromedp.CSS(`li[data-name="groceries"] .save`)))
		expectStatus(tab, "ok", "Saved groceries.")
		Expect(noteText("groceries")).To(Equal("milk, eggs, flour"))
	})

	// Creating a note adds it to the list, and leaves every other editor as it was:
	// text typed and not saved yet is the user's, not the page's to throw away.
	It("keeps an unsaved edit when alice creates another note", func() {
		run(tab,
			typeInto(`li[data-name="groceries"] textarea`, "flour, unsaved"),
			chromedp.SetValue(chromedp.ID("new-name"), "chores"),
			chromedp.SetValue(chromedp.ID("new-text"), "sweep"),
			chromedp.Click(chromedp.ID("create")),
		)
		expectStatus(tab, "ok", "Created chores.")
		Expect(noteText("chores")).To(Equal("sweep"))
		expectEditor(tab, "chores", "sweep")

		Expect(read(tab, chromedp.Value(chromedp.CSS(`li[data-name="groceries"] textarea`)))).To(Equal("flour, unsaved"))
		names := chromedp.Evaluate[[]string](`[...document.querySelectorAll('#notes li')].map((li) => li.dataset.name)`)
		Expect(read(tab, names)).To(Equal([]string{"chores", "groceries"}), "in order of name")
		Expect(noteText("groceries")).To(Equal("milk, eggs, flour"))
	})

	// A cluster that refuses the token of a session that goes on: kcp does, for a workspace with
	// another login (foyer_kcp_test.go). This fixture's API server does not, so the tab is given
	// its answer, a 401 without krm-foyer's header. Signing in again would end at the same 401,
	// so the page must not ask for it.
	It("does not call alice signed out when only the cluster refuses her token", func() {
		other, closeOther := chromedp.NewContext(tab)
		DeferCleanup(closeOther)
		Expect(chromedp.Do(other)).To(Succeed()) // opens the tab: see startBrowser
		run(other, chromedp.Navigate(fx.foyerURL+"/?namespace="+ns))
		expectLive(other, "live")
		// What each part of the API answers from now on. /auth/session is krm-foyer's own.
		answer := func(k8s, stream int) {
			GinkgoHelper()
			inPage(other, fmt.Sprintf(`(() => {
				window.real ??= window.fetch;
				window.fetch = (url, init) => {
					const code = String(url).startsWith('/k8s/') ? %d : String(url).startsWith('/stream/') ? %d : 0;
					return code ? Promise.resolve(new Response('{"kind":"Status","message":"Unauthorized"}',
						{ status: code, headers: { 'Content-Type': 'application/json' } })) : window.real(url, init);
				};
				return '';
			})()`, k8s, stream))
		}
		save := func(text string) {
			GinkgoHelper()
			run(other, typeInto(`li[data-name="chores"] textarea`, text), chromedp.Click(chromedp.CSS(`li[data-name="chores"] .save`)))
		}
		stillIn := func() {
			GinkgoHelper()
			expectStatus(other, "not-known-here", "this cluster does not accept your login")
			Expect(inPage(other, `String(document.getElementById('signed-out').hidden)`)).To(Equal("true"), "the page offers to sign in")
			Expect(read(other, chromedp.Value(chromedp.CSS(`li[data-name="chores"] textarea`)))).To(HavePrefix("sweep, "))
		}

		answer(http.StatusUnauthorized, 0)
		save("sweep, mop")
		stillIn()

		By("nor when it is the live view that is refused, which a 409 makes the page open again")
		answer(http.StatusConflict, http.StatusUnauthorized)
		save("sweep, mop, dust")
		expectLive(other, "terminal")
		stillIn()
	})

	// The connection between the browser and krm-foyer drops, the way a network does:
	// the front door's port-forward is killed, so every connection through it breaks.
	// The session lives on in krm-foyer. krm-stream's client tries again, and once the
	// way is back the page has what changed meanwhile, and alice's draft is still hers.
	It("recovers when the connection drops, with what changed meanwhile and alice's draft", func(ctx SpecContext) {
		run(tab, typeInto(`li[data-name="groceries"] textarea`, "flour, still unsaved"))

		restored := false
		restore := func(ctx context.Context) {
			out, err := exec.CommandContext(ctx, "cluster/port-forward.sh").CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), "%s", out)
			restored = true
		}
		// Whatever happens below, the next specs need the way back.
		DeferCleanup(func(ctx SpecContext) {
			if !restored {
				restore(ctx)
			}
		})
		Expect(exec.CommandContext(ctx, "pkill", "-f", "^kubectl port-forward .*svc/front-door ").Run()).To(Succeed())
		expectLive(tab, "retrying")
		fx.kubectl("-n", ns, "patch", "notes.hello.krm-foyer.example", "chores",
			"--type=merge", "-p", `{"spec":{"text":"changed while alice was offline"}}`)

		restore(ctx)
		expectLive(tab, "live")
		expectEditor(tab, "chores", "changed while alice was offline")
		expectEditor(tab, "groceries", "flour, still unsaved")
	}, SpecTimeout(2*time.Minute))

	// Signing in again starts a new session with a new CSRF token, and a page loaded before
	// still holds the old one. Its changes must still work, and its way out.
	It("keeps saving and signs out after alice signs in again in another tab", func() {
		other, closeOther := chromedp.NewContext(tab)
		DeferCleanup(closeOther)
		Expect(chromedp.Do(other)).To(Succeed()) // opens the tab: see startBrowser
		signInAgain := func() {
			run(other, chromedp.Navigate(fx.foyerURL+"/auth/login?return_to=/"))
			signInAtDex(other, alice)
			run(other, chromedp.WaitVisible(chromedp.ID("signed-in")))
		}

		signInAgain()
		run(tab,
			typeInto(`li[data-name="groceries"] textarea`, "bread, butter"),
			chromedp.Click(chromedp.CSS(`li[data-name="groceries"] .save`)),
		)
		expectStatus(tab, "ok", "Saved groceries.")
		Expect(noteText("groceries")).To(Equal("bread, butter"))

		// Again, so the logout below starts from a stale token too.
		signInAgain()
	})

	It("signs alice out", func() {
		// To krm-foyer's own page, which asks where: see foyer_own_sessions_test.go.
		run(tab, chromedp.Click(chromedp.ID("logout")), chromedp.WaitVisible(chromedp.ID("here")), chromedp.Click(chromedp.ID("here")),
			chromedp.WaitVisible(chromedp.CSS(`a[href="/auth/login"]`)))
		Expect(read(tab, chromedp.Text(chromedp.CSS("h1")))).To(Equal("You are signed out"))

		run(tab, chromedp.Navigate(fx.foyerURL+"/?namespace="+ns), chromedp.WaitVisible(chromedp.ID("sign-in")))
	})

	It("shows bob, who may only read, Kubernetes' 403 when he edits", func() {
		run(tab, chromedp.Click(chromedp.ID("sign-in")))
		signInAtDex(tab, bob)
		run(tab, chromedp.WaitVisible(chromedp.ID("signed-in")))
		Expect(read(tab, chromedp.Text(chromedp.ID("who")))).To(Equal(bob))
		expectStatus(tab, "ok", "2 notes")
		expectEditor(tab, "groceries", "bread, butter")

		run(tab,
			typeInto(`li[data-name="groceries"] textarea`, "bob was here"),
			chromedp.Click(chromedp.CSS(`li[data-name="groceries"] .save`)),
		)
		// The message is the API server's own, naming bob: RBAC refused, not krm-foyer.
		expectStatus(tab, "refused", `User "oidc:bob@example.com" cannot patch resource "notes"`)
		Expect(noteText("groceries")).To(Equal("bread, butter"))
	})

	// The stream ends with the session: krm-foyer cuts it short, krm-stream's client
	// opens it again, gets the 401, and stops; the page says so.
	It("ends bob's live view when he signs out in another tab", func() {
		other, closeOther := chromedp.NewContext(tab)
		DeferCleanup(closeOther)
		Expect(chromedp.Do(other)).To(Succeed())
		run(other,
			chromedp.Navigate(fx.foyerURL+"/?namespace="+ns),
			chromedp.WaitVisible(chromedp.ID("logout")),
			chromedp.Click(chromedp.ID("logout")),
			chromedp.WaitVisible(chromedp.ID("here")),
			chromedp.Click(chromedp.ID("here")),
		)
		expectStatus(tab, "signed-out", "signed out")
		run(tab, chromedp.WaitVisible(chromedp.ID("sign-in")))
	})

	// A page is for one person (docs/frontend.md). Bob may do all that alice may, so only krm-foyer's
	// helper and the page itself keep apart what they see and do.
	It("does nothing as bob, and shows nothing of his, when he signs in under alice's open page", func() {
		ns := fx.namespace()
		for _, who := range []string{aliceK8sName, bobK8sName} {
			fx.grant(ns, who, "notes.hello.krm-foyer.example", "get", "list", "watch", "create", "patch")
		}
		tabs := make([]context.Context, 2)
		for i := range tabs {
			var closeTab context.CancelFunc
			tabs[i], closeTab = chromedp.NewContext(tab)
			DeferCleanup(closeTab)
			Expect(chromedp.Do(tabs[i])).To(Succeed()) // opens the tab: see startBrowser
		}
		environments, bobs := tabs[0], tabs[1]
		run(tab, chromedp.Navigate(fx.foyerURL+"/auth/login?return_to="+url.QueryEscape("/?namespace="+ns)))
		signInAtDex(tab, alice)
		run(tab, chromedp.WaitVisible(chromedp.ID("signed-in")))
		expectLive(tab, "live")
		run(tab, chromedp.SetValue(chromedp.ID("new-name"), "alices"), chromedp.SetValue(chromedp.ID("new-text"), "hers"), chromedp.Click(chromedp.ID("create")))
		expectEditor(tab, "alices", "hers")
		run(environments, chromedp.Navigate(fx.foyerURL+"/environments/"), chromedp.WaitVisible(chromedp.ID("signed-in")))
		expectLive(environments, "live")

		run(bobs, chromedp.Navigate(fx.foyerURL+"/auth/login?return_to="+url.QueryEscape("/?namespace="+ns)))
		signInAtDex(bobs, bob)
		run(bobs, chromedp.WaitVisible(chromedp.ID("signed-in")))
		Expect(read(bobs, chromedp.Text(chromedp.ID("who")))).To(Equal(bob))

		const says = "Somebody else has signed in in this browser since. Reload the page."
		for _, page := range []context.Context{tab, environments} {
			expectStatus(page, "refused", says)
			expectLive(page, "terminal")
		}
		run(bobs, chromedp.SetValue(chromedp.ID("new-name"), "bobs"), chromedp.SetValue(chromedp.ID("new-text"), "his"), chromedp.Click(chromedp.ID("create")))
		expectEditor(bobs, "bobs", "his")
		shown := chromedp.Evaluate[[]string](`[...document.querySelectorAll('#notes li')].map((li) => li.dataset.name)`)
		Expect(read(tab, shown)).To(Equal([]string{"alices"}), "alice's page shows what bob made")

		run(tab, typeInto(`li[data-name="alices"] textarea`, "hers, changed"), chromedp.Click(chromedp.CSS(`li[data-name="alices"] .save`)))
		expectStatus(tab, "refused", "Saving alices failed with 403. "+says)
		Expect(fx.kubectl("-n", ns, "get", "notes.hello.krm-foyer.example", "alices", "-o", "jsonpath={.spec.text}")).To(Equal("hers"))
		Expect(read(tab, chromedp.Value(chromedp.CSS(`li[data-name="alices"] textarea`)))).To(Equal("hers, changed"), "what alice typed is gone")
	})
})

// startBrowser starts Chromium in this container's network namespace and returns a tab
// in it. Both are gone when the spec tree is done. It trusts the front door's and Dex's
// certificates, and those in the files more names. It reaches the front door and Dex as a
// person's browser does, through the port-forwards, and Room Pass's two hosts, which share the
// front door's port but are Traefik's, at Traefik's NodePort.
func startBrowser(ctx context.Context, more ...string) context.Context {
	return startBrowserBehind(ctx, "", more...)
}

// startBrowserBehind is startBrowser with krm-foyer's name at door, the address of another ingress
// of the fixture, in place of the front door.
func startBrowserBehind(ctx context.Context, door string, more ...string) context.Context {
	// Trust exactly the certificates of the front door and Dex, by their public keys:
	// the fixture's CA is not in the browser's store.
	trusted := []string{
		spki(filepath.Join(fx.dir, "foyer", "tls.crt")),
		spki(filepath.Join(fx.dir, "tls", "dex.crt")),
	}
	for _, file := range more {
		trusted = append(trusted, spki(file))
	}
	rules := "MAP room.localhost:8443 " + fx.traefikAddr + ", MAP room-pass.localhost:8443 " + fx.traefikAddr
	if door != "" {
		rules += ", MAP foyer.localhost:8443 " + door
	}
	// This container: the devcontainer, or the CI job's container. Docker names it by
	// its hostname unless told otherwise.
	self, err := os.Hostname()
	Expect(err).NotTo(HaveOccurred())
	name := "krm-foyer-e2e-browser-" + randomID()
	out, err := exec.CommandContext(ctx, "docker", "run", "-d", "--rm", "--name", name,
		"--network", "container:"+self,
		// The browser itself, not the image's script, which splits an argument at its spaces.
		"--entrypoint", "/headless-shell/headless-shell", headlessShell,
		"--no-sandbox", "--use-gl=angle", "--use-angle=swiftshader", "--remote-debugging-port=9222",
		"--user-data-dir=/tmp/profile",
		"--ignore-certificate-errors-spki-list="+strings.Join(trusted, ","),
		"--host-resolver-rules="+rules,
	).CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "%s", out)
	DeferCleanup(func(ctx SpecContext) { _ = exec.CommandContext(ctx, "docker", "rm", "-f", name).Run() })

	devtools := "http://127.0.0.1:9222"
	Eventually(func() error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, devtools+"/json/version", nil)
		Expect(err).NotTo(HaveOccurred())
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		return err
	}).WithContext(ctx).WithTimeout(30 * time.Second).WithPolling(500 * time.Millisecond).Should(Succeed())

	allocator, cancelAllocator := remote.NewAllocator(context.Background(), devtools)
	tab, cancelTab := chromedp.NewContext(allocator)
	DeferCleanup(func() { cancelTab(); cancelAllocator() })
	// The first Do opens the tab, which lives as long as the context it is given: so this
	// one gets the tab's own context, not run's shorter one.
	Expect(chromedp.Do(tab)).To(Succeed())
	return tab
}

// spki is the browser's pin for the certificate in file: the SHA-256 of its public key.
func spki(file string) string {
	raw, err := os.ReadFile(file)
	Expect(err).NotTo(HaveOccurred())
	block, _ := pem.Decode(raw)
	Expect(block).NotTo(BeNil())
	cert, err := x509.ParseCertificate(block.Bytes)
	Expect(err).NotTo(HaveOccurred())
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return base64.StdEncoding.EncodeToString(sum[:])
}

// run performs steps in the tab, each run bounded so a missing element fails the spec
// instead of hanging it.
func run(tab context.Context, steps ...chromedp.Action[chromedp.Void]) {
	GinkgoHelper()
	ctx, cancel := context.WithTimeout(tab, 20*time.Second)
	defer cancel()
	Expect(chromedp.Do(ctx, steps...)).To(Succeed())
}

// read is what action reads from the tab, bounded as run is.
func read[T any](tab context.Context, action chromedp.Action[T]) T {
	GinkgoHelper()
	ctx, cancel := context.WithTimeout(tab, 20*time.Second)
	defer cancel()
	v, err := chromedp.Run(ctx, action)
	Expect(err).NotTo(HaveOccurred())
	return v
}

// shown is what action reads from the tab, for Eventually, while the tab is on its way to another
// page. One that is replaced while it is read is an error, and then Eventually asks again.
func shown[T any](tab context.Context, action chromedp.Action[T]) func() (T, error) {
	return func() (T, error) {
		ctx, cancel := context.WithTimeout(tab, 5*time.Second)
		defer cancel()
		return chromedp.Run(ctx, action)
	}
}

// inPage evaluates script in the tab's page and returns its string result, or the one its
// promise resolves to.
func inPage(tab context.Context, script string) string {
	GinkgoHelper()
	return read(tab, chromedp.Evaluate[string](script, chromedp.EvalAwaitPromise))
}

// signInAtDex fills in Dex's login form as user, once the browser has been sent there.
func signInAtDex(tab context.Context, user string) {
	GinkgoHelper()
	run(tab, chromedp.WaitVisible(chromedp.ID("login")))
	Expect(read(tab, chromedp.Location())).To(HavePrefix(fx.dexIssuer + "/"))
	run(tab,
		chromedp.SetValue(chromedp.ID("login"), user),
		chromedp.SetValue(chromedp.ID("password"), password),
		chromedp.Click(chromedp.ID("submit-login")),
	)
}

// typeInto puts text into the field at sel as typing does: the value, then an input
// event, which the page listens for.
func typeInto(sel, text string) chromedp.Action[chromedp.Void] {
	return chromedp.Steps(
		chromedp.SetValue(chromedp.CSS(sel), text),
		chromedp.Evaluate[chromedp.Void](`document.querySelector(`+strconv.Quote(sel)+`).dispatchEvent(new Event('input', {bubbles: true}))`),
	)
}

// expectLive waits for the page's connection to be in state, as krm-stream's client
// names it: live, retrying, terminal...
func expectLive(tab context.Context, state string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		ctx, cancel := context.WithTimeout(tab, 5*time.Second)
		defer cancel()
		got, err := chromedp.Run(ctx, chromedp.AttributeValue(chromedp.ID("live"), "data-state"))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(got.Value).To(Equal(state))
	}).WithTimeout(30 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())
}

// expectEditor waits for the editor of note name to show text.
func expectEditor(tab context.Context, name, text string) {
	GinkgoHelper()
	sel := chromedp.CSS(`li[data-name="` + name + `"] textarea`)
	Eventually(func(g Gomega) {
		ctx, cancel := context.WithTimeout(tab, 5*time.Second)
		defer cancel()
		g.Expect(chromedp.Do(ctx, chromedp.WaitVisible(sel))).To(Succeed())
		got, err := chromedp.Run(ctx, chromedp.Value(sel))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(got).To(Equal(text))
	}).WithTimeout(20 * time.Second).WithPolling(250 * time.Millisecond).Should(Succeed())
}

// expectStatus waits for the example's status line to report outcome with text in it.
func expectStatus(tab context.Context, outcome, text string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		ctx, cancel := context.WithTimeout(tab, 5*time.Second)
		defer cancel()
		got, err := chromedp.Run(ctx, chromedp.Text(chromedp.ID("status")))
		g.Expect(err).NotTo(HaveOccurred())
		gotOutcome, err := chromedp.Run(ctx, chromedp.AttributeValue(chromedp.ID("status"), "data-outcome"))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(gotOutcome.Value).To(Equal(outcome), "status: %s", got)
		g.Expect(got).To(ContainSubstring(text))
	}).WithTimeout(20 * time.Second).WithPolling(250 * time.Millisecond).Should(Succeed())
}
