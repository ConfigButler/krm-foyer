//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"time"

	"github.com/chromedp/chromedp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Another site can make a browser send krm-foyer a form, and the browser obeys the cookies in
// the answer. It keeps its Lax session cookie back from such a form, so krm-foyer sees no
// session in it, and only a real browser shows what becomes of the cookie.
var _ = Describe("Attack: another site", Label("browser", "foyer", "sessions"), Ordered, func() {
	var (
		tab  context.Context
		evil *httptest.Server
	)
	// posts is a page that sends krm-foyer a form as soon as it opens.
	posts := func(path, fields, target string) string {
		body := `<form method="post" target="` + target + `" action="` + fx.foyerURL + path + `">`
		q, err := url.ParseQuery(fields)
		Expect(err).NotTo(HaveOccurred())
		for name := range q {
			body += `<input name="` + name + `" value="` + html.EscapeString(q.Get(name)) + `">`
		}
		return body + `</form><script>document.forms[0].submit()</script>`
	}

	BeforeAll(func(ctx SpecContext) {
		tab = startBrowser(ctx)
		// At an address, and not at a name under localhost: this is another site by any rule.
		evil = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Referrer-Policy", r.URL.Query().Get("referrer"))
			_, _ = fmt.Fprint(w, r.URL.Query().Get("page"))
		}))
		DeferCleanup(evil.Close)
		run(tab, chromedp.Navigate(fx.foyerURL+"/"), chromedp.WaitVisible(chromedp.ID("sign-in")), chromedp.Click(chromedp.ID("sign-in")))
		signInAtDex(tab, alice)
		run(tab, chromedp.WaitVisible(chromedp.ID("signed-in")))
	}, NodeTimeout(2*time.Minute))

	for _, form := range []struct{ path, fields, says string }{
		{"/auth/logout", "", "CrossOriginRequest"},
		{"/auth/sessions", "end=here&csrf=x", "CrossOriginRequest"},
		{"/auth/sessions", "end=everywhere&csrf=x", "CrossOriginRequest"},
		// This one needs a session before anything else.
		{"/auth/logout/everywhere", "", "Unauthorized"},
	} {
		It("signs nobody out with a form to "+form.path+" "+form.fields, func() {
			at := func(page, referrer string) string {
				return evil.URL + "/?" + url.Values{"page": {page}, "referrer": {referrer}}.Encode()
			}
			page := posts(form.path, form.fields, "_top")
			for how, from := range map[string]string{
				"a page":                             at(page, ""),
				"a page that says it has no origin":  at(page, "no-referrer"),
				"a sandboxed frame, whose is null":   at(`<iframe sandbox="allow-scripts allow-forms allow-top-navigation" srcdoc="`+html.EscapeString(page)+`"></iframe>`, ""),
				"a data: URL, whose is null as well": "data:text/html," + url.PathEscape(page),
			} {
				By(how)
				run(tab, chromedp.Navigate(from))
				// It arrived, and krm-foyer is what refused it.
				Eventually(func() string { return read(tab, chromedp.Location()) }).WithTimeout(10 * time.Second).
					Should(Equal(fx.foyerURL + form.path))
				Eventually(func() string { return read(tab, chromedp.Text(chromedp.CSS("body"))) }).WithTimeout(10 * time.Second).
					Should(ContainSubstring(form.says))
				run(tab, chromedp.Navigate(fx.foyerURL+"/auth/session"))
				Expect(read(tab, chromedp.Text(chromedp.CSS("body")))).To(ContainSubstring(`"authenticated":true`), "alice was signed out")
			}
		})
	}

	It("is not told from a client that names no origin: that one ends nothing either", func(ctx SpecContext) {
		for _, header := range []http.Header{nil, {"Origin": {"null"}}, {"Sec-Fetch-Site": {"cross-site"}}, {"Sec-Fetch-Site": {"none"}}} {
			a := fx.browser().do(ctx, http.MethodPost, "/auth/logout", nil, header)
			Expect(a.Code).To(Equal(http.StatusForbidden), "%v: %s", header, a.Body)
			Expect(a.Header.Values("Set-Cookie")).To(BeEmpty(), "%v", header)
		}
	})
})
