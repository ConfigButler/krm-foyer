//go:build e2e

package e2e

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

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
