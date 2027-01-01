//go:build e2e

package e2e

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/chromedp/chromedp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	firefoxAgent = "Mozilla/5.0 (X11; Linux x86_64; rv:150.0) Gecko/20100101 Firefox/150.0"
	iphoneAgent  = "Mozilla/5.0 (iPhone; CPU iPhone OS 20_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/20.0 Mobile/15E148 Safari/604.1"
)

// openSessions is /auth/sessions as JSON.
type openSessions struct {
	Sessions []struct {
		Current bool   `json:"current"`
		Device  string `json:"device"`
	} `json:"sessions"`
	More bool `json:"more"`
}

// devices are those of the list, this browser's own between brackets.
func (o openSessions) devices() []string {
	var out []string
	for _, s := range o.Sessions {
		if s.Current {
			s.Device = "[" + s.Device + "]"
		}
		out = append(out, s.Device)
	}
	return out
}

// signInAs signs email in at b, in a browser that calls itself agent.
func signInAs(ctx context.Context, b *browser, email, agent string) user {
	GinkgoHelper()
	back := b.do(ctx, http.MethodGet, b.atDex(ctx, b.startLogin(ctx, "/"), email), nil, http.Header{"User-Agent": {agent}})
	Expect(back.Code).To(Equal(http.StatusSeeOther), "%s", back.Body)
	return user{name: email, b: b, csrf: b.session(ctx).CSRFToken}
}

// sessionsOf is what u sees of their sessions.
func sessionsOf(ctx context.Context, u user) openSessions {
	GinkgoHelper()
	a := u.b.do(ctx, http.MethodGet, "/auth/sessions", nil, http.Header{"Accept": {"application/json"}})
	Expect(a.Code).To(Equal(http.StatusOK), "%s", a.Body)
	var list openSessions
	Expect(a.decode(&list)).To(Succeed())
	return list
}

// submit posts a form of the page /auth/sessions.
func submit(ctx context.Context, b *browser, fields url.Values, header http.Header) answer {
	GinkgoHelper()
	h := http.Header{"Content-Type": {"application/x-www-form-urlencoded"}, "Origin": {fx.foyerURL}}
	for k, v := range header {
		h[k] = v
	}
	return b.do(ctx, http.MethodPost, "/auth/sessions", []byte(fields.Encode()), h)
}

func everywhere(ctx context.Context, u user) answer {
	GinkgoHelper()
	return u.b.do(ctx, http.MethodPost, "/auth/logout/everywhere", nil, u.proof())
}

// cleared ends every session that other specs left of these people.
func cleared(ctx context.Context, emails ...string) {
	GinkgoHelper()
	for _, email := range emails {
		out := everywhere(ctx, signInAs(ctx, fx.browser(), email, firefoxAgent))
		Expect(out.Code).To(Equal(http.StatusNoContent), "%s", out.Body)
	}
}

