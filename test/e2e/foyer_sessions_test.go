//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// endsWithin is how soon a logout at one pod ends what the session has open at any: the
// session check, twice at worst.
const endsWithin = 10 * time.Second

// What krm-foyer promises about sessions when they are recorded in Valkey
// (docs/design.md, "Sessions in Valkey"). The fixture's main krm-foyer runs two pods, and the
// specs reach each by a door of its own. They stop, empty and damage the Valkey that every
// other spec uses, which is no trouble, as specs run one at a time, and each leaves it well.
var _ = Describe("krm-foyer with its sessions in Valkey", Label("foyer", "sessions"), func() {
	// each is a door to every pod, of which there must be two.
	each := func(ctx context.Context) []door {
		GinkgoHelper()
		doors := fx.doorsTo(ctx, "krm-foyer")
		Expect(len(doors)).To(BeNumerically(">=", 2), "the fixture runs one pod, which proves nothing here")
		return doors
	}
	// copyOf is a browser at d with a copy of b's session cookie, as somebody who read it
	// would have.
	copyOf := func(b *browser, d door) *browser {
		GinkgoHelper()
		cookie := b.cookie(sessionCookie)
		Expect(cookie).NotTo(BeEmpty())
		thief := d.browser()
		thief.setCookie(sessionCookie, cookie)
		return thief
	}
	copiesOf := func(b *browser, doors []door) []*browser {
		GinkgoHelper()
		var copies []*browser
		for _, d := range doors {
			copies = append(copies, copyOf(b, d))
		}
		return copies
	}
	// refused checks that b's cookie is no session on any route that asks for one.
	refused := func(ctx context.Context, b *browser) {
		GinkgoHelper()
		for _, route := range []string{"/k8s/version", "/stream/v1?version=v1&resource=configmaps&namespace=default", "/auth/session", "/auth/whoami", "/auth/check"} {
			a := b.get(ctx, route)
			Expect(a.Code).To(Equal(http.StatusUnauthorized), "%s: %s", route, a.Body)
		}
	}
	works := func(ctx context.Context, b *browser) {
		GinkgoHelper()
		for _, route := range []string{"/k8s/version", "/auth/session"} {
			a := b.get(ctx, route)
			Expect(a.Code).To(Equal(http.StatusOK), "%s: %s", route, a.Body)
		}
	}
	signOut := func(ctx context.Context, u user) {
		GinkgoHelper()
		out := u.b.do(ctx, http.MethodPost, "/auth/logout", nil, u.proof())
		Expect(out.Code).To(Equal(http.StatusNoContent), "%s", out.Body)
		Expect(u.b.cookie(sessionCookie)).To(BeEmpty())
	}
	signInAgain := func(ctx context.Context, u user) {
		GinkgoHelper()
		again := u.b.login(ctx, u.name, "/")
		Expect(again.Code).To(Equal(http.StatusSeeOther), "%s", again.Body)
	}
	// open gives u a stream and a native watch of ns's ConfigMaps at every pod.
	open := func(ctx context.Context, u user, doors []door, ns string) (streams, watches []*stream) {
		GinkgoHelper()
		for _, d := range doors {
			at := u
			at.b = u.b.by(d.transport)
			s := at.open(ctx, configMapStream(ns))
			s.until("synced")
			w := at.watch(ctx, "/api/v1/namespaces/"+ns+"/configmaps?watch=1&timeoutSeconds=600")
			Expect(w.resp.StatusCode).To(Equal(http.StatusOK))
			// The namespace's own, which a watch starts with.
			Expect(w.event()).To(ContainSubstring("kube-root-ca.crt"))
			streams, watches = append(streams, s), append(watches, w)
		}
		return streams, watches
	}
	// goOn checks that they are open, and get what happens.
	goOn := func(ns string, streams, watches []*stream) {
		GinkgoHelper()
		name := "news-" + randomID()
		createConfigMaps(ns, name)
		for _, s := range streams {
			added := s.until("added")
			Expect(added[len(added)-1].Object.Metadata.Name).To(Equal(name))
		}
		for _, w := range watches {
			Expect(w.event()).To(ContainSubstring(name))
		}
	}
	// endSoon checks that all of them end within the session check.
	endSoon := func(since time.Time, open []*stream) {
		GinkgoHelper()
		inParallel(len(open), len(open), func(i int) {
			at, err := open[i].end(30 * time.Second)
			Expect(err).To(HaveOccurred(), "%s ended cleanly; a response cut short is aborted", open[i].target)
			Expect(at.Sub(since)).To(BeNumerically("<=", endsWithin), open[i].target)
		})
	}

	for how, leave := range map[string]func(context.Context, user){
		"Signing out":                          signOut,
		"Signing in again in the same browser": signInAgain,
	} {
		It(how+" at one pod ends the session at every pod, at once, for a copy of its cookie too", func(ctx SpecContext) {
			doors := each(ctx)
			for _, d := range doors {
				By("at " + d.pod)
				leaving := signInWith(ctx, d.browser(), alice)
				copies := copiesOf(leaving.b, doors)
				for _, c := range copies {
					works(ctx, c)
				}
				leave(ctx, leaving)
				for _, c := range copies {
					a := c.get(ctx, "/k8s/version")
					Expect(a.Code).To(Equal(http.StatusUnauthorized), "%s", a.Body)
					assertNeverAudited(ctx, a.Marker)
					refused(ctx, c)
				}
			}
		})

		It(how+" ends what the session has open at every pod, what a copy of the cookie opened too, and nothing of any other session", func(ctx SpecContext) {
			ns := fx.namespace()
			fx.grant(ns, aliceK8sName, "configmaps", "get", "list", "watch")
			fx.grant(ns, bobK8sName, "configmaps", "get", "list", "watch")
			doors := each(ctx)
			other, sameUser := signInWith(ctx, doors[0].browser(), bob), signInWith(ctx, doors[1].browser(), alice)
			streams, watches := open(ctx, other, doors, ns)
			s, w := open(ctx, sameUser, doors, ns)
			streams, watches = append(streams, s...), append(watches, w...)

			for _, d := range doors {
				By("at " + d.pod)
				leaving := signInWith(ctx, d.browser(), alice)
				thief := user{name: alice, b: copyOf(leaving.b, d)}
				s, w := open(ctx, leaving, doors, ns)
				mine := append(s, w...)
				s, w = open(ctx, thief, doors, ns)
				mine = append(append(mine, s...), w...)
				before := fx.metric(cutForSessionEnded)
				leave(ctx, leaving)
				endSoon(time.Now(), mine)
				Expect(fx.metric(cutForSessionEnded)).To(Equal(before+float64(len(mine))), "something else ended, or ended otherwise")
				for _, s := range mine {
					assertCancelledUpstream(ctx, s.Marker, aliceK8sName)
				}
			}

			By("bob's, and alice's in another browser, going on at every pod")
			goOn(ns, streams, watches)
			for _, d := range doors {
				works(ctx, other.b.by(d.transport))
				works(ctx, sameUser.b.by(d.transport))
			}
		}, SpecTimeout(4*time.Minute))
	}

	It("An ended session stays ended: after signing in again, after every pod is replaced, and at a pod that started later", func(ctx SpecContext) {
		doors := each(ctx)
		leaving := signInWith(ctx, doors[0].browser(), alice)
		cookie := leaving.b.cookie(sessionCookie)
		signOut(ctx, leaving)
		signInAgain(ctx, leaving)
		stolen := func(ctx context.Context, doors []door) {
			GinkgoHelper()
			for _, d := range doors {
				thief := d.browser()
				thief.setCookie(sessionCookie, cookie)
				refused(ctx, thief)
				works(ctx, leaving.b.by(d.transport))
			}
		}
		stolen(ctx, doors)
		fx.replaceFoyer(ctx, "rollout", "restart", "deployment/krm-foyer")
		stolen(ctx, each(ctx))
		fx.replaceFoyer(ctx, "delete", "pod", "-l", "app.kubernetes.io/instance=krm-foyer", "--grace-period=0", "--force")
		stolen(ctx, each(ctx))
	}, SpecTimeout(4*time.Minute))

	It("Valkey down: who is signed in goes on, nobody signs in, a sign-out holds at its pod and everywhere later, a new pod waits; then all of it recovers by itself", func(ctx SpecContext) {
		ns := fx.namespace()
		fx.grant(ns, aliceK8sName, "configmaps", "get", "list", "watch")
		doors := each(ctx)
		staying := signInWith(ctx, doors[0].browser(), alice)
		streams, watches := open(ctx, staying, doors, ns)
		leaving := signInWith(ctx, doors[0].browser(), bob)
		copies := copiesOf(leaving.b, doors)
		for _, c := range copies {
			works(ctx, c)
		}
		// One that the second pod has not seen.
		unseen := signInWith(ctx, doors[0].browser(), alice)
		pending := doors[1].browser()
		authorize := pending.startLogin(ctx, "/")

		fx.stopValkey(ctx)
		By("who is signed in goes on, at both pods, what they have open too")
		for range 3 {
			for _, d := range doors {
				asked := time.Now()
				works(ctx, staying.b.by(d.transport))
				Expect(time.Since(asked)).To(BeNumerically("<", 3*time.Second), "two requests wait for a Valkey that is not there")
			}
			time.Sleep(endsWithin / 2)
		}
		goOn(ns, streams, watches)
		for _, d := range doors {
			Expect(fx.metricOn(d.pod, storeReachable)).To(BeZero())
			Expect(d.ready()).To(Succeed(), "a pod that reached Valkey once stays ready")
		}

		By("nobody signs in, and the page says why")
		callback := pending.atDex(ctx, authorize, alice)
		assertLoginRefused(pending.get(ctx, callback), http.StatusServiceUnavailable, "session-store-unavailable")
		Expect(pending.cookie(sessionCookie)).To(BeEmpty())

		By("a session that a pod does not know keeps its cookie, and is asked to try again")
		elsewhere := unseen.b.by(doors[1].transport)
		for _, route := range []string{"/k8s/version", "/auth/session"} {
			a := elsewhere.get(ctx, route)
			Expect(a.Code).To(Equal(http.StatusServiceUnavailable), "%s: %s", route, a.Body)
			Expect(a.Header.Get("Retry-After")).NotTo(BeEmpty())
			Expect(cookiesSet(a)).To(BeEmpty())
		}

		By("a sign-out holds at its pod at once, and says that it is not confirmed everywhere")
		out := leaving.b.do(ctx, http.MethodPost, "/auth/logout", nil, leaving.proof())
		Expect(out.Code).To(Equal(http.StatusAccepted), "%s", out.Body)
		Expect(string(out.Body)).To(MatchJSON(`{"confirmed": false}`))
		Expect(leaving.b.cookie(sessionCookie)).To(BeEmpty())
		refused(ctx, copies[0])
		Expect(fx.metricOn(doors[0].pod, logoutsWaiting)).To(Equal(1.0))
		// The limit that the answer speaks of: the other pod cannot know yet.
		works(ctx, copies[1])

		By("a new pod does not become ready")
		fx.kubectl("-n", fx.foyerNamespace, "scale", "deployment/krm-foyer", "--replicas=3")
		DeferCleanup(func(ctx SpecContext) {
			fx.kubectl("-n", fx.foyerNamespace, "scale", "deployment/krm-foyer", "--replicas=2")
			fx.settled(ctx, "krm-foyer")
		}, NodeTimeout(2*time.Minute))
		var late foyerPod
		eventually(ctx, func() string {
			_, pods := fx.podsOf("krm-foyer")
			for _, p := range pods {
				if !slices.ContainsFunc(doors, func(d door) bool { return d.pod == p.name }) {
					late = p
				}
			}
			if late.name == "" {
				return ""
			}
			return fx.kubectl("-n", fx.foyerNamespace, "get", "pod", late.name, "-o", "jsonpath={.status.phase}")
		}).WithTimeout(time.Minute).Should(Equal("Running"))
		third := fx.doorAt(late.name)
		eventually(ctx, third.ready).Should(MatchError(ContainSubstring("waiting for the session store")))
		Consistently(func() error { return third.ready() }).WithTimeout(5 * time.Second).WithPolling(time.Second).ShouldNot(Succeed())

		By("with Valkey back, the sign-out holds everywhere, and the rest is as it was")
		fx.startValkey(ctx)
		for _, d := range doors {
			eventually(ctx, func() float64 { return fx.metricOn(d.pod, logoutsWaiting) }).Should(BeZero())
		}
		for _, c := range copies {
			refused(ctx, c)
		}
		eventually(ctx, third.ready).WithTimeout(time.Minute).Should(Succeed())
		refused(ctx, func() *browser {
			b := third.browser()
			b.setCookie(sessionCookie, copies[0].cookie(sessionCookie))
			return b
		}())
		works(ctx, staying.b.by(third.transport))
		for _, u := range []user{staying, unseen} {
			for _, d := range doors {
				works(ctx, u.b.by(d.transport))
			}
		}
		goOn(ns, streams, watches)
		works(ctx, signInWith(ctx, doors[1].browser(), bob).b)
	}, SpecTimeout(6*time.Minute))

	It("Valkey restarted or lost, in order or not: nobody notices, the first who sign in and out after it included, and what had ended stays ended", func(ctx SpecContext) {
		ns := fx.namespace()
		fx.grant(ns, aliceK8sName, "configmaps", "get", "list", "watch")
		doors := each(ctx)
		staying := signInWith(ctx, doors[0].browser(), alice)
		streams, watches := open(ctx, staying, doors, ns)
		leaving := signInWith(ctx, doors[0].browser(), alice)
		cookie := leaving.b.cookie(sessionCookie)

		// asks as alice, ten times a second at each pod, while work runs.
		during := func(work func()) {
			GinkgoHelper()
			var mu sync.Mutex
			codes := map[int]int{}
			asking, stop := context.WithCancel(ctx)
			var wg sync.WaitGroup
			for _, d := range doors {
				wg.Go(func() {
					client := staying.b.by(d.transport).client
					for asking.Err() == nil {
						resp, err := client.Get(fx.foyerURL + "/k8s/version")
						code := 0
						if err == nil {
							code = resp.StatusCode
							_ = resp.Body.Close()
						}
						mu.Lock()
						codes[code]++
						mu.Unlock()
						time.Sleep(100 * time.Millisecond)
					}
				})
			}
			defer wg.Wait()
			defer stop()
			work()
			time.Sleep(endsWithin)
			stop()
			wg.Wait()
			Expect(slices.Collect(maps.Keys(codes))).To(ConsistOf(http.StatusOK), "%v", codes)
			Expect(codes[http.StatusOK]).To(BeNumerically(">", 100), "too few answers to say anything")
		}
		restarts := func() string {
			return fx.kubectl("-n", valkeyNamespace, "get", "pods", "-l", "app.kubernetes.io/name=valkey",
				"-o", "jsonpath={.items[*].status.containerStatuses[*].restartCount}")
		}

		// Every pod has written something just before, and so has an idle connection to this
		// Valkey. firstAfter is the first at each pod that writes to the next one.
		writeBefore := func() {
			GinkgoHelper()
			for _, d := range doors {
				signInWith(ctx, d.browser(), bob)
			}
		}
		firstAfter := func() {
			GinkgoHelper()
			for _, d := range doors {
				signOut(ctx, signInWith(ctx, d.browser(), bob))
			}
		}

		By("right after a sign-out, without saving: what it holds comes from the log that it writes as it goes")
		writeBefore()
		signOut(ctx, leaving)
		during(func() {
			before := restarts()
			_, _, _ = fx.valkeyExec("admin", fx.valkeyPassword("admin"), "SHUTDOWN", "NOSAVE", "NOW") // which ends the command too
			eventually(ctx, restarts).WithTimeout(time.Minute).ShouldNot(Equal(before))
			fx.valkeyReady(ctx)
			firstAfter()
		})
		By("replaced by another pod")
		writeBefore()
		during(func() {
			fx.kubectl("-n", valkeyNamespace, "rollout", "restart", "deployment/valkey")
			fx.valkeyReady(ctx)
			firstAfter()
		})
		By("taken away at once, as when its node is lost")
		writeBefore()
		during(func() {
			const named, ready = "{.items[*].metadata.name}", `{.items[*].status.conditions[?(@.type=="Ready")].status}`
			pods := func(what string) string {
				return fx.kubectl("-n", valkeyNamespace, "get", "pods", "-l", "app.kubernetes.io/name=valkey", "-o", "jsonpath="+what)
			}
			lost := pods(named)
			fx.kubectl("-n", valkeyNamespace, "delete", "pod", lost, "--grace-period=0", "--force")
			eventually(ctx, func() string { return pods(named + " " + ready) }).WithTimeout(time.Minute).
				Should(And(Not(ContainSubstring(lost)), HaveSuffix(" True")))
			fx.valkeyReady(ctx)
			firstAfter()
		})

		goOn(ns, streams, watches)
		for _, d := range doors {
			thief := d.browser()
			thief.setCookie(sessionCookie, cookie)
			refused(ctx, thief)
		}
	}, SpecTimeout(4*time.Minute))

	It("Valkey with its data lost: everybody signs in again, and no ended session comes back", func(ctx SpecContext) {
		ns := fx.namespace()
		fx.grant(ns, aliceK8sName, "configmaps", "get", "list", "watch")
		doors := each(ctx)
		leaving := signInWith(ctx, doors[0].browser(), bob)
		ended := copiesOf(leaving.b, doors)
		signOut(ctx, leaving)
		staying := signInWith(ctx, doors[0].browser(), alice)
		streams, watches := open(ctx, staying, doors, ns)

		fx.valkey("FLUSHALL")
		lost := time.Now()
		for _, d := range doors {
			refused(ctx, staying.b.by(d.transport))
		}
		endSoon(lost, append(streams, watches...))
		signInAgain(ctx, staying)
		for i, d := range doors {
			works(ctx, staying.b.by(d.transport))
			refused(ctx, ended[i])
		}
	})

	It("Attack: somebody who can write to Valkey, and has a copied cookie, cannot make a session of it with any record they make, copy or rename", func(ctx SpecContext) {
		doors := each(ctx)
		alices := signInWith(ctx, doors[0].browser(), alice)
		who := personOf(ctx, alices.b)
		opened := who.handles()
		Expect(opened).NotTo(BeEmpty())
		alicesHandle := opened[len(opened)-1] // the one that ends last

		bobs := signInWith(ctx, doors[0].browser(), bob)
		whoBob := personOf(ctx, bobs.b)
		bobHandles := whoBob.handles()
		Expect(bobHandles).NotTo(BeEmpty())

		for how, write := range map[string]func(record string){
			"alice's record of a session that is open": func(r string) { fx.valkey("COPY", who.record(alicesHandle), r) },
			"bob's record":                      func(r string) { fx.valkey("COPY", whoBob.record(bobHandles[0]), r) },
			"a made-up one":                     func(r string) { fx.valkey("SET", r, `{"iat":1,"exp":99999999999,"used":1}`) },
			"an empty one":                      func(r string) { fx.valkey("SET", r, "") },
			"something that is no record":       func(r string) { fx.valkey("RPUSH", r, "x") },
			"none, only its place in the index": func(string) {},
		} {
			By(how)
			// A session of its own for each: a pod that has once heard that a session ended asks
			// no more. So nobody asks the second pod about it before the attack.
			before := who.handles()
			leaving := signInWith(ctx, doors[0].browser(), alice)
			ended := who.newHandle(before)
			ends := fx.valkey("ZSCORE", who.index(), ended)
			stolen := copiesOf(leaving.b, doors)
			signOut(ctx, leaving)
			DeferCleanup(func() { fx.valkey("DEL", who.record(ended)); fx.valkey("ZREM", who.index(), ended) })
			write(who.record(ended))
			fx.valkey("ZADD", who.index(), ends, ended)
			for _, c := range stolen {
				refused(ctx, c)
			}
			// And nobody else is worse off.
			for _, d := range doors {
				works(ctx, alices.b.by(d.transport))
				works(ctx, bobs.b.by(d.transport))
			}
		}
	}, SpecTimeout(4*time.Minute))

	It("Known limit: somebody who can write to Valkey, kept a session's record, and has its cookie, brings it back at a pod that has not heard that it ended", func(ctx SpecContext) {
		doors := each(ctx)
		who := personOf(ctx, signInWith(ctx, doors[0].browser(), alice).b)
		before := who.handles()
		leaving := signInWith(ctx, doors[0].browser(), alice)
		handle := who.newHandle(before)
		kept := "kept-" + randomID()
		DeferCleanup(func() { fx.valkey("DEL", kept, who.record(handle)); fx.valkey("ZREM", who.index(), handle) })
		fx.valkey("COPY", who.record(handle), kept)
		copies := copiesOf(leaving.b, doors)
		signOut(ctx, leaving)

		fx.valkey("COPY", kept, who.record(handle))
		fx.valkey("ZADD", who.index(), "99999999999", handle) // any number will do
		refused(ctx, copies[0])
		works(ctx, copies[1])
		By("once it has heard so, it no longer listens")
		fx.valkey("DEL", who.record(handle))
		refused(ctx, copies[1])
		fx.valkey("COPY", kept, who.record(handle))
		refused(ctx, copies[1])
	})

	It("Valkey that takes no writes: who is signed in goes on, at a pod that never saw them too; nobody signs in, a sign-out waits, and all of it recovers by itself", func(ctx SpecContext) {
		doors := each(ctx)
		leaving := signInWith(ctx, doors[0].browser(), bob)
		copies := copiesOf(leaving.b, doors)
		pending := doors[0].browser()
		authorize := pending.startLogin(ctx, "/")
		unseen := []user{signInWith(ctx, doors[1].browser(), alice), signInWith(ctx, doors[1].browser(), alice)}

		// What a primary does that has lost its replicas (docs/session-store.md).
		DeferCleanup(func() { fx.valkey("CONFIG", "SET", "min-replicas-to-write", "0") })
		fx.valkey("CONFIG", "SET", "min-replicas-to-write", "1")
		callback := pending.atDex(ctx, authorize, alice)
		assertLoginRefused(pending.get(ctx, callback), http.StatusServiceUnavailable, "session-store-unavailable")
		works(ctx, unseen[0].b.by(doors[0].transport))
		for range 2 { // the second from another tab: the browser has no cookie any more
			out := leaving.b.do(ctx, http.MethodPost, "/auth/logout", nil, leaving.proof())
			Expect(out.Code).To(Equal(http.StatusAccepted), "%s", out.Body)
		}
		refused(ctx, copies[0])
		works(ctx, copies[1]) // the limit that the answer speaks of
		// The pod tries again every second, and that takes nothing from anybody.
		time.Sleep(3 * time.Second)
		works(ctx, unseen[1].b.by(doors[0].transport))
		Expect(fx.metricOn(doors[0].pod, storeReachable)).To(Equal(1.0))
		Expect(fx.metricOn(doors[0].pod, storeWritable)).To(BeZero())
		Expect(fx.metricOn(doors[0].pod, logoutsWaiting)).To(Equal(1.0))
		Expect(fx.metricOn(doors[1].pod, storeWritable)).To(Equal(1.0))

		fx.valkey("CONFIG", "SET", "min-replicas-to-write", "0")
		eventually(ctx, func() float64 { return fx.metricOn(doors[0].pod, logoutsWaiting) }).Should(BeZero())
		eventually(ctx, func() float64 { return fx.metricOn(doors[0].pod, storeWritable) }).Should(Equal(1.0))
		refused(ctx, copies[1])
		works(ctx, signInWith(ctx, doors[0].browser(), alice).b)
	}, SpecTimeout(2*time.Minute))

	It("Attack: an index that somebody made something else keeps nobody from signing out or in", func(ctx SpecContext) {
		doors := each(ctx)
		leaving := signInWith(ctx, doors[0].browser(), alice)
		copies := copiesOf(leaving.b, doors)
		index := personOf(ctx, leaving.b).index()
		DeferCleanup(func() { fx.valkey("DEL", index) })
		fx.valkey("SET", index, "x")
		signOut(ctx, leaving)
		for _, c := range copies {
			refused(ctx, c)
		}
		signInAgain(ctx, leaving)
		for _, d := range doors {
			works(ctx, leaving.b.by(d.transport))
			Expect(fx.metricOn(d.pod, storeWritable)).To(Equal(1.0))
		}
	})

	It("Attack: nothing but krm-foyer's pods reaches Valkey", func(ctx SpecContext) {
		// run succeeds when script does, in a pod with labels in ns. So a pod that did not run
		// is not mistaken for one that was refused.
		run := func(ns, labels, script string) {
			GinkgoHelper()
			out, err := fx.probe(ctx, ns, labels, "sh", "-c", script)
			Expect(err).NotTo(HaveOccurred(), "a pod in %s with %s: %s\n%s", ns, labels, script, out)
		}
		host, port, _ := strings.Cut(valkeyAddress, ":")
		connects := fmt.Sprintf("nc -z -w 5 %s %s", host, port)
		const own = "app.kubernetes.io/name=krm-foyer"
		run(fx.foyerNamespace, own, oncePolicyKnows(connects)) // it is there
		for _, from := range []struct{ ns, labels string }{
			{fx.foyerNamespace, "app=not-krm-foyer"},
			{"fixture", own},
			{valkeyNamespace, own},
		} {
			run(from.ns, from.labels, "nslookup "+host+".cluster.local && ! "+connects)
		}
	}, SpecTimeout(3*time.Minute))

	It("Attack: krm-foyer's user in Valkey can touch its own keys only, and cannot run what it does not need", func() {
		password := fx.valkeyPassword("krm-foyer")
		as := func(command ...string) string {
			GinkgoHelper()
			return fx.valkeyAs("krm-foyer", password, command...)
		}
		own := valkeyPrefix + ":trial-" + randomID()
		Expect(as("SET", own, "x", "EX", "60")).To(Equal("OK"))
		Expect(as("GETRANGE", own, "0", "9")).To(Equal("x"))
		other := "other-" + randomID()
		DeferCleanup(func() { fx.valkey("DEL", other) }) // a later spec looks at every key there is
		fx.valkey("SET", other, "kept", "EX", "60")
		for _, command := range [][]string{
			{"GETRANGE", other, "0", "9"}, {"SET", other, "x"}, {"DEL", other}, {"EXPIRE", other, "1"},
			{"GETRANGE", valkeyPrefix, "0", "9"}, {"GET", own}, {"GET", other},
			{"ZADD", other, "1", "x"}, {"ZRANGE", "other", "0", "-1"}, {"DEL", own, other},
			{"KEYS", "*"}, {"SCAN", "0"}, {"RANDOMKEY"}, {"DBSIZE"}, {"TYPE", own}, {"DUMP", own},
			{"COPY", own, valkeyPrefix + ":x"}, {"RENAME", own, valkeyPrefix + ":x"}, {"PERSIST", own},
			{"FLUSHALL"}, {"FLUSHDB"}, {"SWAPDB", "0", "1"}, {"CONFIG", "GET", "*"}, {"CONFIG", "SET", "appendonly", "no"},
			{"ACL", "LIST"}, {"ACL", "SETUSER", "krm-foyer", "+@all"}, {"ACL", "WHOAMI"}, {"INFO"}, {"CLIENT", "LIST"},
			{"MONITOR"}, {"SHUTDOWN"}, {"SAVE"}, {"REPLICAOF", "NO", "ONE"}, {"MODULE", "LIST"},
			{"EVAL", "return 1", "0"}, {"FUNCTION", "LIST"}, {"PUBLISH", "x", "x"}, {"SUBSCRIBE", "x"},
		} {
			Expect(as(command...)).To(HavePrefix("NOPERM"), "%v", command)
		}
		// Valkey's own configuration refuses this one before it asks who it is from.
		Expect(fx.valkey("ACL", "DRYRUN", "krm-foyer", "DEBUG", "SLEEP", "0")).To(ContainSubstring("no permissions to run the 'debug"))
		Expect(fx.valkey("GET", other)).To(Equal("kept"))

		By("who has no password, or a wrong one, gets nothing")
		for _, user := range []string{"default", "krm-foyer", "admin", "nobody"} {
			for _, wrong := range []string{"", "wrong-" + randomID()} {
				answer, login, _ := fx.valkeyExec(user, wrong, "GETRANGE", own, "0", "9")
				Expect(login).To(ContainSubstring("WRONGPASS"), "%s", user)
				Expect(answer).To(HavePrefix("NOAUTH"), "%s", user)
			}
		}
		By("and who has the password of Valkey's own probes")
		Expect(fx.valkeyAs("default", fx.valkeyPassword("default"), "GETRANGE", own, "0", "9")).To(HavePrefix("NOPERM"))
	})

	It("Attack: krm-foyer refuses a Valkey that it cannot be sure of, or that refuses it, and falls back to nothing", func(ctx SpecContext) {
		doors := each(ctx)
		signedIn := signInWith(ctx, doors[0].browser(), alice)
		plain := fx.plainValkey()
		wrong := "wrong-password-" + randomID()
		DeferCleanup(func() {
			fx.kubectl("-n", fx.foyerNamespace, "delete", "secret/"+wrong, "configmap/"+wrong, "--ignore-not-found")
		})
		fx.kubectl("-n", fx.foyerNamespace, "create", "secret", "generic", wrong, "--from-literal=password="+wrong)
		// The API server's own CA: a good one, and not the one that signed Valkey's certificate.
		var kubeconfig struct {
			Clusters []struct {
				Cluster struct {
					CA []byte `json:"certificate-authority-data"`
				} `json:"cluster"`
			} `json:"clusters"`
		}
		Expect(json.Unmarshal([]byte(fx.kubectl("config", "view", "--raw", "-o", "json")), &kubeconfig)).To(Succeed())
		fx.kubectl("-n", fx.foyerNamespace, "create", "configmap", wrong, "--from-literal=ca.crt="+string(kubeconfig.Clusters[0].Cluster.CA))
		valkeyIP := fx.kubectl("-n", valkeyNamespace, "get", "service", "valkey", "-o", "jsonpath={.spec.clusterIP}")

		type volumes = map[string]map[string]any
		for _, t := range []struct {
			name, says string // no says: it is well
			change     func([]string, volumes) []string
		}{
			{"unchanged", "", func(a []string, _ volumes) []string { return a }},
			{"plain-by-name", "", func(a []string, _ volumes) []string {
				return slices.DeleteFunc(withFlag(withFlag(a, "valkey-address", plain), "valkey-tls", "false"),
					func(a string) bool { return strings.HasPrefix(a, "-valkey-ca-file=") })
			}},
			{"no-tls", "TLS", func(a []string, _ volumes) []string { return withFlag(a, "valkey-address", plain) }},
			{"wrong-password", "WRONGPASS", func(a []string, v volumes) []string {
				v["valkey"]["secret"].(map[string]any)["secretName"] = wrong
				return a
			}},
			{"wrong-user", "WRONGPASS", func(a []string, _ volumes) []string { return withFlag(a, "valkey-username", "nobody") }},
			{"wrong-ca", "unknown authority", func(a []string, v volumes) []string {
				v["valkey-ca"]["configMap"].(map[string]any)["name"] = wrong
				return a
			}},
			{"wrong-name", "cannot validate certificate", func(a []string, _ volumes) []string {
				return withFlag(a, "valkey-address", valkeyIP+":6379")
			}},
			{"wrong-prefix", "NOPERM", func(a []string, _ volumes) []string { return withFlag(a, "valkey-key-prefix", "somebody-else") }},
		} {
			By(t.name)
			pod := fx.trial(t.name, t.change)
			d := fx.doorAt(pod)
			signIn := func() answer { return d.browser().login(ctx, bob, "/") }
			if t.says == "" {
				eventually(ctx, d.ready).WithTimeout(time.Minute).Should(Succeed())
				Expect(signIn().Code).To(Equal(http.StatusSeeOther))
				continue
			}
			logs := func() string { return fx.kubectl("-n", fx.foyerNamespace, "logs", pod, "--tail=-1") }
			eventually(ctx, logs).Should(And(ContainSubstring("the session store is not usable yet"), ContainSubstring(t.says)))
			eventually(ctx, d.ready).Should(MatchError(ContainSubstring("waiting for the session store")))
			for _, route := range []string{"/k8s/version", "/auth/session", "/auth/check"} {
				a := copyOf(signedIn.b, d).get(ctx, route)
				Expect(a.Code).To(Equal(http.StatusServiceUnavailable), "%s: %s", route, a.Body)
				assertNeverAudited(ctx, a.Marker)
			}
			assertLoginRefused(signIn(), http.StatusServiceUnavailable, "session-store-unavailable")
			Expect(d.ready()).NotTo(Succeed())
			Expect(logs()).NotTo(Or(ContainSubstring(wrong), ContainSubstring(fx.valkeyPassword("krm-foyer"))))
		}
	}, SpecTimeout(8*time.Minute))

	It("No token, cookie, session ID, CSRF token or password is in Valkey, a log or a metric, and who somebody is only in a log", func(ctx SpecContext) {
		doors := each(ctx)
		// Anything left of it is found, so a secret is not only looked for as a whole.
		secrets := map[string]string{foyerSecret: "the client secret"}
		for _, user := range []string{"krm-foyer", "admin", "default"} {
			secrets[fx.valkeyPassword(user)] = "the password in Valkey of " + user
		}
		who := map[string]string{alice: "an email address", bob: "an email address"}
		for i, d := range doors {
			other := doors[(i+1)%len(doors)]
			for _, email := range []string{alice, bob} {
				b := d.browser()
				authorize := b.startLogin(ctx, "/")
				name, value := b.loginCookie()
				secrets[name[len(loginCookiePrefix):]], secrets[value] = "a login cookie's name", "a login cookie"
				back := b.by(other.transport).get(ctx, b.atDex(ctx, authorize, email))
				Expect(back.Code).To(Equal(http.StatusSeeOther), "%s", back.Body)
				s := b.session(ctx)
				secrets[b.cookie(sessionCookie)], secrets[s.CSRFToken] = "a session cookie", "a CSRF token"
				who[s.Subject] = "a subject"
				if email == alice { // bob's stay, records and all
					signOut(ctx, user{name: email, b: b, csrf: s.CSRFToken})
				}
			}
		}
		Expect(secrets).NotTo(HaveKey(""))
		Expect(who).NotTo(HaveKey(""))
		// The second notice of a logout goes out after 30 seconds.
		time.Sleep(32 * time.Second)

		logs, held := fx.logsOf(fx.foyerNamespace, "krm-foyer"), fx.valkeyDump()
		Expect(held).To(ContainSubstring(":session:"), "there are no records to look at")
		holds := map[string]string{"Valkey": held, "a log": logs}
		for _, d := range doors {
			Expect(logs).To(ContainSubstring(d.pod), "nothing of %s was read", d.pod)
			holds["the metrics of "+d.pod] = fx.metricsOn(d.pod)
		}
		for where, text := range holds {
			for secret, what := range secrets {
				Expect(strings.Contains(text, secret)).To(BeFalse(), "%s has %s", where, what)
			}
			if where == "a log" {
				continue // a refusal's line names the user, as the issuer does (docs/design.md, "Interruptions")
			}
			for name, what := range who {
				Expect(strings.Contains(text, name)).To(BeFalse(), "%s has %s", where, what)
			}
		}
		// Every key is one of the two kinds there are, and expires.
		for _, key := range strings.Fields(fx.valkey("KEYS", "*")) {
			Expect(key).To(MatchRegexp(`^krm-foyer:(\{[A-Za-z0-9_-]{43}\}:(sessions|session:[A-Za-z0-9_-]+)|trial-[0-9a-f]+)$`))
			ttl, err := strconv.Atoi(fx.valkey("TTL", key))
			Expect(err).NotTo(HaveOccurred())
			Expect(ttl).NotTo(Equal(-1), "%s stays for ever", key)
		}
		leaks, _ := fx.credentialLeaks()
		Expect(leaks).To(BeEmpty())
	}, SpecTimeout(4*time.Minute))
})
