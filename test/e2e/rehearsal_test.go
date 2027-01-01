//go:build e2e

package e2e

import (
	"bufio"
	"fmt"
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
// each with streamsEach live streams, on one pod of krm-foyer: 1800 in all, near
// the 2000 a pod allows by default, so the cost of a stream stands out of the noise
// of the garbage collector. It measures what the bounds of a pod in docs/bounds.md
// otherwise only assume, and checks what must hold at that scale: one change reaching
// every stream, and every stream ended, and its watch released, when its session ends.
//
// It runs twice: with streams of a resource that is not shared (ConfigMaps), each a
// watch of its own user's, and with streams of one that is (notes), all reading one
// watch while the API server is asked about each user. The numbers are printed with
// the spec's report; docs/bounds.md records runs.
const streamsEach = 9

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
		It("holds 9 live streams for each of 200 identities on one pod, and lets them all go, "+name, func(ctx SpecContext) {
			rehearse(ctx, r, name)
		}, SpecTimeout(10*time.Minute))
	}
})

func rehearse(ctx SpecContext, r rehearsal, name string) {
	asked, reused, took := selfChecksAsked, selfChecksReused, `krm_foyer_access_check_duration_seconds_sum{identity="user"}`
	if r.shared {
		asked, reused, took = checksAsked, checksReused, `krm_foyer_access_check_duration_seconds_sum{identity="shared"}`
	}
	n := fx.rehearsalUsers
	total := n * streamsEach
	Expect(n).To(BeNumerically(">=", 200))
	ns := fx.namespace()
	r.create(ns)
	fx.kubectl("-n", ns, "create", "role", "reader", "--verb=get,list,watch", "--resource="+r.kind)
	args := []string{"-n", ns, "create", "rolebinding", "readers", "--role=reader"}
	for i := range n {
		args = append(args, fmt.Sprintf("--user=oidc:rehearsal-%03d@example.com", i+1))
	}
	fx.kubectl(args...)

	By("starting from a fresh krm-foyer, whose resident memory only grows while this runs")
	// Everything goes to one pod, however many there are, and is read from that pod.
	pods := fx.replaceFoyer(ctx, "rollout", "restart", "deployment/krm-foyer")
	one, others := fx.doorTo(ctx, pods[0].name), len(pods)-1
	metric := func(series string) float64 { return fx.metricOn(one.pod, series) }
	idleResident := metric("process_resident_memory_bytes")
	baseStreams := metric("krm_foyer_streams_open")
	baseUser, baseShared := metric(userWatches), metric(sharedWatches)
	baseAPIWatches := fx.apiServerWatches(r.resource)

	By(fmt.Sprintf("signing in %d identities through Dex's login form, 20 at a time", n))
	users := make([]user, n)
	start := time.Now()
	inParallel(n, 20, func(i int) { users[i] = signInWith(ctx, one.browser(), fmt.Sprintf("rehearsal-%03d@example.com", i+1)) })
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
	// Measured from just before kubectl starts, so each time includes kubectl's own;
	// the spread from the first stream to the slowest is the cost of fanning out.
	arrivals := make([]time.Time, total)
	var wg sync.WaitGroup
	for i := range total {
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
	arrived := make([]time.Duration, total)
	for i, at := range arrivals {
		arrived[i] = at.Sub(changed)
	}
	first, p50, p99, slowest := quantile(arrived, 0), quantile(arrived, 0.5), quantile(arrived, 0.99), quantile(arrived, 1)
	Expect(slowest).To(BeNumerically("<", 10*time.Second), "a change took that long to reach every stream")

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
	ended := make([]time.Duration, total)
	inParallel(n, n, func(i int) {
		out := users[i].b.do(ctx, "POST", "/auth/logout", nil, users[i].proof())
		Expect(out.Code).To(Equal(204), "%s", out.Body)
		loggedOut := time.Now()
		for j := i * streamsEach; j < (i+1)*streamsEach; j++ {
			at, err := streams[j].end(30 * time.Second)
			Expect(err).To(HaveOccurred(), "a stream ended cleanly; a stream cut short is aborted")
			ended[j] = at.Sub(loggedOut)
		}
	})
	endSlowest := quantile(ended, 1)
	Expect(endSlowest).To(BeNumerically("<", 12*time.Second))

	By("and nothing is left behind: streams, watches and goroutines back where they were")
	eventually(ctx, func() float64 { return metric("krm_foyer_streams_open") }).Should(Equal(baseStreams))
	eventually(ctx, func() float64 { return metric(userWatches) }).Should(Equal(baseUser))
	eventually(ctx, func() float64 { return metric(sharedWatches) }).Should(Equal(baseShared))
	eventually(ctx, func() float64 { return fx.apiServerWatches(r.resource) }).Should(BeNumerically("<=", baseAPIWatches))
	// With other pods, each logout is told again after 30 seconds, and one goroutine waits for
	// that. So first at most those are left, and nothing of the 1800 streams.
	waiting := 0
	if others > 0 {
		waiting = n
	}
	eventually(ctx, func() float64 { return metric("go_goroutines") }).Should(BeNumerically("<", baseGoroutines+50+float64(waiting)))
	notices := func() float64 {
		return metric(`krm_foyer_logout_notices_total{result="delivered"}`) + metric(`krm_foyer_logout_notices_total{result="failed"}`)
	}
	eventually(ctx, notices).WithTimeout(40*time.Second).Should(Equal(float64(2*n*others)), "each logout is told to each other pod twice")
	eventually(ctx, func() float64 { return metric("go_goroutines") }).Should(BeNumerically("<", baseGoroutines+50))
	Expect(metric(`krm_foyer_logout_notices_total{result="failed"}`)).To(BeZero(), "200 logouts at once are not too many to tell of")

	report := fmt.Sprintf(`%s: %d identities, %d streams each, %d streams on one pod
  sign-in, 20 at a time:          %v
  opening every stream, at once:  %v until every snapshot was complete
  one change reaching all:        first %v, p50 %v, p99 %v, slowest %v (from kubectl's start)
  logout to stream ended:         slowest %v
  session cookie, name and value: %d to %d bytes
  reconnecting every stream:      %v after a restart, 200 at a time, with the cookies from before it, no new login
  per stream, while open:         %.1f goroutines, at most %.0f KiB resident
  resident memory:                %.0f MiB idle, %.0f MiB with %d sessions, %.0f MiB with every stream open
  watches at the API server:      %.0f more while open%s`,
		name, n, streamsEach, total, signInAll.Round(time.Millisecond), openAll.Round(time.Millisecond),
		first.Round(time.Millisecond), p50.Round(time.Millisecond), p99.Round(time.Millisecond), slowest.Round(time.Millisecond),
		endSlowest.Round(time.Millisecond), cookieBytes[0], cookieBytes[len(cookieBytes)-1], reconnectAll.Round(time.Millisecond),
		(goroutines-baseGoroutines)/float64(total), (resident-signedInResident)/float64(total)/1024,
		idleResident/(1<<20), signedInResident/(1<<20), n, resident/(1<<20),
		apiWatches-baseAPIWatches, steady)
	AddReportEntry("rehearsal", report, ReportEntryVisibilityAlways)
}
