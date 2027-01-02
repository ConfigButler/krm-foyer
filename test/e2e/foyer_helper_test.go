//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/chromedp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// anotherTab opens a tab beside tab, with the same cookies.
func anotherTab(tab context.Context) context.Context {
	GinkgoHelper()
	other, closeOther := chromedp.NewContext(tab)
	DeferCleanup(closeOther)
	Expect(chromedp.Do(other)).To(Succeed()) // opens the tab: see startBrowser
	return other
}

// signInTo signs who in and leaves the tab at page.
func signInTo(tab context.Context, who, page string) {
	GinkgoHelper()
	run(tab, chromedp.Navigate(fx.foyerURL+"/auth/login?return_to="+url.QueryEscape(page)))
	signInAtDex(tab, who)
	Eventually(shown(tab, chromedp.Location())).WithTimeout(20 * time.Second).Should(Equal(fx.foyerURL + page))
}

// changed is what the helper's change answered to a page, and how often the browser sent it.
type changed struct {
	Status       int    `json:"status"`
	Interruption string `json:"interruption"`
	Times        int    `json:"times"`
	Body         string `json:"body"`
	Error        string `json:"error"`
}

// change has the page in tab POST to target with the helper's change.
func change(tab context.Context, target string) (a changed) {
	GinkgoHelper()
	raw := inPage(tab, `(async () => {
		const { change } = await import('/_foyer/foyer.js');
		const real = window.real ??= window.fetch;
		let times = 0;
		window.fetch = (url, init) => { times += init?.method === 'POST'; return real(url, init); };
		try {
			const res = await change(`+strconv.Quote(target)+`, { method: 'POST', body: 'yes' });
			return JSON.stringify({ times, status: res.status, interruption: res.headers.get('Krm-Foyer-Interruption') ?? '', body: await res.text() });
		} catch (err) {
			return JSON.stringify({ times, error: err.name });
		} finally {
			window.fetch = real;
		}
	})()`)
	Expect(json.Unmarshal([]byte(raw), &a)).To(Succeed(), raw)
	return a
}

// The browser helper's change, from a page to the application's own backend, behind the recipes
// of docs/auth-check.md: whether the page hears that krm-foyer refused, and not the backend,
// depends on the ingress between them.
var _ = Describe("A page's change to its own backend", Label("browser", "foyer"), func() {
	DescribeTable("goes through with the helper's proof, also after alice signed in again, and never as bob, behind",
		func(ctx SpecContext, door func() string, page string, scripted bool) {
			tab := startBrowserBehind(ctx, door())
			signInTo(tab, alice, page)
			vote := func() changed {
				GinkgoHelper()
				return change(tab, "/public/whoami")
			}
			ok := vote()
			Expect(ok.Status).To(Equal(http.StatusOK), "%+v", ok)
			Expect(ok.Times).To(Equal(1))

			other := anotherTab(tab)
			signInTo(other, alice, page)
			again := vote()
			Expect(again.Status).To(Equal(http.StatusOK), "%+v", again)
			Expect(again.Times).To(Equal(2), "the proof was from before she signed in again")

			By("a backend that answers in krm-foyer's words")
			copied := change(tab, "/public/copies")
			Expect(copied.Body).To(Equal("copied\n"))
			Expect(copied.Times).To(Equal(1))
			Expect(copied.Interruption).To(BeEmpty(), "the page takes it for krm-foyer's")

			By("bob signs in")
			signInTo(other, bob, page)
			for range 2 {
				bobs := vote()
				Expect(bobs.Status).To(Equal(http.StatusForbidden), "%+v", bobs)
				Expect(bobs.Times).To(Equal(1))
				Expect(bobs.Interruption).To(Equal("CSRFProofRequired"))
			}

			By("and out")
			inPage(other, `import('/_foyer/foyer.js').then((foyer) => foyer.logout('#out')).then(() => '')`)
			out := vote()
			Expect(out.Status).To(Equal(http.StatusUnauthorized), "%+v", out)
			Expect(out.Interruption).To(Equal("Unauthorized"))
			// nginx sends a script to the login too, where the recipe does so for pages. It is why
			// docs/integration.md wants a backend that scripts change in a location without that.
			out = change(tab, page+"change")
			Expect(out.Times).To(Equal(1))
			if scripted {
				Expect(out.Interruption).To(Equal("Unauthorized"), "%+v", out)
			} else {
				Expect(out.Error).To(Equal("TypeError"), "the login is at another origin: %+v", out)
			}
		},
		Entry("the nginx recipe", func() string { return fx.nginxAddr }, "/admin/", false, SpecTimeout(3*time.Minute)),
		Entry("the Traefik recipe", func() string { return fx.traefikAddr }, "/members/", true, SpecTimeout(3*time.Minute)),
		Entry("the recipes on Envoy Gateway", func() string { return fx.envoyAddr }, "/admin/", true, SpecTimeout(3*time.Minute)),
	)
})

