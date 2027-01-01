//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// A rolling upgrade of two pods while people use krm-foyer: through the NodePort, and
// through Envoy Gateway with docs/ingress.md's recipe. Each rollout is a rollout restart,
// which replaces every pod as an upgrade does.
//
// What every rollout must show, decided before the first measurement:
//
//   - No login fails, from /auth/login to the answer of /auth/session.
//   - No session is lost: nobody who signed in before or during the rollout gets a 401.
//   - No request is refused or left unanswered: each gets the answer it gets at any other
//     time, within answerWithin. Requests on new connections and on used ones are counted
//     apart, as are HTTP/1.1 and HTTP/2. So are answers that take 2 seconds, of which some are
//     always on their way when a pod is told to stop: they arrive whole.
//   - Every stream is live again within backWithin of the last old pod's end, and no attempt
//     to open one is refused or left unanswered.
//   - As many pods serve throughout as before it.
//
// One thing is counted apart, and is no failure by itself. A server may close a connection
// just as its client sends the next request on it: then nothing of an answer arrives, and
// browsers send the request once more on a new connection, whatever its method. So does
// this client, and says how often ("sent again"). If that is not answered either, it is a
// failure.
//
// An earlier attempt at this left 0 to 2 connections unanswered in about every other
// rollout. One clean rollout therefore proves little. The suite does one on each path, which
// notices a chart that replaces its pods in the wrong way. The measurement, task
// measure-rollouts, does measuredRollouts on each: a fault that shows in one rollout of ten
// then shows with a probability of 1 - 0.9^45, 99%. E2E_ROLLOUTS is another number, for a
// first look; the report says what that number is worth.
const (
	measuredRollouts = 45
	answerWithin     = 10 * time.Second

	rolloutUsers   = 40
	rolloutStreams = 100
)

// A rolloutPath is a way to krm-foyer.
type rolloutPath struct {
	name string
	addr func() string
}

var _ = Describe("krm-foyer's rollout", Label("foyer"), func() {
	for _, path := range []rolloutPath{
		{"the NodePort", func() string { return fx.foyerAddr }},
		{"Envoy Gateway", func() string { return fx.envoyAddr }},
	} {
		It("fails no login, session, request or stream, through "+path.name, func(ctx SpecContext) {
			rollUnderLoad(ctx, path, 1)
		}, SpecTimeout(5*time.Minute))

		It("fails none of them in many rollouts, through "+path.name, Label("rollouts"), func(ctx SpecContext) {
			n := measuredRollouts
			if fewer := os.Getenv("E2E_ROLLOUTS"); fewer != "" {
				var err error
				n, err = strconv.Atoi(fewer)
				Expect(err).NotTo(HaveOccurred(), "E2E_ROLLOUTS")
			}
			rollUnderLoad(ctx, path, n)
		}, SpecTimeout(2*time.Hour))
	}
})

// mishap is one request that did not go as it does at any other time.
type mishap struct {
	At time.Time
	// How it was sent: on which kind of connection, or as part of what.
	How, What string
	// Kind is what went wrong, and Why in the words of the error or the answer.
	Kind, Why string
	Took      time.Duration
	// Port is the client's, Marker the request's User-Agent.
	Port   int
	Marker string
	// Pod is where it went, if that could be told, and how that pod was at the time.
	Pod string
}

// load is what the people and pages of a rollout do, and what became of it.
type load struct {
	path rolloutPath
	// namespace has the ConfigMaps that the users may read.
	namespace string

	mu       sync.Mutex
	answered map[string]int
	failures []mishap
	// again are the requests that were sent a second time, and then answered.
	again []mishap
	// elsewhere are logins that failed at Dex or on the way there, which is not krm-foyer's.
	elsewhere []string
	signedIn  []user
}

func (l *load) fail(m mishap) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failures = append(l.failures, m)
}

