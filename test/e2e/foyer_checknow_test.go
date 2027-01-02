//go:build e2e

package e2e

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// soon is how long after a call somebody may still read what they no longer may, at any pod
// (docs/live-access.md, "A call to check now").
const soon = 2 * time.Second

// The series of the calls.
const (
	callsListening = "krm_foyer_recheck_listening"
	calledDenied   = `krm_foyer_recheck_called_checks_total{result="denied"}`
	calledAllowed  = `krm_foyer_recheck_called_checks_total{result="allowed"}`
	messagesTaken  = `krm_foyer_recheck_messages_total{result="taken"}`
	messagesLost   = `krm_foyer_recheck_messages_total{result="refused"}`
)

// checked is an API server with a krm-foyer of two pods in front of it, which takes calls to
// check what is open (recheck.sh). In it, people read ConfigMaps of a namespace: bob until his
// grant is taken away, and alice, who keeps hers.
type checked struct {
	judge
	// A call goes to here, and what is open is at there, the other pod.
	here, there string
	// call is where here takes calls, and door the way to there for a browser.
	call  string
	door  door
	ns    string
	alice user
	bob   user
	// revoke takes bob's grant away.
	revoke func()
}

func checkedAt(ctx context.Context, name string) *checked {
	GinkgoHelper()
	c := &checked{judge: judgeNamed(name)}
	pods := fx.settled(ctx, c.release)
	Expect(pods).To(HaveLen(2))
	c.here, c.there = pods[0].name, pods[1].name
	c.call, c.door = fx.portOf(c.here, "recheck"), fx.doorTo(ctx, c.there)
	eventually(ctx, func() map[string]float64 { return fx.metricEach(c.release, callsListening) }).Should(HaveEach(1.0))
	c.ns = c.namespace()
	c.kubectl("-n", c.ns, "create", "configmap", "first")
	c.grant(c.ns, c.byBrowser+alice, "configmaps", "get", "list", "watch")
	c.revoke = c.grant(c.ns, c.byBrowser+bob, "configmaps", "get", "list", "watch")
	c.alice, c.bob = signInWith(ctx, c.door.browser(), alice), signInWith(ctx, c.door.browser(), bob)
	if c.workspace != "" {
		c.letIn(c.byBrowser + alice)
		c.letIn(c.byBrowser + bob)
		// kcp's own rules follow a moment behind.
		for _, u := range []user{c.alice, c.bob} {
			c.answers(ctx, u.token, configMapsOf(c.ns), http.StatusOK)
		}
	}
	return c
}

// stream and watch are u reading the ConfigMaps in both ways.
func (c *checked) stream(ctx context.Context, u user) *stream {
	GinkgoHelper()
	s := u.open(ctx, configMapStream(c.ns)+c.target)
	s.until("synced")
	return s
}

func (c *checked) watch(ctx context.Context, u user) *stream {
	GinkgoHelper()
	s := u.open(ctx, fx.foyerURL+c.api+configMapsOf(c.ns)+"?watch=1")
	Expect(s.resp.StatusCode).To(Equal(http.StatusOK))
	s.event()
	return s
}

// fate is how an answer ended, and when.
type fate struct {
	what string
	s    *stream
	done chan struct{}
	at   time.Time
	err  error
}

// fateOf reads s to its end. Nothing else may read it from then on.
func fateOf(what string, s *stream) *fate {
	f := &fate{what: what, s: s, done: make(chan struct{})}
	go func() {
		defer close(f.done)
		_, f.err = io.Copy(&s.read, s.body)
		f.at = time.Now()
	}()
	DeferCleanup(func() {
		_ = s.resp.Body.Close()
		<-f.done
	})
	return f
}

// fates follows what is open to each one's end.
func fates(open map[string]*stream) (all []*fate) {
	for what, s := range open {
		all = append(all, fateOf(what, s))
	}
	return all
}

// stillOpen checks that none has ended, for a while.
func stillOpen(all []*fate, during time.Duration, why string) {
	GinkgoHelper()
	time.Sleep(during)
	for _, f := range all {
		select {
		case <-f.done:
			Fail(f.what + " ended " + why + ": " + f.s.read.String())
		default:
		}
	}
}