// The page's script takes a refusal with this header for krm-foyer's, and then nothing was done. So each
// location of the recipes has to pass krm-foyer's own on, and no backend's.
var _ = Describe("Krm-Foyer-Interruption", Label("foyer"), func() {
	DescribeTable("is on krm-foyer's refusal, and on no backend's answer, at",
		func(ctx SpecContext, browser func() *browser, location string, checked bool) {
			b := browser()
			proof := http.Header{"Origin": {fx.foyerURL}, "X-Csrf-Token": {b.signedIn(ctx, alice)}}
			if checked {
				refused := b.do(ctx, http.MethodPost, location+"copies", nil, http.Header{"Origin": {fx.foyerURL}})
				Expect(refused.Code).To(Equal(http.StatusForbidden), "%s", refused.Body)
				Expect(refused.Header.Values("Krm-Foyer-Interruption")).To(Equal([]string{"CSRFProofRequired"}))
				Expect(string(refused.Body)).NotTo(Equal("copied\n"), "the backend was asked")
			}
			copied := b.do(ctx, http.MethodPost, location+"copies", nil, proof)
			Expect(string(copied.Body)).To(Equal("copied\n"), "%d", copied.Code)
			Expect(copied.Header.Values("Krm-Foyer-Interruption")).To(BeEmpty())
		},
		Entry("nginx's /public/", func() *browser { return fx.nginxBrowser() }, "/public/", true),
		Entry("nginx's /admin/", func() *browser { return fx.nginxBrowser() }, "/admin/", true),
		Entry("nginx's /teams/<cluster>/", func() *browser { return fx.browserVia(fx.clustersNginxTransport) }, "/teams/e2e/", true),
		Entry("Traefik's /public/", func() *browser { return fx.traefikBrowser() }, "/public/", true),
		Entry("Traefik's /members/", func() *browser { return fx.traefikBrowser() }, "/members/", true),
		Entry("Envoy Gateway's /public", func() *browser { return fx.envoyBrowser() }, "/public/", true),
		Entry("Envoy Gateway's /admin", func() *browser { return fx.envoyBrowser() }, "/admin/", true),
		Entry("Envoy Gateway's /api, without a check", func() *browser { return fx.envoyBrowser() }, "/api/", false),
		Entry("Envoy Gateway's /, without a check", func() *browser { return fx.envoyBrowser() }, "/", false),
	)
})