// ask sends a request as u, over t, and wants the answer want. how is what it counts as.
func (l *load) ask(t http.RoundTripper, how string, u user, method, path string, body []byte, want int) answer {
	marker := "krm-foyer-e2e/" + randomID()
	for sentAgain := false; ; sentAgain = true {
		// Not the load's own context: a request that was sent is waited for.
		ctx, cancel := context.WithTimeout(context.Background(), answerWithin)
		ctx, on := withTrail(ctx)
		began := time.Now()
		req, err := http.NewRequestWithContext(ctx, method, fx.foyerURL+path, bytes.NewReader(body))
		if err != nil {
			panic(err)
		}
		req.Header.Set("User-Agent", marker)
		if method != http.MethodGet {
			req.Header.Set("Content-Type", "application/json")
			maps.Copy(req.Header, u.proof())
		}
		for _, c := range u.b.jar.Cookies(req.URL) {
			req.AddCookie(c)
		}
		var got answer
		resp, err := t.RoundTrip(req)
		if err == nil {
			got = answer{Code: resp.StatusCode, Header: resp.Header, Marker: marker}
			got.Body, err = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}
		cancel()
		port, reused, given := on.seen()
		m := mishap{At: began, How: how, What: method + " " + path, Took: time.Since(began), Port: port, Marker: marker}
		switch {
		case err != nil:
			m.Kind, m.Why = kindOf(err), err.Error()
		case got.Code != want:
			m.Kind, m.Why = fmt.Sprintf("answered %d", got.Code), fmt.Sprintf("%.300s", got.Body)
		}
		l.mu.Lock()
		switch {
		case m.Kind == "" && given > 1:
			m.Kind = "by Go's client"
			l.again = append(l.again, m)
			l.answered[how]++
		case m.Kind == "":
			l.answered[how]++
		case resp == nil && reused && !sentAgain && m.Kind != "no answer":
			l.again = append(l.again, m)
			l.mu.Unlock()
			continue
		default:
			l.failures = append(l.failures, m)
		}
		l.mu.Unlock()
		return got
	}
}

// signIn is one person signing in, over a connection of their own, or with a new one for each
// request to krm-foyer, which may then go to any pod.
func (l *load) signIn(name string, dex *http.Transport, connections func() *http.Transport) {
	const how = "a login"
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	b := fx.browserVia(dex)
	u := user{name: name, b: b}
	// ask keeps the cookies, as the browser would.
	ask := func(path string, want int) answer {
		t := connections()
		defer t.CloseIdleConnections()
		a := l.ask(t, how, u, http.MethodGet, path, nil, want)
		if at, err := url.Parse(fx.foyerURL); err == nil {
			b.jar.SetCookies(at, cookiesSet(a))
		}
		return a
	}
	start := ask("/auth/login?return_to=%2F", http.StatusFound)
	if start.Code != http.StatusFound {
		return
	}
	authorize, err := url.Parse(start.Header.Get("Location"))
	callback := ""
	if err == nil {
		callback, err = b.tryDex(ctx, authorize, name)
	}
	if err != nil {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.elsewhere = append(l.elsewhere, err.Error())
		return
	}
	if ask(strings.TrimPrefix(callback, fx.foyerURL), http.StatusSeeOther).Code != http.StatusSeeOther {
		return
	}
	var s sessionState
	a := ask("/auth/session", http.StatusOK)
	if a.Code != http.StatusOK {
		return
	}
	if err := a.decode(&s); err != nil || s.Email != name {
		l.fail(mishap{At: time.Now(), How: how, What: "/auth/session", Kind: "another answer", Why: string(a.Body)})
		return
	}
	u.csrf = s.CSRFToken
	l.mu.Lock()
	defer l.mu.Unlock()
	l.signedIn = append(l.signedIn, u)
}

// review is a write that changes nothing.
var review = []byte(`{"apiVersion":"authorization.k8s.io/v1","kind":"SelfSubjectAccessReview",` +
	`"spec":{"resourceAttributes":{"verb":"list","resource":"configmaps"}}}`)

// either sends a read, or every third time a write.
func (l *load) either(t http.RoundTripper, how string, u user, i int) {
	if i%3 == 2 {
		l.ask(t, how, u, http.MethodPost, "/k8s/apis/authorization.k8s.io/v1/selfsubjectaccessreviews", review, http.StatusCreated)
		return
	}
	l.ask(t, how, u, http.MethodGet, "/k8s/version", nil, http.StatusOK)
}

const (
	onNew     = "on a new connection"
	onUsed    = "on a used connection"
	onUsedTwo = "on a used connection, HTTP/2"
	takesLong = "an answer that takes 2 seconds"
)