// ended waits until all of them have, each because the API server said no, and returns how long
// after since the last one did.
func ended(all []*fate, since time.Time, within time.Duration) (last time.Duration) {
	GinkgoHelper()
	for _, f := range all {
		select {
		case <-f.done:
		case <-time.After(time.Until(since.Add(within + 10*time.Second))):
			Fail(f.what + " stays open")
		}
		took := f.at.Sub(since)
		Expect(took).To(BeNumerically("<", within), "%s", f.what)
		if strings.Contains(f.s.target, "/stream/v1") {
			Expect(f.err).NotTo(HaveOccurred(), "%s", f.what)
			Expect(f.s.read.String()).To(ContainSubstring("FORBIDDEN"), "%s", f.what)
		} else {
			Expect(f.err).To(HaveOccurred(), "%s ended cleanly; a response cut short is aborted", f.what)
		}
		last = max(last, took)
	}
	return last
}

// goesOn checks that a stream of ConfigMaps is open and shows what changes.
func (c *checked) goesOn(s *stream) {
	GinkgoHelper()
	c.kubectl("-n", c.ns, "patch", "configmap", "first", "--type=merge", "-p", `{"data":{"text":"`+randomID()+`"}}`)
	s.until("modified")
}

// caller calls with the certificate of certDir's NAME, or with none.
func caller(certificate ...string) *http.Client {
	GinkgoHelper()
	c := webhookClient(certificate...)
	c.Transport.(*http.Transport).TLSClientConfig.ServerName = "krm-foyer-recheck.krm-foyer.svc"
	return c
}

// said is krm-foyer's answer to a call.
type said struct {
	Code               int
	ThisPod, OtherPods string
}

var told = said{Code: 200, ThisPod: "checking", OtherPods: "told"}

// checkNow makes a call about user, or about everybody if that is empty, at c's cluster. It fails
// if krm-foyer takes longer to answer than anybody should wait.
func (c *checked) checkNow(ctx context.Context, user string) said {
	GinkgoHelper()
	about := map[string]string{}
	if user != "" {
		about["user"] = user
	}
	if c.workspace != "" {
		about["cluster"] = c.workspace
	}
	body, err := json.Marshal(about)
	Expect(err).NotTo(HaveOccurred())
	answer, err := calls(ctx, caller("recheck/operator"), "https://"+c.call+"/check", string(body))
	Expect(err).NotTo(HaveOccurred())
	return answer
}

func calls(ctx context.Context, client *http.Client, url, body string) (answer said, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		return answer, err
	}
	began := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return answer, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return answer, err
	}
	if took := time.Since(began); took > 3*time.Second {
		return answer, fmt.Errorf("it took %v to answer a call", took)
	}
	_ = json.Unmarshal(raw, &answer) // whatever else it says is no answer
	answer.Code = resp.StatusCode
	return answer, nil
}

// callsSeen is how often krm-foyer was called, whatever came of it.
func (c *checked) callsSeen() (n float64) {
	GinkgoHelper()
	for _, result := range []string{"told", "not_told", "alone", "invalid"} {
		n += fx.metricOf(c.release, `krm_foyer_recheck_calls_total{result="`+result+`"}`)
	}
	return n
}

// mayUseChannels gives krm-foyer's user in Valkey its channels, or takes them away with the
// connections that listen there. Nothing else changes for it.
func mayUseChannels(may bool) {
	GinkgoHelper()
	rules := []string{"ACL", "SETUSER", "krm-foyer", "resetchannels"}
	if may {
		rules = append(rules, "&krm-foyer:recheck", "&krm-foyer:kcp:recheck")
	}
	Expect(fx.valkey(rules...)).To(Equal("OK"))
}

