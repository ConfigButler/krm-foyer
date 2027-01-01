//go:build e2e

package e2e

import (
	"bufio"
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// apiServerWatches is how many watches of resource the API server is serving now,
// from its own metrics: what the API server holds, counted apart from krm-foyer.
func (f *fixture) apiServerWatches(resource string) float64 {
	GinkgoHelper()
	var n float64
	sc := bufio.NewScanner(strings.NewReader(f.kubectl("get", "--raw", "/metrics")))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "apiserver_longrunning_requests{") ||
			!strings.Contains(line, `resource="`+resource+`"`) || !strings.Contains(line, `verb="WATCH"`) {
			continue
		}
		v, err := strconv.ParseFloat(line[strings.LastIndex(line, " ")+1:], 64)
		Expect(err).NotTo(HaveOccurred(), line)
		n += v
	}
	return n
}

// inParallel runs work for 0..n-1, at most width at once, and waits for all.
func inParallel(n, width int, work func(i int)) {
	var wg sync.WaitGroup
	slots := make(chan struct{}, width)
	for i := range n {
		slots <- struct{}{}
		wg.Go(func() {
			defer GinkgoRecover()
			defer func() { <-slots }()
			work(i)
		})
	}
	wg.Wait()
}

// quantile returns the q-quantile of ds, which it sorts.
func quantile(ds []time.Duration, q float64) time.Duration {
	slices.Sort(ds)
	return ds[min(len(ds)-1, int(q*float64(len(ds))))]
}

// The rehearsal: as many signed-in identities as the fixture has rehearsal users (200),
// each with streamsEach live streams, 1800 in all. It checks what must hold at that scale:
// one change reaching every stream, and every stream ended, and its watch released, when
// its session ends. There are three of them:
//
//   - On one pod, near the 2000 streams a pod allows by default, so the cost of a stream
//     stands out of the noise of the garbage collector. It measures what the bounds of a pod
//     in docs/bounds.md otherwise only assume, and what one pod holds when the other is gone.
//   - Over two pods, wherever the NodePort sends each connection.
//   - Over two pods, of which one is then gone without warning (lost_pod_test.go).
//
// Each runs twice: with streams of a resource that is not shared (ConfigMaps), each a
// watch of its own user's, and with streams of one that is (notes), all reading one
// watch while the API server is asked about each user. The numbers are printed with
// the spec's report; docs/bounds.md records runs.
const (
	identities  = 200
	streamsEach = 9
)

// recheckInterval is krm-foyer's default, which the fixture runs with.
const recheckInterval = 30 * time.Second

// rehearsal is what differs between the two runs.
type rehearsal struct {
	shared bool
	// resource is the resource streamed, as the API server's metrics name it.
	resource, kind string
	stream         func(ns string) string
	create         func(ns string)
	change         func(ns string)
	changed        func(krmEvent) map[string]any
}

var rehearsals = map[string]rehearsal{
	"with a watch of each user's own": {
		resource: "configmaps", kind: "configmaps", stream: configMapStream,
		create: func(ns string) { createConfigMaps(ns, "shared") },
		change: func(ns string) {
			fx.kubectl("-n", ns, "patch", "configmap", "shared", "--type=merge", "-p", `{"data":{"text":"seen by everyone"}}`)
		},
		changed: func(e krmEvent) map[string]any { return e.Object.Data },
	},
	"with one shared watch": {
		shared: true, resource: "notes", kind: "notes.hello.krm-foyer.example", stream: noteStream,
		create: func(ns string) { createNotes(ns, "shared") },
		change: func(ns string) {
			fx.kubectl("-n", ns, "patch", "notes.hello.krm-foyer.example", "shared", "--type=merge",
				"-p", `{"spec":{"text":"seen by everyone"}}`)
		},
		changed: func(e krmEvent) map[string]any { return e.Object.Spec },
	},
}

var _ = Describe("The rehearsal", Label("foyer", "rehearsal"), func() {
	for name, r := range rehearsals {
		It("holds 9 live streams for each of 200 identities over two pods, and lets them all go, "+name, func(ctx SpecContext) {
			rehearseOverTwo(ctx, r, name)
		}, SpecTimeout(10*time.Minute))
		It("holds 9 live streams for each of 200 identities on one pod, and lets them all go, "+name, func(ctx SpecContext) {
			rehearse(ctx, r, name)
		}, SpecTimeout(10*time.Minute))
	}
})