// run has people at work until ctx ends, and returns once the last of their requests is done.
func (l *load) run(ctx context.Context, users []user) {
	pause := func(d time.Duration) bool {
		select {
		case <-time.After(d):
			return true
		case <-ctx.Done():
			return false
		}
	}
	var wg sync.WaitGroup
	// About 60 new connections a second, closed by the client, by the first half of the
	// users in turn.
	half := len(users) / 2
	for w := range 3 {
		wg.Go(func() {
			t := fx.trackedTransport(l.path.addr(), false)
			for i := w; pause(50 * time.Millisecond); i++ {
				l.either(t, onNew, users[i%half], i)
				t.CloseIdleConnections()
			}
		})
	}
	// The other half keep a connection each, over either version of HTTP. Some ask all the
	// time, and some only now and then, whose connection is idle when its pod stops.
	for i, u := range users[half:] {
		how, h2 := onUsed, i%2 == 1
		if h2 {
			how = onUsedTwo
		}
		wg.Go(func() {
			t := fx.trackedTransport(l.path.addr(), h2)
			defer t.CloseIdleConnections()
			for n := 0; ; n++ {
				wait := 100 * time.Millisecond
				if i%4 >= 2 {
					wait = rand.N(4 * time.Second)
				}
				if !pause(wait) {
					return
				}
				l.either(t, how, u, n)
			}
		})
	}
	for i := range 10 {
		wg.Go(func() {
			t := fx.trackedTransport(l.path.addr(), i%2 == 1)
			defer t.CloseIdleConnections()
			// Not all in step, so that some have just begun when a pod stops and some are nearly done.
			for pause(rand.N(200 * time.Millisecond)) {
				// A watch, which the API server ends by itself.
				l.ask(t, takesLong, users[i], http.MethodGet, "/k8s/api/v1/namespaces/"+l.namespace+"/configmaps?watch=1&timeoutSeconds=2", nil, http.StatusOK)
			}
		})
	}
	for w := range 2 {
		wg.Go(func() {
			dex := fx.transportTo(l.path.addr())
			defer dex.CloseIdleConnections()
			for i := w; pause(200 * time.Millisecond); i += 2 {
				mine := fx.trackedTransport(l.path.addr(), true)
				l.signIn(rehearsalUser(rolloutUsers+i%100), dex, func() *http.Transport {
					if w == 1 {
						return fx.trackedTransport(l.path.addr(), true)
					}
					return mine
				})
			}
		})
	}
	wg.Wait()
}

// rollout is one of them, as it went.
type rollout struct {
	Path     string
	N        int
	Began    time.Time
	Took     time.Duration
	Pods     []podChange
	Answered map[string]int
	Failures []mishap
	Again    []mishap
	// Elsewhere are logins that failed at Dex.
	Elsewhere []string
	Logins    int
	// Gaps are how long each stream was not live, each time it was not.
	Gaps []time.Duration
}

// relative is the mishap in a line, with its time from when the rollout began.
func (r rollout) relative(m mishap) string {
	return fmt.Sprintf("rollout %d, %+.2fs: %s, %s: %s after %v, port %d, to %s, %s: %s", r.N, m.At.Sub(r.Began).Seconds(),
		m.How, m.What, m.Kind, m.Took.Round(time.Millisecond), m.Port, m.Pod, m.Marker, m.Why)
}