// saidIn is what was published in channels while during ran, by channel.
func saidIn(ctx context.Context, channels []string, during func()) map[string][]string {
	GinkgoHelper()
	cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--kubeconfig", filepath.Join(fx.dir, "kubeconfig"),
		"-n", valkeyNamespace, "exec", "-i", "deployment/valkey", "-c", "valkey", "--", "sh", "-c",
		`read -r VALKEYCLI_AUTH; export VALKEYCLI_AUTH; exec timeout 8 valkey-cli --no-raw --tls --cacert /tls/ca.crt --user admin "$@"`,
		"sh", "SUBSCRIBE"}, channels...)...)
	cmd.Stdin = strings.NewReader(fx.valkeyPassword("admin") + "\n")
	var out strings.Builder
	cmd.Stdout = &out
	Expect(cmd.Start()).To(Succeed())
	time.Sleep(3 * time.Second) // until it listens: what it printed comes at the end
	during()
	var exit *exec.ExitError
	if err := cmd.Wait(); err != nil {
		Expect(errors.As(err, &exit)).To(BeTrue(), "%v", err) // timeout's
	}
	heard := map[string][]string{}
	lines := strings.Split(out.String(), "\n")
	text := func(line string) string {
		_, quoted, _ := strings.Cut(line, ") ")
		s, err := strconv.Unquote(strings.TrimSpace(quoted))
		Expect(err).NotTo(HaveOccurred(), "%s", line)
		return s
	}
	for i, line := range lines {
		if strings.HasSuffix(line, `"message"`) {
			heard[text(lines[i+1])] = append(heard[text(lines[i+1])], text(lines[i+2]))
		}
	}
	return heard
}

// publish says message in channel, as somebody could who took Valkey over.
func publish(channel, message string) {
	GinkgoHelper()
	Expect(fx.valkey("EVAL", `return redis.call('PUBLISH', ARGV[1], (ARGV[2]:gsub('..', function(h) return string.char(tonumber(h, 16)) end)))`,
		"0", channel, hex.EncodeToString([]byte(message)))).NotTo(Equal("0"), "nobody listens in %s", channel)
}