// changeWithin is how soon one change must be in every stream.
const changeWithin = 10 * time.Second

// stage makes a namespace with one object, which the first n rehearsal users may read.
func (r rehearsal) stage(n int) (ns string) {
	GinkgoHelper()
	Expect(fx.rehearsalUsers).To(BeNumerically(">=", n))
	ns = fx.namespace()
	r.create(ns)
	fx.kubectl("-n", ns, "create", "role", "reader", "--verb=get,list,watch", "--resource="+r.kind)
	args := []string{"-n", ns, "create", "rolebinding", "readers", "--role=reader"}
	for i := range n {
		args = append(args, "--user=oidc:"+rehearsalUser(i))
	}
	fx.kubectl(args...)
	return ns
}

func rehearsalUser(i int) string { return fmt.Sprintf("rehearsal-%03d@example.com", i+1) }

// signInRehearsal signs the first n rehearsal users in, 20 at a time.
func signInRehearsal(ctx context.Context, n int, browser func() *browser) []user {
	GinkgoHelper()
	users := make([]user, n)
	inParallel(n, 20, func(i int) { users[i] = signInWith(ctx, browser(), rehearsalUser(i)) })
	return users
}

// oneChange changes the object, and returns how long each stream took to have it. Measured
// from just before kubectl starts, so each time includes kubectl's own; the spread from the
// first stream to the slowest is the cost of fanning out.
func (r rehearsal) oneChange(ns string, streams []*stream) []time.Duration {
	GinkgoHelper()
	arrivals := make([]time.Time, len(streams))
	var wg sync.WaitGroup
	for i := range streams {
		wg.Go(func() {
			defer GinkgoRecover()
			events := streams[i].until("modified")
			arrivals[i] = time.Now()
			Expect(r.changed(events[len(events)-1])).To(HaveKeyWithValue("text", "seen by everyone"))
		})
	}
	changed := time.Now()
	r.change(ns)
	wg.Wait()
	arrived := make([]time.Duration, len(streams))
	for i, at := range arrivals {
		arrived[i] = at.Sub(changed)
	}
	return arrived
}

// signOutRehearsal signs every user out, and returns how long each stream, of which every
// user has the same number in a row, took to be cut short. They leave at once, except that
// every second one leaves at some moment within spread.
func signOutRehearsal(ctx context.Context, users []user, streams []*stream, spread time.Duration) []time.Duration {
	GinkgoHelper()
	ended := make([]time.Duration, len(streams))
	each := len(streams) / len(users)
	inParallel(len(users), len(users), func(i int) {
		if spread > 0 && i%2 == 1 {
			time.Sleep(rand.N(spread))
		}
		out := users[i].b.do(ctx, "POST", "/auth/logout", nil, users[i].proof())
		Expect(out.Code).To(Equal(204), "%s", out.Body)
		loggedOut := time.Now()
		inParallel(each, each, func(j int) {
			at, err := streams[i*each+j].end(30 * time.Second)
			Expect(err).To(HaveOccurred(), "a stream ended cleanly; a stream cut short is aborted")
			ended[i*each+j] = at.Sub(loggedOut)
		})
	})
	return ended
}

