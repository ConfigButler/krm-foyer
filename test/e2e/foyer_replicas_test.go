//go:build e2e

package e2e

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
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

// newConnections asks krm-foyer over a new connection each time, so that the requests go to
// every pod there is. Those to Dex share theirs: kubectl port-forward, which leads there,
// stops for good when one of many is reset.
type newConnections struct{ next http.RoundTripper }

func (n newConnections) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasPrefix(r.URL.String(), fx.foyerURL+"/") {
		r = r.Clone(r.Context())
		r.Close = true
	}
	return n.next.RoundTrip(r)
}

// What several pods have to do as one (docs/several-replicas.md). The fixture's main
// krm-foyer runs two, and the specs reach each by a door of its own, so that none depends on
// where a Service happens to send a request.
var _ = Describe("krm-foyer on several pods", Label("foyer"), func() {
	// each is a door to every pod, of which there must be two.
	each := func(ctx context.Context) []door {
		GinkgoHelper()
		doors := fx.doorsTo(ctx, "krm-foyer")
		Expect(len(doors)).To(BeNumerically(">=", 2), "the fixture runs one pod, which proves nothing here")
		return doors
	}
	signOut := func(ctx context.Context, u user) {
		GinkgoHelper()
		out := u.b.do(ctx, http.MethodPost, "/auth/logout", nil, u.proof())
		Expect(out.Code).To(Equal(http.StatusNoContent), "%s", out.Body)
	}
	signInAgain := func(ctx context.Context, u user) {
		GinkgoHelper()
		again := u.b.login(ctx, u.name, "/")
		Expect(again.Code).To(Equal(http.StatusSeeOther), "%s", again.Body)
	}

	It("finishes at one pod a login that another started, and once only", func(ctx SpecContext) {
		doors := each(ctx)
		for i, started := range doors {
			finished := doors[(i+1)%len(doors)]
			b := started.browser()
			authorize := b.startLogin(ctx, "/after")
			name, value := b.loginCookie()
			callback := b.atDex(ctx, authorize, alice)
			back := b.by(finished.transport).get(ctx, callback)
			Expect(back.Code).To(Equal(http.StatusSeeOther), "%s", back.Body)
			Expect(back.Header.Get("Location")).To(Equal("/after"))
			for _, d := range doors {
				Expect(b.by(d.transport).session(ctx).Email).To(Equal(alice), "at %s", d.pod)
			}

			By("the used callback, with a copy of its login cookie, getting no session at any pod")
			for _, d := range doors {
				thief := d.browser()
				thief.setCookie(name, value)
				assertLoginRefused(thief.get(ctx, callback), http.StatusBadGateway, "token-exchange-failed")
				Expect(thief.cookie(sessionCookie)).To(BeEmpty())
			}
		}
	})

	for how, leave := range map[string]func(context.Context, user){
		"a logout":                        signOut,
		"a new login in the same browser": signInAgain,
	} {
		It("ends what a session has open at every pod on "+how+" at any one, and nothing of anyone else's", func(ctx SpecContext) {
			ns := fx.namespace()
			fx.grant(ns, aliceK8sName, "configmaps", "get", "list", "watch")
			fx.grant(ns, bobK8sName, "configmaps", "get", "list", "watch")
			doors := each(ctx)
			// open gives u a stream and a native watch at every pod.
			open := func(u user) (streams, watches []*stream) {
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
			staying := signInWith(ctx, doors[0].browser(), bob)
			bobStreams, bobWatches := open(staying)

			for _, d := range doors {
				By("at " + d.pod)
				leaving := signInWith(ctx, d.browser(), alice)
				streams, watches := open(leaving)
				before := fx.metric(cutForSessionEnded)
				leave(ctx, leaving)
				left := time.Now()

				mine := append(streams, watches...)
				inParallel(len(mine), len(mine), func(i int) {
					at, err := mine[i].end(30 * time.Second)
					Expect(err).To(HaveOccurred(), "%s ended cleanly; a response cut short is aborted", mine[i].target)
					Expect(at.Sub(left)).To(BeNumerically("<=", endsWithin), mine[i].target)
				})
				Expect(fx.metric(cutForSessionEnded)).To(Equal(before+float64(len(mine))), "something else ended, or ended otherwise")
				for _, s := range mine {
					assertCancelledUpstream(ctx, s.Marker, aliceK8sName)
				}
			}

			By("bob's, at every pod, still getting what happens")
			createConfigMaps(ns, "after-alice")
			for i := range doors {
				added := bobStreams[i].until("added")
				Expect(added[len(added)-1].Object.Metadata.Name).To(Equal("after-alice"))
				Expect(bobWatches[i].event()).To(ContainSubstring("after-alice"))
			}
		}, SpecTimeout(4*time.Minute))
	}

	It("lets nobody but its own pods reach the port they tell each other on", func(ctx SpecContext) {
		const port = "9091"
		doors := each(ctx)
		var ips []string
		for _, d := range doors {
			ips = append(ips, fx.kubectl("-n", fx.foyerNamespace, "get", "pod", d.pod, "-o", "jsonpath={.status.podIP}"))
		}
		own := "app.kubernetes.io/name=krm-foyer,app.kubernetes.io/instance=krm-foyer"
		service := "krm-foyer-pods." + fx.foyerNamespace + ".svc.cluster.local"
		// run succeeds when script does, in a pod with labels in ns. So a pod that did not run
		// is not mistaken for one that was refused.
		run := func(ns, labels, script string) {
			GinkgoHelper()
			out, err := fx.probe(ctx, ns, labels, "sh", "-c", script)
			Expect(err).NotTo(HaveOccurred(), "a pod in %s with %s: %s\n%s", ns, labels, script, out)
		}
		const connects = "nc -z -w 5 %s " + port

		By("a pod that is one of them, by its labels: the policy's one way in, and the port is there")
		for _, ip := range ips {
			run(fx.foyerNamespace, own, fmt.Sprintf(connects, ip))
		}

		By("any other pod: in this namespace, of another release, or in another namespace whatever its labels")
		for _, from := range []struct{ ns, labels string }{
			{fx.foyerNamespace, "app=not-krm-foyer"},
			{fx.foyerNamespace, "app.kubernetes.io/name=krm-foyer"},
			{fx.foyerNamespace, "app.kubernetes.io/name=krm-foyer,app.kubernetes.io/instance=krm-foyer-brief"},
			{"fixture", own},
		} {
			run(from.ns, from.labels, "nslookup -type=a "+service+" && ! "+fmt.Sprintf(connects, service))
			for _, ip := range ips {
				run(from.ns, from.labels, "! "+fmt.Sprintf(connects, ip))
			}
		}

		By("the origin, where the path of a notice is like any other that is not there")
		for _, d := range doors {
			notice := d.browser().do(ctx, http.MethodPost, "/notice", []byte("x"), nil)
			nothing := d.browser().do(ctx, http.MethodPost, "/no-such-path", []byte("x"), nil)
			Expect(notice.Code).To(And(Equal(nothing.Code), BeNumerically(">=", 400)), "%s", notice.Body)
		}

		By("no Service but the headless one has the port, and the node has it nowhere")
		var services struct {
			Items []struct {
				Metadata struct{ Name string }
				Spec     struct {
					ClusterIP string
					Ports     []struct {
						Port       int
						TargetPort any
					}
				}
			}
		}
		Expect(json.Unmarshal([]byte(fx.kubectl("-n", fx.foyerNamespace, "get", "services",
			"-l", "app.kubernetes.io/instance=krm-foyer", "-o", "json")), &services)).To(Succeed())
		var with []string
		for _, s := range services.Items {
			for _, p := range s.Spec.Ports {
				if p.Port == 9091 || fmt.Sprint(p.TargetPort) == port || p.TargetPort == "notices" {
					with = append(with, s.Metadata.Name+" "+s.Spec.ClusterIP)
				}
			}
		}
		Expect(with).To(ConsistOf("krm-foyer-pods None"))
		node, _, err := net.SplitHostPort(fx.foyerAddr)
		Expect(err).NotTo(HaveOccurred())
		c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort(node, port))
		if err == nil {
			_ = c.Close()
		}
		Expect(err).To(HaveOccurred(), "the node answers on port %s", port)
	}, SpecTimeout(4*time.Minute))

	It("answers a logout at once while other pods cannot be told, tells the rest, and counts those it could not", func(ctx SpecContext) {
		const delivered, failed = `krm_foyer_logout_notices_total{result="delivered"}`, `krm_foyer_logout_notices_total{result="failed"}`
		ns := fx.namespace()
		fx.grant(ns, aliceK8sName, "configmaps", "get", "list", "watch")
		doors := each(ctx)
		leaving := signInWith(ctx, doors[0].browser(), alice)
		var open []*stream
		for _, d := range doors {
			at := leaving
			at.b = leaving.b.by(d.transport)
			s := at.open(ctx, configMapStream(ns))
			s.until("synced")
			open = append(open, s)
		}
		// One that nothing listens in, and one that takes the connection and never answers.
		refusing := fx.standIn(ctx, "krm-foyer", "sleep", "600")
		silent := fx.standIn(ctx, "krm-foyer", "nc", "-ll", "-p", "9091", "-e", "sleep", "600")
		told, missed := fx.metricOn(doors[0].pod, delivered), fx.metricOn(doors[0].pod, failed)

		asked := time.Now()
		signOut(ctx, leaving)
		left := time.Now()
		// Telling a pod may take 3 seconds, and nobody waits for that.
		Expect(left.Sub(asked)).To(BeNumerically("<", time.Second))
		inParallel(len(open), len(open), func(i int) {
			at, err := open[i].end(30 * time.Second)
			Expect(err).To(HaveOccurred(), "%s ended cleanly; a response cut short is aborted", doors[i].pod)
			Expect(at.Sub(left)).To(BeNumerically("<=", endsWithin), "at %s", doors[i].pod)
		})
		eventually(ctx, func() float64 { return fx.metricOn(doors[0].pod, failed) - missed }).Should(BeNumerically(">=", 2))
		Expect(fx.metricOn(doors[0].pod, delivered) - told).To(BeNumerically(">=", len(doors)-1))
		said := fx.kubectl("-n", fx.foyerNamespace, "logs", doors[0].pod, "--tail=-1")
		Expect(said).To(And(ContainSubstring("pods were not told of a logout"), ContainSubstring(refusing), ContainSubstring(silent)))
	}, SpecTimeout(4*time.Minute))

	It("keeps tokens, cookies and session IDs out of the logs and the metrics of every pod", func(ctx SpecContext) {
		doors := each(ctx)
		secrets := map[string]string{}
		var ofPods strings.Builder
		for i, d := range doors {
			other := doors[(i+1)%len(doors)]
			b := d.browser()
			authorize := b.startLogin(ctx, "/")
			name, value := b.loginCookie()
			secrets[name[len(loginCookiePrefix):]], secrets[value] = "a login cookie's name", "a login cookie"
			back := b.by(other.transport).get(ctx, b.atDex(ctx, authorize, alice))
			Expect(back.Code).To(Equal(http.StatusSeeOther), "%s", back.Body)
			s := b.session(ctx)
			secrets[b.cookie(sessionCookie)], secrets[s.CSRFToken] = "a session cookie", "a CSRF token"
			signOut(ctx, user{name: alice, b: b, csrf: s.CSRFToken})
		}
		Expect(secrets).NotTo(HaveKey(""))
		// The second notice of a logout goes out after 30 seconds.
		time.Sleep(32 * time.Second)
		ofPods.WriteString(fx.logsOf(fx.foyerNamespace, "krm-foyer"))
		for _, d := range doors {
			ofPods.WriteString(fx.metricsOn(d.pod))
			Expect(ofPods.String()).To(ContainSubstring(d.pod), "nothing of %s was read", d.pod)
		}
		for secret, what := range secrets {
			Expect(strings.Contains(ofPods.String(), secret)).To(BeFalse(), "%s in a log or the metrics", what)
		}
		leaks, _ := fx.credentialLeaks()
		Expect(leaks).To(BeEmpty())
	}, SpecTimeout(3*time.Minute))

	It("takes a new session key in three steps, with no 401 for anyone signed in", func(ctx SpecContext) {
		each(ctx)
		const secret, entry = "krm-foyer-session-keys", "session-keys"
		read, err := base64.StdEncoding.DecodeString(fx.kubectl("-n", fx.foyerNamespace, "get", "secret", secret,
			"-o", `jsonpath={.data.`+entry+`}`))
		Expect(err).NotTo(HaveOccurred())
		original := strings.TrimSpace(string(read))
		fresh := make([]byte, 32)
		_, _ = rand.Read(fresh)
		added := base64.StdEncoding.EncodeToString(fresh)
		// roll makes lines the keys, and replaces the pods, of which no fewer serve meanwhile.
		roll := func(ctx context.Context, lines ...string) {
			GinkgoHelper()
			patch, err := json.Marshal(map[string]any{"stringData": map[string]string{entry: strings.Join(lines, "\n")}})
			Expect(err).NotTo(HaveOccurred())
			fx.kubectl("-n", fx.foyerNamespace, "patch", "secret", secret, "--type=merge", "-p", string(patch))
			wanted, _ := fx.podsOf("krm-foyer")
			rolling, done := context.WithCancel(ctx)
			var wg sync.WaitGroup
			wg.Go(func() {
				defer GinkgoRecover()
				for rolling.Err() == nil {
					serving := fx.kubectl("-n", fx.foyerNamespace, "get", "deployment", "krm-foyer", "-o", "jsonpath={.status.availableReplicas}")
					Expect(serving).To(Or(Equal(strconv.Itoa(wanted)), Equal(strconv.Itoa(wanted+1))), "pods that serve during a rollout")
					time.Sleep(200 * time.Millisecond)
				}
			})
			defer wg.Wait()
			defer done()
			fx.replaceFoyer(ctx, "rollout", "restart", "deployment/krm-foyer")
		}
		DeferCleanup(func(ctx SpecContext) { roll(ctx, original) }, NodeTimeout(3*time.Minute))

		spread := newConnections{fx.transportTo(fx.foyerAddr)}
		// during asks as each of users, ten times a second, while work runs, and expects answers
		// that know them. What else can go wrong in a rollout is not this spec's.
		during := func(users []user, work func()) {
			GinkgoHelper()
			var mu sync.Mutex
			codes := map[int]int{}
			asking, stop := context.WithCancel(ctx)
			var wg sync.WaitGroup
			for _, u := range users {
				wg.Go(func() {
					client := u.b.by(spread).client
					for asking.Err() == nil {
						resp, err := client.Get(fx.foyerURL + "/k8s/version")
						mu.Lock()
						if err != nil {
							codes[0]++
						} else {
							codes[resp.StatusCode]++
							_ = resp.Body.Close()
						}
						mu.Unlock()
						time.Sleep(100 * time.Millisecond)
					}
				})
			}
			work()
			stop()
			wg.Wait()
			Expect(codes[http.StatusOK]).To(BeNumerically(">", 50), "too few answers to say anything: %v", codes)
			Expect(codes).NotTo(HaveKey(http.StatusUnauthorized), "%v", codes)
		}

		old := signIn(ctx, alice)
		By("step 1: the new key after the old one")
		during([]user{old}, func() { roll(ctx, original, added) })

		By("step 2: the new key first, while people sign in, whose cookies are of either key")
		var newer []user
		during([]user{old}, func() {
			rolling, done := context.WithCancel(ctx)
			var wg sync.WaitGroup
			wg.Go(func() {
				defer GinkgoRecover()
				for rolling.Err() == nil {
					newer = append(newer, signInWith(ctx, fx.browserVia(spread), bob))
					time.Sleep(200 * time.Millisecond)
				}
			})
			roll(ctx, added, original)
			done()
			wg.Wait()
		})
		Expect(len(newer)).To(BeNumerically(">", 1))
		during(append(newer, old), func() { time.Sleep(6 * time.Second) })

		By("step 3: without the old key, once the sessions it sealed have ended")
		now := signIn(ctx, alice)
		during([]user{now}, func() { roll(ctx, added) })
		Expect(old.b.by(spread).get(ctx, "/k8s/version").Code).To(Equal(http.StatusUnauthorized), "the old key is gone")
	}, SpecTimeout(6*time.Minute))
})