func rollUnderLoad(ctx SpecContext, path rolloutPath, n int) {
	r := rehearsals["with a watch of each user's own"]
	ns := r.stage(rolloutUsers)
	wanted, _ := fx.podsOf("krm-foyer")
	Expect(wanted).To(Equal(2), "this is about two pods")
	// What specs before this one left behind is not this one's. Nothing is forgotten after
	// this until the measurement is done.
	fx.forgetGonePods()
	DeferCleanup(fx.forgetGonePods)
	watch, tracked := fx.watchPods("krm-foyer"), fx.trackConnections()

	By("having people signed in, with their streams open")
	direct := fx.trackedTransport(path.addr(), false)
	users := signInRehearsal(ctx, rolloutUsers, func() *browser { return fx.browserVia(direct) })
	streams := make([]*liveStream, rolloutStreams)
	for i := range streams {
		streams[i] = &liveStream{who: users[i%len(users)], target: r.stream(ns), via: direct}
	}
	keepOpen(ctx, time.Minute, streams)

	l := &load{path: path, namespace: ns, answered: map[string]int{}}
	working, stop := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.run(working, users)
	}()
	rest := sync.OnceFunc(func() {
		stop()
		<-done
	})
	DeferCleanup(rest)

	// podOf is which pod the request of a mishap went to: by the node's connection tracking,
	// or by Envoy's own log.
	podOf := func(m mishap) string {
		if path.addr() == fx.foyerAddr {
			return watch.name(tracked.podIP(m.Port, m.At.Add(m.Took)), m.At)
		}
		return envoySaid(m.Marker, func(ip string) string { return watch.name(ip, m.At) })
	}
	from := time.Now()
	seenOpenings := make([]int, len(streams))
	for i := range streams {
		opened, _ := streams[i].history()
		seenOpenings[i] = len(opened)
	}
	var all []rollout
	for i := range n {
		By(fmt.Sprintf("rollout %d of %d", i+1, n))
		// As far into the load's requests as it happens to be, with some before it.
		time.Sleep(2*time.Second + rand.N(time.Second))
		// A client counts its retries until a stream was live for 30 seconds, and gives up after
		// 8. Nobody upgrades every half minute, so each rollout finds clients that start at none.
		for waited := time.Now(); i > 0 && !settledDown(streams) && time.Since(waited) < healthyResets+10*time.Second; time.Sleep(100 * time.Millisecond) {
		}
		this := rollout{Path: path.name, N: i + 1, Began: time.Now()}
		fx.replacePods(ctx, "krm-foyer", "rollout", "restart", "deployment/krm-foyer")
		this.Took = time.Since(this.Began)
		if serving := watch.serving(this.Began); serving < wanted {
			l.fail(mishap{At: time.Now(), How: "the chart", Kind: "too few pods", Why: fmt.Sprintf("%d of %d served", serving, wanted)})
		}
		// Counted, as every failure is, so that one does not end the measurement.
		for waited := time.Now(); notLive(streams) != nil && time.Since(waited) < backWithin; time.Sleep(100 * time.Millisecond) {
		}
		if err := notLive(streams); err != nil {
			l.fail(mishap{At: time.Now(), How: "a stream", Kind: "not back", Why: err.Error()})
		}
		// Past the old pod's end, when an address that is gone would show.
		time.Sleep(answerWithin / 2)

		l.mu.Lock()
		newcomers := l.signedIn
		l.signedIn = nil
		l.mu.Unlock()
		// Everybody who signed in meanwhile, at whichever pod, is known to those there are now.
		t := fx.trackedTransport(path.addr(), false)
		for _, u := range newcomers {
			l.ask(t, "a session from the rollout", u, http.MethodGet, "/k8s/version", nil, http.StatusOK)
			t.CloseIdleConnections()
		}

		for j, s := range streams {
			opened, _ := s.history()
			for k := max(1, seenOpenings[j]); k < len(opened); k++ {
				o := opened[k]
				if !o.Synced.IsZero() {
					// From the end of the last one that was live.
					for b := k - 1; b >= 0; b-- {
						if !opened[b].Synced.IsZero() {
							this.Gaps = append(this.Gaps, o.Synced.Sub(opened[b].Ended))
							break
						}
					}
					continue
				}
				l.fail(mishap{At: o.Asked, How: "a stream", What: "opening it again", Kind: fmt.Sprintf("answered %d", o.Code), Why: o.Why, Took: o.Ended.Sub(o.Asked),
					Port: o.Port, Marker: o.Marker})
			}
			seenOpenings[j] = len(opened)
		}
		l.mu.Lock()
		this.Answered, this.Failures, this.Again, this.Elsewhere = l.answered, l.failures, l.again, l.elsewhere
		l.answered, l.failures, l.again, l.elsewhere = map[string]int{}, nil, nil, nil
		l.mu.Unlock()
		this.Logins = len(newcomers)
		this.Pods = watch.since(this.Began)
		for _, ms := range [][]mishap{this.Failures, this.Again} {
			for k := range ms {
				ms[k].Pod = podOf(ms[k])
			}
		}
		keepRaw("rollouts", this)
		all = append(all, this)
		GinkgoWriter.Printf("rollout %d through %s: %v, answered %v, %d logins, %d failures, %d sent again\n", this.N, path.name,
			this.Took.Round(time.Millisecond), this.Answered, this.Logins, len(this.Failures), len(this.Again))
	}
	rest()

	var failures, again, elsewhere, kinds []string
	answered := map[string]int{}
	var gaps, took []time.Duration
	logins, bad := 0, 0
	for _, r := range all {
		for how, n := range r.Answered {
			answered[how] += n
		}
		for _, m := range r.Failures {
			failures = append(failures, r.relative(m))
		}
		for _, m := range r.Again {
			again = append(again, r.relative(m))
		}
		if len(r.Failures) > 0 {
			bad++
		}
		elsewhere = append(elsewhere, r.Elsewhere...)
		gaps, took, logins = append(gaps, r.Gaps...), append(took, r.Took), logins+r.Logins
		// It was a rollout, and there was something for it to break.
		Expect(len(r.Gaps)).To(BeNumerically(">=", rolloutStreams), "rollout %d moved too few streams", r.N)
		for _, how := range []string{onNew, onUsed, onUsedTwo} {
			Expect(r.Answered[how]).To(BeNumerically(">=", 200), "rollout %d: too few requests to say anything", r.N)
		}
		Expect(r.Answered[takesLong]).To(BeNumerically(">=", 20), "rollout %d: too few long answers to say anything", r.N)
		Expect(r.Logins).To(BeNumerically(">=", 20), "rollout %d: too few logins to say anything", r.N)
	}
	for _, how := range slices.Sorted(maps.Keys(answered)) {
		kinds = append(kinds, fmt.Sprintf("  %-31s %d answered", how+":", answered[how]))
	}
	// All of them are in E2E_MEASUREMENTS; a chart that replaces its pods badly fails a thousand.
	few := func(lines []string) string {
		if len(lines) > 20 {
			lines = append(slices.Clone(lines[:20]), fmt.Sprintf("and %d more", len(lines)-20))
		}
		return strings.Join(lines, "\n")
	}
	shown := 1 - math.Pow(0.9, float64(n))
	AddReportEntry("rollouts", fmt.Sprintf(`%d rollouts through %s over %v, each %v to %v; %d with a failure. A fault in one of ten would have shown with a probability of %.0f%%
%s
  logins:                         %d, and all of them known afterwards
  streams:                        %d opened again, not live for p50 %v, p99 %v, at most %v
  failed:                         %d
%s
  sent again and answered:        %d
%s
  failed at Dex:                  %d %.300v`,
		n, path.name, time.Since(from).Round(time.Second), quantile(took, 0).Round(time.Second), quantile(took, 1).Round(time.Second), bad, 100*shown,
		strings.Join(kinds, "\n"), logins, len(gaps), quantile(gaps, 0.5).Round(time.Millisecond), quantile(gaps, 0.99).Round(time.Millisecond),
		quantile(gaps, 1).Round(time.Millisecond), len(failures), few(failures), len(again), few(again),
		len(elsewhere), elsewhere), ReportEntryVisibilityAlways)
	Expect(len(failures)).To(BeZero(), "in %d of %d rollouts:\n%s", bad, n, few(failures))
	Expect(len(elsewhere)).To(BeNumerically("<=", logins/20), "too many logins failed at Dex to say anything of krm-foyer: %v", elsewhere)
}