func rehearse(ctx SpecContext, r rehearsal, name string) {
	asked, reused, took := selfChecksAsked, selfChecksReused, `krm_foyer_access_check_duration_seconds_sum{identity="user"}`
	if r.shared {
		asked, reused, took = checksAsked, checksReused, `krm_foyer_access_check_duration_seconds_sum{identity="shared"}`
	}
	n := identities
	total := n * streamsEach
	ns := r.stage(n)

	By("starting from a fresh krm-foyer, whose resident memory only grows while this runs")
	// Everything goes to one pod, however many there are, and is read from that pod.
	pods := fx.replaceFoyer(ctx, "rollout", "restart", "deployment/krm-foyer")
	one := fx.doorTo(ctx, pods[0].name)
	metric := func(series string) float64 { return fx.metricOn(one.pod, series) }
	inNode := fx.containerOf(one.pod)
	idleResident := metric("process_resident_memory_bytes")
	baseStreams := metric("krm_foyer_streams_open")
	baseUser, baseShared := metric(userWatches), metric(sharedWatches)
	baseAPIWatches := fx.apiServerWatches(r.resource)

	By(fmt.Sprintf("signing in %d identities through Dex's login form, 20 at a time", n))
	start := time.Now()
	users := signInRehearsal(ctx, n, one.browser)
	signInAll := time.Since(start)

	By(fmt.Sprintf("opening %d streams for each, all at once, until every snapshot is complete", streamsEach))
	baseGoroutines := metric("go_goroutines")
	signedInResident := metric("process_resident_memory_bytes")
	baseAsked, baseReused, baseSubjects := metric(asked), metric(reused), metric(subjectsResolved)
	streams := make([]*stream, total)
	start = time.Now()
	inParallel(total, total, func(i int) {
		streams[i] = users[i/streamsEach].open(ctx, r.stream(ns))
		Expect(streams[i].resp.StatusCode).To(Equal(200))
		streams[i].until("synced")
	})
	openAll := time.Since(start)
	askedOpening, reusedOpening := metric(asked)-baseAsked, metric(reused)-baseReused

	// Past an interval, the first streams are rightly asked about again.
	if !r.shared && openAll < recheckInterval {
		Expect(askedOpening+reusedOpening).To(BeZero(), "krm-foyer asked about streams the API server had just allowed")
	}

	goroutines := metric("go_goroutines")
	resident := metric("process_resident_memory_bytes")
	Expect(metric("krm_foyer_streams_open")).To(Equal(baseStreams + float64(total)))
	apiWatches := fx.apiServerWatches(r.resource)
	if r.shared {
		Expect(metric(sharedWatches)).To(Equal(baseShared+1), "one shared watch for every stream")
		Expect(metric(userWatches)).To(Equal(baseUser))
		Expect(metric(sharedSubscriptions)).To(Equal(float64(total)))
		Expect(apiWatches-baseAPIWatches).To(BeNumerically("<=", 1),
			"the API server serves more than one new watch of notes for streams of one scope")
		Expect(metric(subjectsResolved) - baseSubjects).To(Equal(float64(total)))
	} else {
		Expect(metric(userWatches)).To(Equal(baseUser + float64(total)))
		Expect(apiWatches-baseAPIWatches).To(BeNumerically(">=", float64(total)),
			"the API server serves fewer watches than there are streams")
	}

	By("one change, and how long until every stream has it")
	arrived := r.oneChange(ns, streams)
	first, p50, p99, slowest := quantile(arrived, 0), quantile(arrived, 0.5), quantile(arrived, 0.99), quantile(arrived, 1)
	Expect(slowest).To(BeNumerically("<", changeWithin), "a change took that long to reach every stream")

	// While streams stay open, each is asked about again every recheck interval (30
	// seconds): the steady load on the API server that ending lost access costs. A shared
	// decision is two SubjectAccessReviews, and a user's own is one SelfSubjectAccessReview
	// for someone who may list.
	reviews := 1.0
	if r.shared {
		reviews = 2
	}
	By("holding every stream open past a recheck interval, counting the API server's reviews")
	askedBefore, reusedBefore := metric(asked), metric(reused)
	busyBefore, tookBefore := metric("process_cpu_seconds_total"), metric(took)
	hold := recheckInterval + time.Second
	select {
	case <-time.After(hold):
	case <-ctx.Done():
		Fail("interrupted")
	}
	askedHold, reusedHold := metric(asked)-askedBefore, metric(reused)-reusedBefore
	Expect(askedHold).To(BeNumerically(">", 0), "no stream was authorized again in a recheck interval")
	Expect(metric("krm_foyer_streams_open")).To(Equal(baseStreams+float64(total)), "a stream ended while held")
	steady := fmt.Sprintf(`
  access checks, opening:         %.0f asked the API server (%.0f reviews each), %.0f reused
  access checks, held %v:        %.0f asked (%.1f reviews a second, %.1f ms a check), %.0f reused; krm-foyer used %.2f CPU`,
		askedOpening, reviews, reusedOpening, hold, askedHold, reviews*askedHold/hold.Seconds(),
		1000*(metric(took)-tookBefore)/askedHold, reusedHold, (metric("process_cpu_seconds_total")-busyBefore)/hold.Seconds())

	_, peak, limit := fx.memory(inNode)
	Expect(peak).To(BeNumerically("<", limit), "more memory than the pod may have")

	By("measuring the session cookies: the user's token, sealed, is the whole session")
	var cookieBytes []int
	for _, u := range users {
		cookieBytes = append(cookieBytes, len(sessionCookie)+1+len(u.b.cookie(sessionCookie)))
	}
	slices.Sort(cookieBytes)

	By("replacing krm-foyer with every stream open, and every identity reconnecting with the cookie it had")
	one = fx.doorTo(ctx, fx.replaceFoyer(ctx, "rollout", "restart", "deployment/krm-foyer")[0].name)
	for i := range users {
		users[i].b = users[i].b.by(one.transport)
	}
	replaced := time.Now()
	// Each ended when its pod stopped, by now: end fails the spec if one is open.
	inParallel(total, total, func(i int) { _, _ = streams[i].end(time.Minute) })
	// 200 at a time: browsers reconnect after a wait of their own, not all in one
	// burst at a pod that has just started listening.
	inParallel(total, 200, func(i int) {
		streams[i] = users[i/streamsEach].open(ctx, r.stream(ns))
		Expect(streams[i].resp.StatusCode).To(Equal(200), "a stream was refused after the restart")
		streams[i].until("synced")
	})
	reconnectAll := time.Since(replaced)
	Expect(metric("krm_foyer_streams_open")).To(Equal(float64(total)))

	By("every identity signing out: each stream ends within the session-check interval")
	ended := signOutRehearsal(ctx, users, streams, 0)
	endSlowest := quantile(ended, 1)
	Expect(endSlowest).To(BeNumerically("<", 12*time.Second))

	By("and nothing is left behind: streams, watches and goroutines back where they were")
	eventually(ctx, func() float64 { return metric("krm_foyer_streams_open") }).Should(Equal(baseStreams))
	eventually(ctx, func() float64 { return metric(userWatches) }).Should(Equal(baseUser))
	eventually(ctx, func() float64 { return metric(sharedWatches) }).Should(Equal(baseShared))
	eventually(ctx, func() float64 { return fx.apiServerWatches(r.resource) }).Should(BeNumerically("<=", baseAPIWatches))
	eventually(ctx, func() float64 { return metric("go_goroutines") }).Should(BeNumerically("<", baseGoroutines+50))

	report := fmt.Sprintf(`%s: %d identities, %d streams each, %d streams on one pod
  sign-in, 20 at a time:          %v
  opening every stream, at once:  %v until every snapshot was complete
  one change reaching all:        first %v, p50 %v, p99 %v, slowest %v (from kubectl's start)
  logout to stream ended:         slowest %v
  session cookie, name and value: %d to %d bytes
  reconnecting every stream:      %v after a restart, 200 at a time, with the cookies from before it, no new login
  per stream, while open:         %.1f goroutines, at most %.0f KiB resident
  resident memory:                %.0f MiB idle, %.0f MiB with %d sessions, %.0f MiB with every stream open
  the container, at most:         %.0f of %.0f MiB, its sockets included
  watches at the API server:      %.0f more while open%s`,
		name, n, streamsEach, total, signInAll.Round(time.Millisecond), openAll.Round(time.Millisecond),
		first.Round(time.Millisecond), p50.Round(time.Millisecond), p99.Round(time.Millisecond), slowest.Round(time.Millisecond),
		endSlowest.Round(time.Millisecond), cookieBytes[0], cookieBytes[len(cookieBytes)-1], reconnectAll.Round(time.Millisecond),
		(goroutines-baseGoroutines)/float64(total), (resident-signedInResident)/float64(total)/1024,
		idleResident/(1<<20), signedInResident/(1<<20), n, resident/(1<<20), peak/(1<<20), limit/(1<<20),
		apiWatches-baseAPIWatches, steady)
	AddReportEntry("rehearsal", report, ReportEntryVisibilityAlways)
}