// A call to check what is open now (docs/live-access.md). The timer asks every ten minutes here
// (recheck.sh), so within a spec nothing is asked that was not called for.
var _ = Describe("A call to check what is open now", Label("recheck"), func() {
	for _, name := range judges {
		It("ends what somebody may no longer read, at the other pod within two seconds, and nothing of anybody else: "+name, func(ctx SpecContext) {
			c := checkedAt(ctx, name)
			bobs := map[string]*stream{"bob's stream": c.stream(ctx, c.bob), "bob's native watch": c.watch(ctx, c.bob)}
			alices := map[string]*stream{"alice's stream": c.stream(ctx, c.alice), "alice's native watch": c.watch(ctx, c.alice)}
			revoke := c.revoke
			about := c.byBrowser + bob // on Kubernetes the call is about bob, and on kcp about a workspace
			if name == "Kubernetes" {
				shared, revokeShared := roleBindingStream(fx.sharedNamespace), fx.grant(fx.sharedNamespace, bobK8sName, "rolebindings.rbac.authorization.k8s.io", "get", "list", "watch")
				DeferCleanup(revokeShared)
				DeferCleanup(fx.grant(fx.sharedNamespace, aliceK8sName, "rolebindings.rbac.authorization.k8s.io", "get", "list", "watch"))
				revokeLog := fx.grant("valkey", bobK8sName, "pods/log", "get")
				DeferCleanup(revokeLog)
				pod := fx.kubectl("-n", "valkey", "get", "pods", "-l", "app.kubernetes.io/name=valkey", "-o", "jsonpath={.items[0].metadata.name}")
				bobs["bob's followed log"] = c.bob.watch(ctx, "/api/v1/namespaces/valkey/pods/"+pod+"/log?follow=true&tailLines=1")
				Expect(bobs["bob's followed log"].resp.StatusCode).To(Equal(http.StatusOK))
				for who, u := range map[string]struct {
					user
					open map[string]*stream
				}{"bob's": {c.bob, bobs}, "alice's": {c.alice, alices}} {
					s := u.user.open(ctx, shared)
					s.until("synced")
					u.open[who+" stream from a shared watch"] = s
				}
				revoke = func() { c.revoke(); revokeLog(); revokeShared() }
			} else {
				about = ""
				// The same bob, with another name in a workspace that the call is not about.
				other := fx.kcp.globex
				ns := other.namespace()
				other.kubectl("-n", ns, "create", "configmap", "first")
				other.letIn("globex:" + bob)
				DeferCleanup(other.grant(ns, "globex:"+bob, "configmaps", "get", "list", "watch"))
				other.answers(ctx, c.bob.token, configMapsOf(ns), http.StatusOK)
				s := c.bob.open(ctx, configMapStream(ns)+"&target="+other.name)
				s.until("synced")
				alices["bob's stream of another workspace"] = s
			}
			denied, allowed := fx.metricOn(c.there, calledDenied), fx.metricOn(c.there, calledAllowed)

			revoke()
			ofBob := fates(bobs)
			// Who an answer is for is asked once it is open for a second. Until then any call about the
			// cluster is about it.
			time.Sleep(2 * time.Second)
			if about != "" {
				By("nothing ending by itself, nor by a call about somebody with almost his name")
				for _, like := range []string{"bob", "OIDC:BOB@EXAMPLE.COM", "oidc:bob@example.com ", "oidc:bob@example.co", "oidc:bob*", "*", "oidc:", aliceK8sName} {
					Expect(c.checkNow(ctx, like)).To(Equal(told), "%q", like)
				}
			}
			stillOpen(ofBob, 3*time.Second, "without a call about him")

			called := time.Now()
			Expect(c.checkNow(ctx, about)).To(Equal(told))
			took := ended(ofBob, called, soon)
			GinkgoWriter.Printf("%s: all %d answers of bob ended %v after the call at the other pod\n", name, len(ofBob), took)
			AddReportEntry("ended after the call", took)

			By("alice's going on, which were asked about if the call was about everybody")
			c.goesOn(alices["alice's stream"])
			stillOpen(fates(alices), 3*time.Second, "with bob's")
			Expect(fx.metricOn(c.there, calledDenied)-denied).To(BeNumerically(">=", len(bobs)), "checks of bob's")
			// Once for the call about her, and for the one about her workspace.
			Expect(fx.metricOn(c.there, calledAllowed)-allowed).To(BeNumerically(">=", 2), "checks of alice's")
			for _, pod := range []string{c.here, c.there} {
				Expect(fx.metricsOn(pod)).NotTo(ContainSubstring("example.com"), "somebody's name in the metrics of %s", pod)
			}
			Expect(fx.logsOf(fx.foyerNamespace, c.release)).NotTo(ContainSubstring("oidc:bob*"), "a call's name in a log")
		}, SpecTimeout(2*time.Minute))
	}

	It("ends an answer that is being opened as the grant goes and the call comes, and says so if none of it was sent yet", func(ctx SpecContext) {
		c := checkedAt(ctx, "Kubernetes")
		c.revoke()
		byKubernetes, byFoyer, endedOnes, broken, last := 0, 0, 0, 0, time.Duration(0)
		for round := range 24 {
			revoke := c.grant(c.ns, bobK8sName, "configmaps", "get", "list", "watch")
			c.answers(ctx, c.bob.token, configMapsOf(c.ns), http.StatusOK)
			type opening struct {
				s   *stream
				err error
			}
			opened := make(chan opening, 1)
			go func() {
				defer GinkgoRecover()
				defer close(opened)
				time.Sleep(time.Duration(round) * 3 * time.Millisecond) // kubectl takes some 30 ms
				s, err := c.bob.tryOpen(ctx, fx.foyerURL+c.api+configMapsOf(c.ns)+"?watch=1")
				opened <- opening{s, err}
			}()
			revoke()
			called := time.Now()
			Expect(c.checkNow(ctx, bobK8sName)).To(Equal(told))
			o := <-opened
			switch {
			case o.err != nil:
				broken++
			case o.s.resp.StatusCode == http.StatusForbidden && o.s.resp.Header.Get("Krm-Foyer-Interruption") == "":
				byKubernetes++
			case o.s.resp.StatusCode == http.StatusForbidden:
				Expect(o.s.resp.Header.Get("Krm-Foyer-Interruption")).To(Equal("AccessEnded"))
				byFoyer++
			default:
				Expect(o.s.resp.StatusCode).To(Equal(http.StatusOK))
				last = max(last, ended([]*fate{fateOf(fmt.Sprintf("the watch of round %d", round), o.s)}, called, soon))
				endedOnes++
			}
		}
		GinkgoWriter.Printf("%d watches ended, within %v of the call; %d were refused by Kubernetes, %d by krm-foyer, and %d connections broke\n",
			endedOnes, last, byKubernetes, byFoyer, broken)
		Expect(endedOnes).To(BeNumerically(">", 0), "each was refused, so this shows nothing")
		// Once krm-foyer has begun to write the head, there is nothing but to cut the connection, and
		// the browser may not have the head yet. That is some microseconds of each opening.
		Expect(broken).To(BeNumerically("<=", 1), "connections that broke, where a 403 was possible")
	}, SpecTimeout(3*time.Minute))

	It("Attack: nobody calls without a certificate of the callers' CA, nor through the browsers' address", func(ctx SpecContext) {
		c := checkedAt(ctx, "Kubernetes")
		bobs := []*fate{fateOf("bob's stream", c.stream(ctx, c.bob)), fateOf("bob's native watch", c.watch(ctx, c.bob))}
		c.revoke()
		before := c.callsSeen()
		for who, client := range map[string]*http.Client{
			"nobody":                         caller(),
			"somebody with another CA's":     caller("recheck/stranger"),
			"somebody of the CA it is under": caller("recheck/tls"),
		} {
			answer, err := calls(ctx, client, "https://"+c.call+"/check", `{}`)
			Expect(err).To(HaveOccurred(), "%s gets %+v", who, answer)
		}
		_, err := calls(ctx, caller(), "http://"+c.call+"/check", `{}`)
		if err == nil { // Go's server says in plain HTTP that it wants TLS
			Expect(c.callsSeen()).To(Equal(before))
		}
		for _, path := range []string{"/check", "/recheck", "/auth/check", "/k8s/check", "/k8s/../check"} {
			h := c.bob.proof()
			h.Set("Content-Type", "application/json")
			a := c.bob.b.do(ctx, http.MethodPost, path, []byte(`{}`), h)
			Expect(string(a.Body)).NotTo(ContainSubstring("thisPod"), "%s: %d", path, a.Code)
			_, err := calls(ctx, caller("recheck/operator"), "https://"+c.door.addr+path, `{}`)
			_ = err // it has another name there; what counts is that nothing is checked
		}
		stillOpen(bobs, 3*time.Second, "after a call that nobody may make")
		Expect(c.callsSeen()).To(Equal(before))

		By("the real caller, at the same address")
		called := time.Now()
		Expect(c.checkNow(ctx, "")).To(Equal(told))
		ended(bobs, called, soon)
		slices := fx.kubectl("-n", fx.foyerNamespace, "get", "endpointslices", "-l", "kubernetes.io/service-name=krm-foyer-recheck",
			"-o", "jsonpath={range .items[*]}{.ports[*].port} {.endpoints[*].targetRef.name}{end}")
		Expect(strings.Fields(slices)).To(ConsistOf("8445", c.here, c.there), "the chart's Service for calls leads elsewhere")
	}, SpecTimeout(2*time.Minute))

	It("Attack: what somebody says in Valkey in krm-foyer's place, or says again, is not listened to", func(ctx SpecContext) {
		c, kcp := checkedAt(ctx, "Kubernetes"), checkedAt(ctx, "kcp")
		const channel, channelOfKcp = "krm-foyer:recheck", "krm-foyer:kcp:recheck"
		heard := saidIn(ctx, []string{channel, channelOfKcp}, func() {
			Expect(c.checkNow(ctx, "")).To(Equal(told))
			Expect(c.checkNow(ctx, bobK8sName)).To(Equal(told))
			Expect(kcp.checkNow(ctx, "")).To(Equal(told))
		})
		Expect(heard[channel]).To(HaveLen(2), "%q", heard)
		Expect(heard[channelOfKcp]).To(HaveLen(1), "%q", heard)
		for _, messages := range heard {
			for _, m := range messages {
				Expect(m).NotTo(ContainSubstring("bob"))
				Expect(m).NotTo(ContainSubstring("user"))
			}
		}
		bobs := []*fate{fateOf("bob's stream", c.stream(ctx, c.bob)), fateOf("bob's native watch", c.watch(ctx, c.bob))}
		c.revoke()
		taken, refused := fx.metricOn(c.there, messagesTaken), fx.metricOn(c.there, messagesLost)
		forged := []string{
			heard[channel][0], heard[channel][1], heard[channelOfKcp][0], // again, and in another deployment
			heard[channel][0][:len(heard[channel][0])-1], heard[channel][0] + "x",
			"", "{}", `{"from":"x","n":99,"at":` + strconv.FormatInt(time.Now().Unix(), 10) + `,"check":[{"cluster":"","user":""}]}`,
		}
		for _, m := range forged {
			publish(channel, m)
		}
		fx.valkey("EVAL", "return redis.call('PUBLISH', ARGV[1], string.rep('x', 1024 * 1024))", "0", channel)
		stillOpen(bobs, 3*time.Second, "after a message that no pod sent")
		Expect(fx.metricOn(c.there, messagesTaken)).To(Equal(taken))
		Expect(fx.metricOn(c.there, messagesLost)).To(BeNumerically(">=", refused+float64(len(forged))))

		By("a real call being heard all the same")
		eventually(ctx, func() map[string]float64 { return fx.metricEach(c.release, callsListening) }).Should(HaveEach(1.0))
		called := time.Now()
		Expect(c.checkNow(ctx, bobK8sName)).To(Equal(told))
		ended(bobs, called, soon)
	}, SpecTimeout(3*time.Minute))

	It("says so when the other pods are not reached, does its own part, and a pod that hears again checks everything", func(ctx SpecContext) {
		c := checkedAt(ctx, "Kubernetes")
		atHere := c.bob
		atHere.b = c.bob.b.by(fx.doorTo(ctx, c.here).transport)
		mine := []*fate{fateOf("bob's stream", c.stream(ctx, atHere)), fateOf("bob's native watch", c.watch(ctx, atHere))}
		others := []*fate{fateOf("bob's stream at the other pod", c.stream(ctx, c.bob)), fateOf("bob's native watch at the other pod", c.watch(ctx, c.bob))}
		staying := c.stream(ctx, c.alice)
		DeferCleanup(func() { mayUseChannels(true) })
		mayUseChannels(false)
		eventually(ctx, func() map[string]float64 { return fx.metricEach(c.release, callsListening) }).Should(HaveEach(0.0))

		stillOpen(mine, 0, "before the call")
		c.revoke()
		called := time.Now()
		Expect(c.checkNow(ctx, bobK8sName)).To(Equal(said{Code: 503, ThisPod: "checking", OtherPods: "not told"}))
		ended(mine, called, soon)
		stillOpen(others, 3*time.Second, "though that pod was not told")

		again := time.Now()
		mayUseChannels(true)
		// It tries every second, and then asks about everything.
		GinkgoWriter.Printf("the other pod made up for it within %v\n", ended(others, again, 5*time.Second))
		c.goesOn(staying)
	}, SpecTimeout(2*time.Minute))

	It("does the same with Valkey stopped, and needs no other call once it is back", func(ctx SpecContext) {
		c := checkedAt(ctx, "Kubernetes")
		atHere := c.bob
		atHere.b = c.bob.b.by(fx.doorTo(ctx, c.here).transport)
		mine := []*fate{fateOf("bob's stream", c.stream(ctx, atHere)), fateOf("bob's native watch", c.watch(ctx, atHere))}
		others := []*fate{fateOf("bob's stream at the other pod", c.stream(ctx, c.bob)), fateOf("bob's native watch at the other pod", c.watch(ctx, c.bob))}
		staying := c.stream(ctx, c.alice)
		fx.stopValkey(ctx)
		stillOpen(mine, 0, "before the call")
		c.revoke()
		called := time.Now()
		Expect(c.checkNow(ctx, bobK8sName)).To(Equal(said{Code: 503, ThisPod: "checking", OtherPods: "not told"}))
		ended(mine, called, soon)
		stillOpen(others, 3*time.Second, "though that pod was not told")
		fx.startValkey(ctx)
		ended(others, time.Now(), 10*time.Second)
		c.goesOn(staying)
	}, SpecTimeout(3*time.Minute))
})