// settledDown is whether every stream was live for long enough to start counting its
// retries from nothing.
func settledDown(streams []*liveStream) bool {
	for _, s := range streams {
		if last := s.last(); last.Synced.IsZero() || !last.Ended.IsZero() || time.Since(last.Synced) < healthyResets {
			return false
		}
	}
	return true
}

// envoySaid is what Envoy's access log has of the request marked marker: which pod it was
// sent to, by name, and why it ended as it did.
func envoySaid(marker string, name func(ip string) string) string {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "kubectl", "--kubeconfig", filepath.Join(fx.dir, "kubeconfig"), "-n", "envoy-gateway-system", "logs",
		"-l", "gateway.envoyproxy.io/owning-gateway-name=public", "-c", "envoy", "--since=5m", "--tail=-1").Output()
	if err != nil || marker == "" {
		return "unknown"
	}
	for line := range strings.Lines(string(out)) {
		if !strings.Contains(line, marker) {
			continue
		}
		var said struct {
			Host    string `json:"upstream_host"`
			Flags   string `json:"response_flags"`
			Details string `json:"response_code_details"`
			Failure string `json:"upstream_transport_failure_reason"`
		}
		if json.Unmarshal([]byte(line), &said) != nil {
			continue
		}
		ip, _, _ := strings.Cut(said.Host, ":")
		return fmt.Sprintf("%s [%s %s %s]", name(ip), said.Flags, said.Details, said.Failure)
	}
	return "not in Envoy's log"
}
