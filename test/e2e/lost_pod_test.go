//go:build e2e

package e2e

import (
	"fmt"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// A pod that is gone without warning, with the rehearsal's 1800 streams over both.
//
// Its process is killed (SIGKILL, on the node), and its pod is deleted by force in the same
// moment. Deleting alone would send the process a SIGTERM first, and so some warning. Killing
// alone would have the kubelet start the container again in the same pod a second later, and
// that would take streams which, when a node is lost, the other pod has to hold. For the same
// reason the node takes no new pods meanwhile. What the fixture, on one node, cannot show is
// the silence of a lost node: here the node itself still refuses connections, or soon
// knows that the address is gone.
//
// What it must show, decided before the first run:
//
//   - Every stream that was on the lost pod is open again on the other, with its snapshot,
//     within backWithin, with the cookie it had. Its client does what krm-stream's does
//     (liveStream): it may meet a connection that fails, and must never be refused by
//     krm-foyer, with any status, nor have to sign in.
//   - Every stream on the other pod goes on: opened once, and never ended.
//   - The pod that is left has all 1800, at the default -max-streams, stays below its memory
//     limit and does not restart, and one change reaches all of them within changeWithin.
const backWithin = 30 * time.Second

var _ = Describe("A krm-foyer pod that is gone without warning", Label("foyer", "rehearsal"), func() {
	for name, r := range rehearsals {
		It("loses nobody's stream or session: the other pod has all 1800, "+name, func(ctx SpecContext) {
			loseAPod(ctx, r, name)
		}, SpecTimeout(8*time.Minute))
	}
})

func loseAPod(ctx SpecContext, r rehearsal, name string) {
	total := identities * streamsEach
	ns := r.stage(identities)
	By("opening every stream over two fresh pods")
	pods := fx.replaceFoyer(ctx, "rollout", "restart", "deployment/krm-foyer")
	Expect(pods).To(HaveLen(2))
	Expect(fx.metricAlike("krm-foyer", `krm_foyer_bound_limit{bound="streams"}`)).To(Equal(2000.0), "not the default -max-streams")
	users := signInRehearsal(ctx, identities, fx.browser)
	via := fx.trackedTransport(fx.foyerAddr, false)
	streams := make([]*liveStream, total)
	for i := range streams {
		streams[i] = &liveStream{who: users[i/streamsEach], target: r.stream(ns), via: via,
			text: func(e krmEvent) any { return r.changed(e)["text"] }}
	}
	keepOpen(ctx, time.Minute, streams)

	lost, left := pods[0], pods[1]
	byPort := fx.podIPs()
	var moved, stayed []*liveStream
	for _, s := range streams {
		opened, _ := s.history()
		Expect(opened).To(HaveLen(1), "a stream was opened twice before anything was lost")
		switch ip := byPort[opened[0].Port]; ip {
		case lost.ip:
			moved = append(moved, s)
		case left.ip:
			stayed = append(stayed, s)
		default:
			Fail(fmt.Sprintf("the stream from port %d is on %q, no pod of %v", opened[0].Port, ip, pods))
		}
	}
	Expect(len(moved)).To(BeNumerically(">=", total/4), "too few streams on the pod that is to go")
	Expect(fx.metricOn(lost.name, "krm_foyer_streams_open")).To(Equal(float64(len(moved))))
	Expect(fx.metricOn(left.name, "krm_foyer_streams_open")).To(Equal(float64(len(stayed))))
	remaining := fx.containerOf(left.name)
	before, _, limit := fx.memory(remaining)
	residentBefore := fx.metricOn(left.name, "process_resident_memory_bytes")

	By("killing one, which nothing replaces")
	victim := fx.containerOf(lost.name)
	node := fx.kubectl("get", "nodes", "-o", "jsonpath={.items[*].metadata.name}")
	DeferCleanup(func(ctx SpecContext) {
		fx.kubectl("uncordon", node)
		fx.settled(ctx, "krm-foyer", lost)
		fx.forgetGonePods()
	}, NodeTimeout(3*time.Minute))
	fx.kubectl("cordon", node)
	fx.onNode("kill", "-9", victim.pid)
	killed := time.Now()
	fx.kubectl("-n", fx.foyerNamespace, "delete", "pod", lost.name, "--grace-period=0", "--force")

	var used []float64
	for notLive(moved) != nil && time.Since(killed) < backWithin {
		now, _, _ := fx.memory(remaining)
		used = append(used, now)
	}
	Expect(notLive(streams)).To(Succeed(), "%v after the pod was gone", time.Since(killed))

	By("every stream that was there is open on the other, and no other noticed")
	byPort = fx.podIPs()
	back := make([]time.Duration, 0, len(moved))
	failed := map[string]int{}
	for _, s := range moved {
		opened, over := s.history()
		Expect(over).To(BeEmpty())
		now := opened[len(opened)-1]
		Expect(byPort[now.Port]).To(Equal(left.ip), "%+v", opened)
		back = append(back, now.Synced.Sub(killed))
		for _, o := range opened[1 : len(opened)-1] {
			Expect(o.Code).To(BeZero(), "krm-foyer refused a stream: %+v", o)
			failed[o.Why[:min(len(o.Why), 10)]]++
		}
	}
	for _, s := range stayed {
		opened, _ := s.history()
		Expect(opened).To(HaveLen(1), "a stream of the pod that is left ended: %+v", opened)
	}
	Expect(fx.metricOn(left.name, "krm_foyer_streams_open")).To(Equal(float64(total)))
	Expect(fx.metricOn(left.name, `krm_foyer_bound_reached_total{bound="streams"}`)).To(BeZero())

	By("one change, which reaches them all")
	changed := time.Now()
	r.change(ns)
	Eventually(func() int {
		return len(slices.DeleteFunc(slices.Clone(streams), func(s *liveStream) bool { return !s.heardAt("seen by everyone").IsZero() }))
	}).WithContext(ctx).WithTimeout(changeWithin).WithPolling(20*time.Millisecond).Should(BeZero(), "streams without the change")
	var heard []time.Duration
	for _, s := range streams {
		heard = append(heard, s.heardAt("seen by everyone").Sub(changed))
	}

	By("holding them past a recheck interval on the pod that is left, within the memory it may have")
	for held := time.Now(); time.Since(held) < recheckInterval+time.Second && ctx.Err() == nil; time.Sleep(200 * time.Millisecond) {
		now, _, _ := fx.memory(remaining)
		used = append(used, now)
	}
	Expect(notLive(streams)).To(Succeed())
	_, peak, _ := fx.memory(remaining)
	Expect(peak).To(BeNumerically("<", limit))
	_, now := fx.podsOf("krm-foyer")
	i := slices.IndexFunc(now, func(p foyerPod) bool { return p.uid == left.uid })
	Expect(i).To(BeNumerically(">=", 0))
	Expect(now[i].restarts).To(BeZero())
	Expect(now[i].ready).To(BeTrue())

	const mib = 1 << 20
	AddReportEntry("a lost pod", fmt.Sprintf(`%s: %d streams over two pods, %d of them on the one that was killed
  back on the other:              p50 %v, p99 %v, the last after %v
  attempts that failed meanwhile: %v
  one change after that:          in all of them after %v
  the container that is left:     %.0f MiB before, %.0f MiB at most in %d samples, and %.0f at most in its life, of %.0f
  its resident memory:            %.0f MiB before, %.0f after`,
		name, total, len(moved), quantile(back, 0.5).Round(time.Millisecond), quantile(back, 0.99).Round(time.Millisecond),
		quantile(back, 1).Round(time.Millisecond), failed, quantile(heard, 1).Round(time.Millisecond),
		before/mib, slices.Max(used)/mib, len(used), peak/mib, limit/mib,
		residentBefore/mib, fx.metricOn(left.name, "process_resident_memory_bytes")/mib), ReportEntryVisibilityAlways)
	keepRaw("lost-pod", map[string]any{"name": name, "at": killed, "back": back, "failed": failed, "memory": used, "peak": peak, "stayed": len(stayed)})
}