// What people can see of their own sessions, and end (docs/design.md, "Your own sessions").
var _ = Describe("People's own sessions", Label("foyer", "sessions"), func() {
	// answers checks what each of us gets at every door. It takes the doors, since looking for
	// them takes seconds, and what has ended is to be refused at once.
	answers := func(ctx context.Context, doors []door, want int, us ...user) {
		GinkgoHelper()
		for _, u := range us {
			for _, d := range doors {
				a := u.b.by(d.transport).get(ctx, "/k8s/version")
				Expect(a.Code).To(Equal(want), "%s at %s: %s", u.name, d.pod, a.Body)
			}
		}
	}

	It("Two browsers of alice and one of bob each see exactly their own person's sessions, their own marked and first, at every pod", func(ctx SpecContext) {
		cleared(ctx, alice, bob)
		doors := fx.doorsTo(ctx, "krm-foyer")
		Expect(len(doors)).To(BeNumerically(">=", 2))
		laptop := signInAs(ctx, doors[0].browser(), alice, firefoxAgent)
		phone := signInAs(ctx, doors[1].browser(), alice, iphoneAgent)
		bobs := signInAs(ctx, doors[0].browser(), bob, firefoxAgent)
		for _, d := range doors {
			for _, want := range []struct {
				who     user
				devices []string
			}{
				{laptop, []string{"[Firefox on Linux]", "Safari on iPhone"}},
				{phone, []string{"[Safari on iPhone]", "Firefox on Linux"}},
				{bobs, []string{"[Firefox on Linux]"}},
			} {
				who := want.who
				who.b = who.b.by(d.transport)
				list := sessionsOf(ctx, who)
				Expect(list.devices()).To(Equal(want.devices))
				Expect(list.More).To(BeFalse())
				page := who.b.do(ctx, http.MethodGet, "/auth/sessions", nil, http.Header{"Sec-Fetch-Dest": {"document"}})
				Expect(page.Code).To(Equal(http.StatusOK))
				Expect(strings.Count(string(page.Body), "<li>")).To(Equal(len(want.devices)))
				Expect(string(page.Body)).To(ContainSubstring("You are signed in as " + who.name))
				Expect(page.Header.Get("Cache-Control")).To(Equal("no-store"))
				Expect(page.Header.Get("Content-Security-Policy")).To(And(ContainSubstring("default-src 'none'"), ContainSubstring("frame-ancestors 'none'")))
				Expect(string(page.Body)).NotTo(ContainSubstring("<script"))
				for _, handle := range personOf(ctx, who.b).handles() {
					Expect(string(page.Body)).NotTo(ContainSubstring(handle), "the page names a session")
				}
			}
		}
	}, SpecTimeout(2*time.Minute))

	It("Signing out here ends one session, and everywhere all of that person's, at every pod, with what they have open; nobody else's, and a login after it stays", func(ctx SpecContext) {
		cleared(ctx, alice, bob)
		ns := fx.namespace()
		fx.grant(ns, aliceK8sName, "configmaps", "get", "list", "watch")
		fx.grant(ns, bobK8sName, "configmaps", "get", "list", "watch")
		doors := fx.doorsTo(ctx, "krm-foyer")
		// A stream and a native watch of u at every pod.
		open := func(u user) []*stream {
			GinkgoHelper()
			var all []*stream
			for _, d := range doors {
				at := u
				at.b = u.b.by(d.transport)
				s := at.open(ctx, configMapStream(ns))
				s.until("synced")
				w := at.watch(ctx, "/api/v1/namespaces/"+ns+"/configmaps?watch=1&timeoutSeconds=600")
				Expect(w.resp.StatusCode).To(Equal(http.StatusOK))
				Expect(w.event()).To(ContainSubstring("kube-root-ca.crt"))
				all = append(all, s, w)
			}
			return all
		}
		// endSoon reads all of them from now on, since a stream is seen to end only by who reads
		// it. What it returns waits for that, and checks that they ended within the session check.
		endSoon := func(all []*stream) (check func()) {
			since, done := time.Now(), make(chan struct{})
			at, errs := make([]time.Time, len(all)), make([]error, len(all))
			go func() {
				defer close(done)
				inParallel(len(all), len(all), func(i int) { at[i], errs[i] = all[i].end(30 * time.Second) })
			}()
			return func() {
				GinkgoHelper()
				<-done
				for i, s := range all {
					Expect(errs[i]).To(HaveOccurred(), "ended cleanly; a response cut short is aborted")
					Expect(at[i].Sub(since)).To(BeNumerically("<=", endsWithin), s.target)
				}
			}
		}
		goOn := func(all []*stream) {
			GinkgoHelper()
			name := "news-" + randomID()
			createConfigMaps(ns, name)
			for i, s := range all {
				if i%2 == 0 {
					added := s.until("added")
					Expect(added[len(added)-1].Object.Metadata.Name).To(Equal(name))
				} else {
					// A watch starts with what is there already, such as the news of before.
					for !strings.Contains(s.event(), name) {
					}
				}
			}
		}
		copied := func(u user) user {
			u.b, u.name = fx.browser(), "a copy of "+u.name
			return u
		}

		bobs := signInAs(ctx, doors[0].browser(), bob, firefoxAgent)
		bobsOpen := open(bobs)
		for name, end := range map[string]func(user) int{
			"the page's form": func(u user) int {
				return submit(ctx, u.b, url.Values{"end": {"everywhere"}, "csrf": {u.csrf}}, nil).Code - http.StatusOK
			},
			"code": func(u user) int { return everywhere(ctx, u).Code - http.StatusNoContent },
		} {
			By("by " + name)
			first := signInAs(ctx, doors[0].browser(), alice, firefoxAgent)
			second := signInAs(ctx, doors[1].browser(), alice, iphoneAgent)
			third := signInAs(ctx, doors[1].browser(), alice, iphoneAgent)
			var copies []user
			for _, u := range []user{first, second, third} {
				c := copied(u)
				c.b.setCookie(sessionCookie, u.b.cookie(sessionCookie))
				copies = append(copies, c)
			}
			firstOpen, secondOpen, thirdOpen := open(first), open(second), open(third)

			out := submit(ctx, first.b, url.Values{"end": {"here"}, "csrf": {first.csrf}}, nil)
			firstEnds := endSoon(firstOpen)
			Expect(out.Code).To(Equal(http.StatusOK), "%s", out.Body)
			Expect(string(out.Body)).To(ContainSubstring("<h1>You are signed out</h1>"))
			answers(ctx, doors, http.StatusUnauthorized, first, copies[0])
			answers(ctx, doors, http.StatusOK, second, third, bobs)
			firstEnds()
			goOn(append(append(append([]*stream{}, secondOpen...), thirdOpen...), bobsOpen...))

			Expect(end(second)).To(BeZero(), "not the answer that says it is done")
			restEnds := endSoon(append(secondOpen, thirdOpen...))
			again := signInAs(ctx, doors[1].browser(), alice, firefoxAgent)
			answers(ctx, doors, http.StatusUnauthorized, append(copies, second, third)...)
			answers(ctx, doors, http.StatusOK, again, bobs)
			restEnds()
			goOn(bobsOpen)
			Expect(sessionsOf(ctx, again).devices()).To(Equal([]string{"[Firefox on Linux]"}))
			Expect(everywhere(ctx, again).Code).To(Equal(http.StatusNoContent))
		}
	}, SpecTimeout(4*time.Minute))

	It("Attack: no form without the session's proof, no parameter and no ended session ends or shows anybody's sessions", func(ctx SpecContext) {
		cleared(ctx, alice, bob)
		ns := fx.namespace()
		fx.grant(ns, aliceK8sName, "configmaps", "create")
		doors := fx.doorsTo(ctx, "krm-foyer")
		alices, sibling := signInAs(ctx, fx.browser(), alice, firefoxAgent), signInAs(ctx, fx.browser(), alice, iphoneAgent)
		bobs := signInAs(ctx, fx.browser(), bob, firefoxAgent)
		for _, end := range []string{"here", "everywhere"} {
			good := url.Values{"end": {end}, "csrf": {alices.csrf}}
			for name, try := range map[string]func() answer{
				"another site": func() answer { return submit(ctx, alices.b, good, http.Header{"Origin": {"https://evil.example"}}) },
				"no proof":     func() answer { return submit(ctx, alices.b, url.Values{"end": {end}}, nil) },
				"a wrong one":  func() answer { return submit(ctx, alices.b, url.Values{"end": {end}, "csrf": {"guess"}}, nil) },
				"bob's": func() answer {
					return submit(ctx, alices.b, url.Values{"end": {end}, "csrf": {bobs.csrf}}, nil)
				},
				"her other session's": func() answer {
					return submit(ctx, alices.b, url.Values{"end": {end}, "csrf": {sibling.csrf}}, nil)
				},
				"in the query": func() answer {
					return alices.b.do(ctx, http.MethodPost, "/auth/sessions?csrf="+alices.csrf, []byte("end="+end),
						http.Header{"Content-Type": {"application/x-www-form-urlencoded"}, "Origin": {fx.foyerURL}})
				},
			} {
				a := try()
				Expect(a.Code).To(Equal(http.StatusForbidden), "%s, %s: %s", end, name, a.Body)
				Expect(a.Header.Values("Set-Cookie")).To(BeEmpty())
			}
		}
		answers(ctx, doors, http.StatusOK, alices, sibling, bobs)

		By("a proof in the body of any other mutation")
		object := []byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"forged"},"csrf":"` + alices.csrf + `"}`)
		for target, body := range map[string][]byte{
			"/k8s/api/v1/namespaces/" + ns + "/configmaps?csrf=" + alices.csrf: object,
			"/auth/logout":            []byte("csrf=" + alices.csrf),
			"/auth/logout/everywhere": []byte("csrf=" + alices.csrf),
		} {
			a := alices.b.do(ctx, http.MethodPost, target, body, http.Header{"Origin": {fx.foyerURL}})
			Expect(a.Code).To(Equal(http.StatusForbidden), "%s: %s", target, a.Body)
			assertNeverAudited(ctx, a.Marker)
		}
		answers(ctx, doors, http.StatusOK, alices, sibling, bobs)

		By("bob, naming alice in every way he can think of")
		who := alices.b.session(ctx)
		handle := personOf(ctx, alices.b).handles()[0]
		names := url.Values{"issuer": {who.Issuer}, "subject": {who.Subject}, "sub": {who.Subject}, "user": {alice}, "email": {alice}, "handle": {handle}, "session": {handle}}
		shown := bobs.b.do(ctx, http.MethodGet, "/auth/sessions?"+names.Encode(), nil, http.Header{"Accept": {"application/json"}, "Impersonate-User": {alice}, "X-Remote-User": {alice}})
		Expect(string(shown.Body)).To(And(ContainSubstring(`"more":false`), Not(ContainSubstring("iPhone"))))
		names.Set("end", "everywhere")
		names.Set("csrf", bobs.csrf)
		Expect(submit(ctx, bobs.b, names, nil).Code).To(Equal(http.StatusOK))
		answers(ctx, doors, http.StatusUnauthorized, bobs)
		answers(ctx, doors, http.StatusOK, alices, sibling)

		By("the cookie of a session that ended")
		thief := user{name: "a thief", b: fx.browser(), csrf: alices.csrf}
		thief.b.setCookie(sessionCookie, alices.b.cookie(sessionCookie))
		Expect(alices.b.do(ctx, http.MethodPost, "/auth/logout", nil, alices.proof()).Code).To(Equal(http.StatusNoContent))
		for _, accept := range []string{"application/json", "text/html"} {
			a := thief.b.do(ctx, http.MethodGet, "/auth/sessions", nil, http.Header{"Accept": {accept}})
			Expect(a.Code).To(Equal(http.StatusUnauthorized))
			Expect(string(a.Body)).NotTo(ContainSubstring("iPhone"))
		}
		Expect(everywhere(ctx, thief).Code).To(Equal(http.StatusUnauthorized))
		answers(ctx, doors, http.StatusOK, sibling)
	}, SpecTimeout(3*time.Minute))

	It("Attack: a User-Agent with markup in it, or of 100 kB, puts nothing in the page", func(ctx SpecContext) {
		cleared(ctx, alice)
		for _, agent := range []string{`<script>alert(1)</script> Firefox/1 Linux`, strings.Repeat("A", 100<<10), `"><img src=x onerror=alert(1)> Chrome/1`} {
			signInAs(ctx, fx.doorsTo(ctx, "krm-foyer")[0].browser(), alice, agent)
		}
		alices := signInAs(ctx, fx.browser(), alice, iphoneAgent)
		Expect(sessionsOf(ctx, alices).devices()).To(ConsistOf("[Safari on iPhone]", "Chrome", "Unknown browser", "Firefox on Linux"))
		page := alices.b.get(ctx, "/auth/sessions")
		Expect(string(page.Body)).NotTo(Or(ContainSubstring("<script"), ContainSubstring("onerror"), ContainSubstring("AAAA")))
	}, SpecTimeout(2*time.Minute))

	It("Somebody with more sessions than the page shows is told that there may be more, and signing out everywhere ends every one", func(ctx SpecContext) {
		const many = 110
		cleared(ctx, alice, bob)
		doors := fx.doorsTo(ctx, "krm-foyer")
		bobs := signInAs(ctx, fx.browser(), bob, firefoxAgent)
		all := make([]user, many)
		inParallel(many, 8, func(i int) { all[i] = signInAs(ctx, fx.browser(), alice, firefoxAgent) })
		list := sessionsOf(ctx, all[0])
		Expect(list.Sessions).To(HaveLen(100))
		Expect(list.Sessions[0].Current).To(BeTrue())
		Expect(list.More).To(BeTrue())
		page := all[0].b.get(ctx, "/auth/sessions")
		Expect(string(page.Body)).To(ContainSubstring("There may be more"))
		Expect(everywhere(ctx, all[0]).Code).To(Equal(http.StatusNoContent))
		inParallel(many, 8, func(i int) {
			Expect(all[i].b.get(ctx, "/auth/session").Code).To(Equal(http.StatusUnauthorized), "session %d goes on", i)
		})
		answers(ctx, doors, http.StatusOK, bobs)
	}, SpecTimeout(4*time.Minute))

	It("Valkey down: everywhere ends nothing and says that it is not confirmed, and the page claims no more than is true", func(ctx SpecContext) {
		cleared(ctx, alice)
		doors := fx.doorsTo(ctx, "krm-foyer")
		here, there := signInAs(ctx, doors[0].browser(), alice, firefoxAgent), signInAs(ctx, doors[0].browser(), alice, iphoneAgent)
		away := signInAs(ctx, doors[0].browser(), alice, firefoxAgent)
		fx.stopValkey(ctx)
		page := here.b.get(ctx, "/auth/sessions")
		Expect(page.Code).To(Equal(http.StatusServiceUnavailable), "%s", page.Body)
		Expect(string(page.Body)).To(And(ContainSubstring("cannot reach its record"), Not(ContainSubstring("<li>"))))
		byCode := everywhere(ctx, here)
		Expect(byCode.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(string(byCode.Body)).To(ContainSubstring("not confirmed"))
		byForm := submit(ctx, here.b, url.Values{"end": {"everywhere"}, "csrf": {here.csrf}}, nil)
		Expect(byForm.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(string(byForm.Body)).To(And(ContainSubstring("not confirmed that you are signed out everywhere"), Not(ContainSubstring("<h1>You are signed out"))))
		for _, u := range []user{here, there} {
			Expect(u.b.get(ctx, "/auth/session").Code).To(Equal(http.StatusOK))
		}
		out := submit(ctx, here.b, url.Values{"end": {"here"}, "csrf": {here.csrf}}, nil)
		Expect(out.Code).To(Equal(http.StatusOK))
		Expect(string(out.Body)).To(ContainSubstring("not confirmed everywhere"))
		Expect(here.b.cookie(sessionCookie)).To(BeEmpty())

		By("and a pod that never saw the session cannot say whether it is open, and signs out all the same")
		away.b = away.b.by(doors[1].transport)
		Expect(away.b.get(ctx, "/auth/session").Code).To(Equal(http.StatusServiceUnavailable))
		unsure := away.b.get(ctx, "/auth/sessions")
		Expect(unsure.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(string(unsure.Body)).To(And(ContainSubstring("You can sign out here all the same"), ContainSubstring(away.csrf), Not(ContainSubstring(alice))))
		Expect(submit(ctx, away.b, url.Values{"end": {"here"}, "csrf": {away.csrf}}, nil).Code).To(Equal(http.StatusOK))
		Expect(away.b.cookie(sessionCookie)).To(BeEmpty())

		By("and once it is back, a new try does it")
		fx.startValkey(ctx)
		answers(ctx, doors, http.StatusOK, there)
		Expect(everywhere(ctx, there).Code).To(Equal(http.StatusNoContent))
		answers(ctx, doors, http.StatusUnauthorized, there)
	}, SpecTimeout(4*time.Minute))

	It("Without a session store the page says that there is no list, and everywhere is refused", func(ctx SpecContext) {
		b := fx.briefBrowser()
		csrf := b.signedIn(ctx, alice)
		u := user{name: alice, b: b, csrf: csrf}
		Expect(string(b.get(ctx, "/auth/session").Body)).To(ContainSubstring(`"sessionsRecorded":false`))
		page := b.get(ctx, "/auth/sessions")
		Expect(page.Code).To(Equal(http.StatusOK))
		Expect(string(page.Body)).To(And(ContainSubstring("does not keep a list"), ContainSubstring("Sign out here"), Not(ContainSubstring(`value="everywhere"`))))
		Expect(everywhere(ctx, u).Code).To(Equal(http.StatusNotImplemented))
		Expect(submit(ctx, b, url.Values{"end": {"everywhere"}, "csrf": {csrf}}, nil).Code).To(Equal(http.StatusNotImplemented))
		Expect(b.get(ctx, "/auth/session").Code).To(Equal(http.StatusOK))
		Expect(submit(ctx, b, url.Values{"end": {"here"}, "csrf": {csrf}}, nil).Code).To(Equal(http.StatusOK))
		Expect(b.cookie(sessionCookie)).To(BeEmpty())
	})
})

// The same by hand: the page has forms and no script, and only a browser shows that they work.
// It is not labelled "sessions": it needs the examples' pages, which the task of that label
// does without.
var _ = Describe("The page of people's own sessions", Label("browser", "foyer"), Ordered, func() {
	var (
		tab, other context.Context
		ns         string
	)
	openNotes := func(tab context.Context) {
		GinkgoHelper()
		run(tab, chromedp.Navigate(fx.foyerURL+"/?namespace="+ns), chromedp.WaitVisible(chromedp.ID("signed-in")))
		expectLive(tab, "live")
	}
	// signInAt waits for the page the login ends at: to go elsewhere before that aborts one of the two.
	signInAt := func(tab context.Context) {
		GinkgoHelper()
		run(tab, chromedp.Navigate(fx.foyerURL+"/auth/login?return_to=%2F"))
		signInAtDex(tab, alice)
		run(tab, chromedp.WaitVisible(chromedp.ID("signed-in")))
	}
	text := func() string {
		GinkgoHelper()
		return read(tab, chromedp.Text(chromedp.CSS("main")))
	}

	BeforeAll(func(ctx SpecContext) {
		cleared(ctx, alice)
		tab = startBrowser(ctx)
		ns = fx.namespace()
		fx.grant(ns, aliceK8sName, "notes.hello.krm-foyer.example", "get", "list", "watch")
		var closeOther context.CancelFunc
		other, closeOther = chromedp.NewContext(tab)
		DeferCleanup(closeOther)
		Expect(chromedp.Do(other)).To(Succeed())
	}, NodeTimeout(2*time.Minute))

	It("lists alice's browsers, and signs out the one she is at; a live view in another tab stops, and her phone goes on", func(ctx SpecContext) {
		phone := signInAs(ctx, fx.browser(), alice, iphoneAgent)
		signInAt(tab)
		openNotes(other)
		run(tab, chromedp.Click(chromedp.ID("logout")), chromedp.WaitVisible(chromedp.ID("everywhere")))
		Expect(read(tab, chromedp.Location())).To(Equal(fx.foyerURL + "/auth/sessions"))
		Expect(text()).To(MatchRegexp(`(?s)Chrome on Linux\s+This browser.*UTC.*Safari on iPhone`))

		By("with a page from before she signed in again, which does nothing and says so")
		signInAt(other)
		openNotes(other)
		run(tab, chromedp.Click(chromedp.ID("here")), chromedp.WaitVisible(chromedp.CSS(`[role="alert"]`)))
		Expect(text()).To(ContainSubstring("Nothing was ended"))
		expectLive(other, "live")

		run(tab, chromedp.Click(chromedp.ID("here")), chromedp.WaitVisible(chromedp.CSS(`a[href="/auth/login"]`)))
		Expect(text()).To(HavePrefix("You are signed out\n"))
		expectStatus(other, "signed-out", "signed out")
		Expect(phone.b.get(ctx, "/auth/session").Code).To(Equal(http.StatusOK))
	}, SpecTimeout(2*time.Minute))

	It("signs alice out everywhere, her phone too", func(ctx SpecContext) {
		phone := signInAs(ctx, fx.browser(), alice, iphoneAgent)
		signInAt(tab)
		openNotes(other)
		run(tab, chromedp.Navigate(fx.foyerURL+"/auth/sessions"), chromedp.Click(chromedp.ID("everywhere")), chromedp.WaitVisible(chromedp.CSS(`a[href="/auth/login"]`)))
		Expect(text()).To(HavePrefix("You are signed out everywhere\n"))
		Expect(phone.b.get(ctx, "/auth/session").Code).To(Equal(http.StatusUnauthorized))
		expectStatus(other, "signed-out", "signed out")
	}, SpecTimeout(2*time.Minute))

	It("has an application's own counterpart: the environments example asks, and signs alice out everywhere", func(ctx SpecContext) {
		phone := signInAs(ctx, fx.browser(), alice, iphoneAgent)
		signInAt(tab)
		run(tab, chromedp.Navigate(fx.foyerURL+"/environments/"), chromedp.WaitVisible(chromedp.ID("logout")), chromedp.Click(chromedp.ID("logout")), chromedp.WaitVisible(chromedp.ID("sign-out-everywhere")))
		Expect(read(tab, chromedp.Text(chromedp.ID("elsewhere")))).To(Equal("You are signed in 2 times."))
		run(tab, chromedp.Click(chromedp.ID("sign-out-everywhere")))
		Eventually(func() string { return read(tab, chromedp.Location()) }).WithTimeout(10 * time.Second).Should(Equal(fx.foyerURL + "/auth/logged-out"))
		Expect(phone.b.get(ctx, "/auth/session").Code).To(Equal(http.StatusUnauthorized))
	}, SpecTimeout(2*time.Minute))
})