// signedOutOverTwo signs every user out, and checks what a user sees of it, however the pods
// know: each stream is cut short in time, on whichever of the two pods it is. podOf is that
// pod, of each stream. It returns the slowest on each.
func signedOutOverTwo(ctx context.Context, users []user, streams []*stream, podOf []int) (slowest [2]time.Duration) {
	GinkgoHelper()
	// The streams were opened together, so they are checked together, every 5 seconds. Who
	// leaves at once hits one moment between two checks; the others, every moment.
	for i, took := range signOutRehearsal(ctx, users, streams, endsWithin/2) {
		slowest[podOf[i]] = max(slowest[podOf[i]], took)
	}
	Expect(slowest[:]).To(HaveEach(BeNumerically("<=", endsWithin)))
	return slowest
}

// rehearseOverTwo is the same over two pods, each connection to whichever the NodePort picks.
// What it must show, decided before the first run:
//
//   - Both pods hold streams, at least a quarter of them each, or it says nothing about two.
//   - One change is in every stream within changeWithin.
//   - Every stream is cut short within endsWithin of its logout, on whichever pod it is
//     (signedOutOverTwo).
//   - Nothing is left behind: streams, watches and goroutines of each pod go back to where
//     they were, and the watches at the API server.
//   - Neither pod reaches its memory limit, or restarts.
func rehearseOverTwo(ctx SpecContext, r rehearsal, name string) {
	asked, reused := selfChecksAsked, selfChecksReused
	if r.shared {
		asked, reused = checksAsked, checksReused
	}
	total := identities * streamsEach
	ns := r.stage(identities)

	By("starting from two fresh pods")
	pods := fx.replaceFoyer(ctx, "rollout", "restart", "deployment/krm-foyer")
	Expect(pods).To(HaveLen(2))
	// each reads a series from both, in the order of pods.
	each := func(series string) (v [2]float64) {
		GinkgoHelper()
		for i, p := range pods {
			v[i] = fx.metricOn(p.name, series)
		}
		return v
	}
	const resident = "process_resident_memory_bytes"
	inNode := [2]container{fx.containerOf(pods[0].name), fx.containerOf(pods[1].name)}
	idle := each(resident)
	baseUser, baseShared := each(userWatches), each(sharedWatches)
	baseAPIWatches := fx.apiServerWatches(r.resource)

	By(fmt.Sprintf("signing in %d identities, and opening %d streams for each, all at once", identities, streamsEach))
	users := signInRehearsal(ctx, identities, fx.browser)
	baseGoroutines, signedIn := each("go_goroutines"), each(resident)
	streams := make([]*stream, total)
	start := time.Now()
	inParallel(total, total, func(i int) {
		streams[i] = users[i/streamsEach].open(ctx, r.stream(ns))
		Expect(streams[i].resp.StatusCode).To(Equal(200))
		streams[i].until("synced")
	})
	openAll := time.Since(start)
	open, goroutines, memory := each("krm_foyer_streams_open"), each("go_goroutines"), each(resident)
	askedOpening, reusedOpening := each(asked), each(reused)
	Expect(open[0] + open[1]).To(Equal(float64(total)))
	Expect(open[:]).To(HaveEach(BeNumerically(">=", total/4)), "nearly all streams are on one pod")
	apiWatches := fx.apiServerWatches(r.resource)
	if r.shared {
		Expect(each(sharedWatches)).To(Equal([2]float64{baseShared[0] + 1, baseShared[1] + 1}), "one shared watch a pod")
		Expect(each(sharedSubscriptions)).To(Equal(open))
		Expect(apiWatches - baseAPIWatches).To(BeNumerically("<=", 2))
	} else {
		Expect(each(userWatches)).To(Equal([2]float64{baseUser[0] + open[0], baseUser[1] + open[1]}))
		Expect(apiWatches - baseAPIWatches).To(BeNumerically(">=", total))
		if openAll < recheckInterval {
			Expect([][2]float64{askedOpening, reusedOpening}).To(HaveEach(Equal([2]float64{})), "krm-foyer asked about streams the API server had just allowed")
		}
	}
	// Which pod has which stream, by the client's port, and that it agrees with the pods.
	by := fx.podIPs()
	podOf := make([]int, total)
	var counted [2]float64
	for i, s := range streams {
		ip := by[s.port]
		Expect(ip).To(Or(Equal(pods[0].ip), Equal(pods[1].ip)), "the pod of the stream from port %d", s.port)
		if ip == pods[1].ip {
			podOf[i] = 1
		}
		counted[podOf[i]]++
	}
	Expect(counted).To(Equal(open))

	By("one change, and how long until every stream has it")
	arrived := r.oneChange(ns, streams)
	first, p50, p99, slowest := quantile(arrived, 0), quantile(arrived, 0.5), quantile(arrived, 0.99), quantile(arrived, 1)
	Expect(slowest).To(BeNumerically("<", changeWithin))

	By("holding every stream open past a recheck interval")
	askedBefore, reusedBefore := each(asked), each(reused)
	select {
	case <-time.After(recheckInterval + time.Second):
	case <-ctx.Done():
		Fail("interrupted")
	}
	askedHold, reusedHold := each(asked), each(reused)
	for i := range pods {
		askedHold[i] -= askedBefore[i]
		reusedHold[i] -= reusedBefore[i]
		Expect(askedHold[i]).To(BeNumerically(">", 0), "%s authorized no stream again in a recheck interval", pods[i].name)
	}
	Expect(each("krm_foyer_streams_open")).To(Equal(open), "a stream ended while held")

	By("every identity signing out at either pod: each stream ends in time on both")
	endSlowest := signedOutOverTwo(ctx, users, streams, podOf)

	By("and nothing is left behind on either pod")
	eventually(ctx, func() [2]float64 { return each("krm_foyer_streams_open") }).Should(Equal([2]float64{}))
	eventually(ctx, func() [2]float64 { return each(userWatches) }).Should(Equal(baseUser))
	eventually(ctx, func() [2]float64 { return each(sharedWatches) }).Should(Equal(baseShared))
	eventually(ctx, func() float64 { return fx.apiServerWatches(r.resource) }).Should(BeNumerically("<=", baseAPIWatches))
	// What a logout itself may keep waiting is gone within a minute, too.
	for i, p := range pods {
		eventually(ctx, func() float64 { return fx.metricOn(p.name, "go_goroutines") }).WithTimeout(time.Minute).
			Should(BeNumerically("<", baseGoroutines[i]+50), p.name)
	}

	By("within the memory each may have, and with no restart")
	var peak [2]float64
	var limit float64
	for i := range pods {
		_, peak[i], limit = fx.memory(inNode[i])
		Expect(peak[i]).To(BeNumerically("<", limit), pods[i].name)
	}
	_, after := fx.podsOf("krm-foyer")
	for i, p := range after {
		Expect(p.restarts).To(BeZero(), "%s", p)
		Expect(p.uid).To(Equal(pods[i].uid))
	}

	const mib = 1 << 20
	AddReportEntry("rehearsal over two pods", fmt.Sprintf(`%s: %d identities, %d streams each, %d streams over two pods
  streams on each pod:            %.0f and %.0f
  opening every stream, at once:  %v until every snapshot was complete
  one change reaching all:        first %v, p50 %v, p99 %v, slowest %v (from kubectl's start)
  logout to stream ended:         slowest %v and %v
  resident memory of each pod:    %.0f and %.0f MiB idle, %.0f and %.0f with the sessions, %.0f and %.0f with every stream open
  each container, at most:        %.0f and %.0f of %.0f MiB, its sockets included
  goroutines per open stream:     %.1f and %.1f
  watches at the API server:      %.0f more while open
  access checks, opening:         %.0f and %.0f asked the API server, %.0f and %.0f reused
  access checks, held %v:        %.0f and %.0f asked, %.0f and %.0f reused`,
		name, identities, streamsEach, total, open[0], open[1], openAll.Round(time.Millisecond),
		first.Round(time.Millisecond), p50.Round(time.Millisecond), p99.Round(time.Millisecond), slowest.Round(time.Millisecond),
		endSlowest[0].Round(time.Millisecond), endSlowest[1].Round(time.Millisecond),
		idle[0]/mib, idle[1]/mib, signedIn[0]/mib, signedIn[1]/mib, memory[0]/mib, memory[1]/mib, peak[0]/mib, peak[1]/mib, limit/mib,
		(goroutines[0]-baseGoroutines[0])/open[0], (goroutines[1]-baseGoroutines[1])/open[1], apiWatches-baseAPIWatches,
		askedOpening[0], askedOpening[1], reusedOpening[0], reusedOpening[1],
		recheckInterval+time.Second, askedHold[0], askedHold[1], reusedHold[0], reusedHold[1]), ReportEntryVisibilityAlways)
}
