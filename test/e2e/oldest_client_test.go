//go:build e2e

package e2e

import (
	"context"
	"os"
	"regexp"
	"strconv"
	"time"

	"github.com/chromedp/chromedp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// An application picks its own version of krm-stream's browser library, and a page stays open
// while krm-foyer is upgraded, so an old library meets a new krm-foyer. This is the hello
// example on the oldest one krm-foyer supports (Taskfile.yml, docs/integration.md), at a path of
// its own (hello-web-nginx.conf). It covers what the two halves say to each other; what the
// page does with it is hello_test.go's.
var _ = Describe("The oldest krm-stream library supported", Label("browser"), Ordered, func() {
	const notes = "notes.hello.krm-foyer.example"
	var (
		tab  context.Context
		ns   string
		page string
	)

	BeforeAll(func(ctx SpecContext) {
		tab = startBrowser(ctx)
		ns = fx.namespace()
		fx.grant(ns, aliceK8sName, notes, "get", "list", "watch", "create", "patch")
		page = fx.foyerURL + "/oldest-client/?namespace=" + ns
	}, NodeTimeout(2*time.Minute))

	writeElsewhere := func(text string) {
		GinkgoHelper()
		fx.kubectl("-n", ns, "patch", notes, "groceries", "--type=merge", "-p", `{"spec":{"text":`+strconv.Quote(text)+`}}`)
	}

	It("is the version that is documented", func() {
		pins, err := os.ReadFile("../../Taskfile.yml")
		Expect(err).NotTo(HaveOccurred())
		oldest := regexp.MustCompile(`KRM_STREAM_OLDEST_VERSION: (\S+)`).FindSubmatch(pins)
		Expect(oldest).NotTo(BeNil())

		run(tab, chromedp.Navigate(page), chromedp.WaitVisible(chromedp.ID("sign-in")))
		Expect(inPage(tab, `import(new URL('krm-stream.js', location.href)).then((m) => m.VERSION)`)).To(Equal(string(oldest[1])))
	})

	It("gets a snapshot, changes and a conflict from a stream, and saves", func() {
		run(tab, chromedp.Click(chromedp.ID("sign-in")))
		signInAtDex(tab, alice)
		expectStatus(tab, "ok", "0 notes")
		expectLive(tab, "live")

		run(tab,
			chromedp.SetValue(chromedp.ID("new-name"), "groceries"),
			chromedp.SetValue(chromedp.ID("new-text"), "milk"),
			chromedp.Click(chromedp.ID("create")),
		)
		expectEditor(tab, "groceries", "milk")
		writeElsewhere("bread")
		expectEditor(tab, "groceries", "bread")

		run(tab, typeInto(`li[data-name="groceries"] textarea`, "bread, unsaved"))
		writeElsewhere("bread, butter")
		run(tab, chromedp.WaitVisible(chromedp.CSS(`li[data-name="groceries"] .conflict`)))
		Expect(read(tab, chromedp.Value(chromedp.CSS(`li[data-name="groceries"] textarea`)))).To(Equal("bread, unsaved"))

		run(tab, chromedp.Click(chromedp.CSS(`li[data-name="groceries"] .save`)))
		expectStatus(tab, "ok", "Saved groceries.")
		Expect(fx.kubectl("-n", ns, "get", notes, "groceries", "-o", "jsonpath={.spec.text}")).To(Equal("bread, unsaved"))
	})

	It("follows a native watch", func() {
		path := "/k8s/apis/hello.krm-foyer.example/v1/namespaces/" + ns + "/notes"
		Expect(inPage(tab, `import(new URL('krm-stream.js', location.href)).then((m) => {
			window.watched = [];
			window.watch = m.connectNativeWatch(`+strconv.Quote(path)+`, (e) => window.watched.push(e.object ? e.object.spec.text : e.type));
			return 'watching';
		})`)).To(Equal("watching"))
		seen := func() string { return inPage(tab, `JSON.stringify(window.watched)`) }
		Eventually(seen).WithTimeout(20 * time.Second).Should(Equal(`["reset","bread, unsaved","synced"]`))
		writeElsewhere("eggs")
		Eventually(seen).WithTimeout(20 * time.Second).Should(Equal(`["reset","bread, unsaved","synced","eggs"]`))
		inPage(tab, `(window.watch.close(), 'closed')`)
	})

	// krm-foyer cuts the stream short, the library opens it again, and has to take the 401 for an
	// end and not for a reason to go on trying.
	It("stops when the session ends", func() {
		other, closeOther := chromedp.NewContext(tab)
		DeferCleanup(closeOther)
		Expect(chromedp.Do(other)).To(Succeed()) // opens the tab: see startBrowser
		run(other,
			chromedp.Navigate(page),
			chromedp.WaitVisible(chromedp.ID("logout")),
			chromedp.Click(chromedp.ID("logout")),
			chromedp.WaitVisible(chromedp.ID("here")),
			chromedp.Click(chromedp.ID("here")),
		)
		expectStatus(tab, "signed-out", "signed out")
		expectLive(tab, "terminal")
	})
})