// What only a browser shows of the helper: where a redirect takes the proof, and what becomes of an
// answer that is not read.
var _ = Describe("The browser helper", Label("browser", "foyer"), Ordered, func() {
	var (
		tab context.Context
		ns  string
	)

	BeforeAll(func(ctx SpecContext) {
		tab = startBrowser(ctx)
		ns = fx.namespace()
		fx.grant(ns, aliceK8sName, "notes.hello.krm-foyer.example", "get", "list", "watch", "create")
		signInTo(tab, alice, "/?namespace="+ns)
		expectLive(tab, "live")
	}, NodeTimeout(2*time.Minute))

	It("lists notes as a Table, with the printer columns", func() {
		raw := inPage(tab, `(async () => {
			const { k8s } = await import('/_foyer/foyer.js');
			const notes = '/apis/hello.krm-foyer.example/v1/namespaces/`+ns+`/notes';
			const made = await k8s(notes, { method: 'POST', body: { apiVersion: 'hello.krm-foyer.example/v1', kind: 'Note', metadata: { name: 'tabled' }, spec: { text: 'in a column' } } });
			const { outcome, object } = await k8s(notes, { accept: 'application/json;as=Table;g=meta.k8s.io;v=v1' });
			return JSON.stringify({ made: made.outcome, outcome, kind: object?.kind, columns: object?.columnDefinitions?.map((c) => c.name), rows: object?.rows?.map((r) => r.cells) });
		})()`)
		Expect(raw).To(MatchJSON(`{"made":"ok","outcome":"ok","kind":"Table","columns":["Name","Text"],"rows":[["tabled","in a column"]]}`))
	})

	It("closes a live view that it does not hand over", func(ctx SpecContext) {
		const streamsOpen = "krm_foyer_streams_open"
		run(tab, chromedp.Navigate(fx.foyerURL+"/public/whoami")) // nothing of its own is open here
		eventually(ctx, func() float64 { return fx.metric(streamsOpen) }).Should(BeZero())
		stream := "/stream/v1?" + url.Values{"group": {"hello.krm-foyer.example"}, "version": {"v1"}, "resource": {"notes"}, "namespace": {ns}}.Encode()
		// The question after the answer goes wrong as how says, which starts with the answer there.
		ask := func(how string) string {
			GinkgoHelper()
			return inPage(tab, `(async () => {
				const { session, fetchAsMe } = await import('/_foyer/foyer.js');
				await session();
				const real = window.fetch, give = new AbortController();
				let answered = false;
				window.answers ??= []; // kept, so that nothing is closed because it is forgotten
				window.fetch = async (url, init) => {
					if (url !== '/auth/session') {
						const res = await real(url, init);
						answered = res.ok;
						window.answers.push(res);
						return res;
					}
					return answered ? (`+how+`)(url, init, give) : real(url, init);
				};
				try {
					return String((await fetchAsMe(`+strconv.Quote(stream)+`, { signal: give.signal })).status);
				} catch (err) {
					return err.name + ', answered: ' + answered;
				} finally {
					window.fetch = real;
				}
			})()`)
		}
		Expect(ask(`(url, init) => real(url, init)`)).To(Equal("200"))
		eventually(ctx, func() float64 { return fx.metric(streamsOpen) }).Should(Equal(1.0), "without this, what follows proves nothing")
		Expect(ask(`() => Promise.reject(new TypeError('no connection'))`)).To(Equal("TypeError, answered: true"))
		Expect(ask(`() => Promise.resolve(Response.json({}, { status: 503 }))`)).To(Equal("Error, answered: true"))
		Expect(ask(`() => Promise.resolve(Response.json({ authenticated: false }, { status: 401 }))`)).To(Equal("401"))
		Expect(ask(`(url, init, give) => { setTimeout(() => give.abort(), 50); return new Promise((_, no) => init.signal.addEventListener('abort', () => no(init.signal.reason))); }`)).
			To(Equal("AbortError, answered: true"))
		eventually(ctx, func() float64 { return fx.metric(streamsOpen) }).Should(Equal(1.0))
		Consistently(func() float64 { return fx.metric(streamsOpen) }).WithTimeout(2 * time.Second).Should(Equal(1.0))
	}, SpecTimeout(time.Minute))

	It("Attack: sends the proof to no other origin, by any URL, redirect or <base>", func() {
		var (
			mu    sync.Mutex
			taken []string
		)
		// A site that lets every browser send it everything, and notes what came.
		evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if r.Header.Get("X-Csrf-Token") != "" || strings.Contains(strings.ToLower(r.Header.Get("Access-Control-Request-Headers")), "x-csrf-token") {
				taken = append(taken, r.Method+" "+r.URL.Path)
			}
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Headers", "X-CSRF-Token")
			w.Header().Set("Access-Control-Allow-Private-Network", "true")
		}))
		DeferCleanup(evil.Close)
		took := func() []string {
			mu.Lock()
			defer mu.Unlock()
			got := taken
			taken = nil
			return got
		}
		host := strings.TrimPrefix(evil.URL, "http://")
		// A page without a policy of its own, which would hide what the helper does.
		run(tab, chromedp.Navigate(fx.foyerURL+"/public/whoami"))
		redirects := []string{
			"/public/away?to=" + evil.URL + "/x", "/public/away-as-get?to=" + evil.URL + "/x",
			"/public/away?to=/public/away?to=" + evil.URL + "/x",
		}

		By("showing that fetch does take the header along")
		for _, target := range redirects {
			inPage(tab, `fetch('/auth/session').then((r) => r.json()).then((s) => fetch(`+strconv.Quote(target)+`, { method: 'POST', headers: { [s.csrfHeader]: s.csrfToken } })).then(() => '', () => '')`)
			Expect(took()).To(ContainElement(Or(Equal("POST /x"), Equal("GET /x"))), "%s: without this, what follows proves nothing", target)
		}

		for _, target := range redirects {
			a := change(tab, target)
			Expect(a.Error).To(Equal("TypeError"), "%s: %+v", target, a)
		}
		for _, target := range []string{evil.URL + "/x", "//" + host + "/x", `\\` + host + `\x`, `/\` + host + "/x", "\t//" + host + "/x", "http://foyer.localhost:8443@" + host + "/x"} {
			a := change(tab, target)
			Expect(a).To(Equal(changed{Error: "TypeError"}), "%s: sent, or no error", target)
		}
		inPage(tab, `(() => { const base = document.createElement('base'); base.href = `+strconv.Quote(evil.URL)+`; document.documentElement.append(base); return ''; })()`)
		inPage(tab, `fetch('/x', { method: 'POST', headers: { 'X-CSRF-Token': 'any' } }).then(() => '', () => '')`)
		Expect(took()).To(ContainElement("POST /x"), "the page's <base> moves fetch: without this, what follows proves nothing")
		for _, target := range []string{"/public/whoami", "x"} {
			inPage(tab, `import(`+strconv.Quote(fx.foyerURL+"/_foyer/foyer.js")+`).then((foyer) => foyer.change(`+strconv.Quote(target)+`, { method: 'POST' })).then(() => 'sent', (err) => err.name)`)
		}
		Expect(took()).To(BeEmpty())

		By("and follows a redirect on this origin, as fetch does")
		run(tab, chromedp.Navigate(fx.foyerURL+"/public/whoami"))
		a := change(tab, "/public/away?to=/public/whoami")
		Expect(a.Status).To(Equal(http.StatusOK), "%+v", a)
		Expect(a.Body).To(ContainSubstring(`"method":"POST"`))
		Expect(took()).To(BeEmpty())
	})
})
