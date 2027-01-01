//go:build e2e

package e2e

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The pods of a krm-foyer, by its release. A Service answers from one of them at random, so
// a spec that means all of them, or a certain one, asks here.

// foyerPod is one pod of a krm-foyer.
type foyerPod struct {
	name, uid string
	// ready is whether it may be sent requests, and stopping whether it was told to stop.
	ready, stopping bool
	restarts        int
	// mounts is where its container has something mounted.
	mounts []string
}

func (p foyerPod) String() string {
	return fmt.Sprintf("%s (ready %v, stopping %v, %d restarts)", p.name, p.ready, p.stopping, p.restarts)
}

// podsOf returns how many pods release asks for, and those it has: the ones that are
// starting or stopping too, in the order of their names.
func (f *fixture) podsOf(release string) (wanted int, pods []foyerPod) {
	GinkgoHelper()
	var list struct {
		Items []struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name              string `json:"name"`
				UID               string `json:"uid"`
				DeletionTimestamp string `json:"deletionTimestamp"`
			} `json:"metadata"`
			Spec struct {
				Replicas   int `json:"replicas"`
				Containers []struct {
					VolumeMounts []struct {
						MountPath string `json:"mountPath"`
					} `json:"volumeMounts"`
				} `json:"containers"`
			} `json:"spec"`
			Status struct {
				ContainerStatuses []struct {
					Ready        bool `json:"ready"`
					RestartCount int  `json:"restartCount"`
				} `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	out := f.kubectl("-n", f.foyerNamespace, "get", "deployments,pods", "-l", "app.kubernetes.io/instance="+release, "-o", "json")
	Expect(json.Unmarshal([]byte(out), &list)).To(Succeed())
	deployments := 0
	for _, item := range list.Items {
		if item.Kind == "Deployment" {
			deployments++
			wanted = item.Spec.Replicas
			continue
		}
		p := foyerPod{name: item.Metadata.Name, uid: item.Metadata.UID, stopping: item.Metadata.DeletionTimestamp != ""}
		for _, s := range item.Status.ContainerStatuses { // one container, or none yet
			p.ready, p.restarts = s.Ready, s.RestartCount
		}
		for _, c := range item.Spec.Containers {
			for _, m := range c.VolumeMounts {
				p.mounts = append(p.mounts, m.MountPath)
			}
		}
		pods = append(pods, p)
	}
	Expect(deployments).To(Equal(1), "deployments of %s", release)
	return wanted, pods
}

// settled waits until release has the pods it asks for and no other, each of them ready and
// none of them one of before, and returns them.
func (f *fixture) settled(ctx context.Context, release string, before ...foyerPod) []foyerPod {
	GinkgoHelper()
	var pods []foyerPod
	eventually(ctx, func() error {
		var wanted int
		wanted, pods = f.podsOf(release)
		left := slices.ContainsFunc(pods, func(p foyerPod) bool {
			return p.stopping || !p.ready || slices.ContainsFunc(before, func(b foyerPod) bool { return b.uid == p.uid })
		})
		if len(pods) != wanted || wanted == 0 || left {
			return fmt.Errorf("%s wants %d pods, and has %v; before: %v", release, wanted, pods, before)
		}
		return nil
	}).WithTimeout(2 * time.Minute).Should(Succeed())
	return pods
}

// replacePods replaces every pod of release by running kubectl with args in its namespace (a
// rollout restart, a forced delete), and returns the new ones once they are the only ones.
func (f *fixture) replacePods(ctx context.Context, release string, args ...string) []foyerPod {
	GinkgoHelper()
	_, before := f.podsOf(release)
	f.kubectl(append([]string{"-n", f.foyerNamespace}, args...)...)
	f.kubectl("-n", f.foyerNamespace, "rollout", "status", "deployment/"+release, "--timeout=120s")
	return f.settled(ctx, release, before...)
}

// door is a way to one certain pod.
type door struct {
	pod string
	// addr is where it is, for a connection, and transport the way there for a browser: to
	// krm-foyer's name, and to the issuer's as ever.
	addr      string
	transport *http.Transport
}

// browser reaches krm-foyer through the door.
func (d door) browser() *browser { return fx.browserVia(d.transport) }

// doorTo is doorAt, and returns once krm-foyer is ready there.
func (f *fixture) doorTo(ctx context.Context, pod string) door {
	GinkgoHelper()
	d := f.doorAt(pod)
	eventually(ctx, d.ready).Should(Succeed(), "no answer from %s at %s", pod, d.addr)
	return d
}

// doorAt makes a Service with a NodePort for the pod named pod alone, by a label put on that
// pod, whether it is ready or not. Both are gone after the spec.
func (f *fixture) doorAt(pod string) door {
	GinkgoHelper()
	id := randomID()
	label := "krm-foyer.test/door-" + id
	DeferCleanup(func() {
		f.kubectl("-n", f.foyerNamespace, "delete", "service", "door-"+id, "--ignore-not-found")
		// By the label, as the pod may be gone.
		f.kubectl("-n", f.foyerNamespace, "label", "pods", "-l", label, label+"-")
	})
	f.kubectl("-n", f.foyerNamespace, "label", "pod", pod, label+"=open")
	f.kubectlApply(fmt.Sprintf(`
apiVersion: v1
kind: Service
metadata: {name: door-%s, namespace: %s}
spec:
  type: NodePort
  publishNotReadyAddresses: true
  selector: {%s: open}
  ports: [{port: 443, targetPort: https}]
`, id, f.foyerNamespace, label))
	node, _, err := net.SplitHostPort(f.foyerAddr)
	Expect(err).NotTo(HaveOccurred())
	port := f.kubectl("-n", f.foyerNamespace, "get", "service", "door-"+id, "-o", "jsonpath={.spec.ports[0].nodePort}")
	d := door{pod: pod, addr: net.JoinHostPort(node, port)}
	d.transport = f.transportTo(d.addr)
	return d
}

// ready asks krm-foyer there whether it is, and returns what it says if it is not.
func (d door) ready() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fx.foyerURL+"/readyz", nil)
	if err != nil {
		return err
	}
	resp, err := d.transport.RoundTrip(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	said, err := io.ReadAll(resp.Body)
	if err == nil && resp.StatusCode != http.StatusOK {
		err = fmt.Errorf("/readyz answered %d: %s", resp.StatusCode, said)
	}
	return err
}

// doorsTo makes a door to every pod of release.
func (f *fixture) doorsTo(ctx context.Context, release string) []door {
	GinkgoHelper()
	var doors []door
	for _, p := range f.settled(ctx, release) {
		doors = append(doors, f.doorTo(ctx, p.name))
	}
	return doors
}

// metric reads one sample from the main krm-foyer's metrics, added up over its pods: see
// metricOf.
func (f *fixture) metric(series string) float64 { return f.metricOf("krm-foyer", series) }

// briefMetric reads one sample from the brief krm-foyer's metrics.
func (f *fixture) briefMetric(series string) float64 { return f.metricOf("krm-foyer-brief", series) }

// metricOf adds up one series over every pod of release: what the whole of it counted, or
// has open. Only a series that says that may be added up. Of any other, such as a limit, an
// expiry or a pod's memory, the sum means nothing: see metricAlike and metricOn.
func (f *fixture) metricOf(release, series string) float64 {
	GinkgoHelper()
	name, _, _ := strings.Cut(series, "{")
	Expect(strings.HasSuffix(name, "_total") || strings.HasSuffix(name, "_sum") || strings.HasSuffix(name, "_count") ||
		strings.HasPrefix(name, "krm_foyer_") && (strings.HasSuffix(name, "_open") || strings.HasSuffix(name, "_in_flight"))).
		To(BeTrue(), "%s does not add up over pods", series)
	var sum float64
	for _, v := range f.metricEach(release, series) {
		sum += v
	}
	return sum
}

// metricAlike reads a series that every pod of release must have the same value of, such as
// a configured limit, and fails when they differ.
func (f *fixture) metricAlike(release, series string) float64 {
	GinkgoHelper()
	each := f.metricEach(release, series)
	values := slices.Collect(maps.Values(each))
	Expect(values).To(HaveEach(values[0]), "%s differs between pods: %v", series, each)
	return values[0]
}

// metricEach reads one series from every pod of release, by the pod's name. It fails while
// pods come and go: what such a reading misses is not seen in it.
func (f *fixture) metricEach(release, series string) map[string]float64 {
	GinkgoHelper()
	wanted, pods := f.podsOf(release)
	Expect(pods).To(HaveLen(wanted), "%s is between pods", release)
	Expect(pods).NotTo(BeEmpty(), "%s has no pods", release)
	each := map[string]float64{}
	for _, p := range pods {
		each[p.name] = f.metricOn(p.name, series)
	}
	return each
}

// metricsOn is everything the metrics of the pod named pod say. It asks the pod itself,
// through the API server's pod proxy, as admin: a monitoring system scrapes each pod too.
func (f *fixture) metricsOn(pod string) string {
	GinkgoHelper()
	return f.kubectl("get", "--raw", "/api/v1/namespaces/"+f.foyerNamespace+"/pods/http:"+pod+":9090/proxy/metrics")
}

// metricOn reads one sample from the metrics of the pod named pod: series is the name with
// its labels as scraped, such as krm_foyer_interruptions_total{reason="BadRequest"}. A
// series not yet recorded is 0.
func (f *fixture) metricOn(pod, series string) float64 {
	GinkgoHelper()
	scanner := bufio.NewScanner(strings.NewReader(f.metricsOn(pod)))
	for scanner.Scan() {
		if value, ok := strings.CutPrefix(scanner.Text(), series+" "); ok {
			v, err := strconv.ParseFloat(value, 64)
			Expect(err).NotTo(HaveOccurred(), series)
			return v
		}
	}
	return 0
}

// probe runs command in a pod of its own, with labels, in ns, and returns what it printed,
// and an error when it failed. The pod is never ready, so that no Service which selects
// those labels sends it anything.
func (f *fixture) probe(ctx context.Context, ns, labels string, command ...string) (string, error) {
	GinkgoHelper()
	pod := "probe-" + randomID()
	overrides := bareOverrides(pod, command)
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "kubectl", "--kubeconfig", filepath.Join(f.dir, "kubeconfig"),
		"-n", ns, "run", pod, "--rm", "-i", "--quiet", "--restart=Never",
		"--image="+busyboxImage, "--labels="+labels, "--overrides="+overrides).CombinedOutput()
	return string(out), err
}

// oncePolicyKnows is a probe's script that tries connects until it works, for a pod that a
// NetworkPolicy lets in. k3s refuses a new pod's connections until its policy controller has
// heard of the pod, which takes a moment, and some seconds on a busy machine.
func oncePolicyKnows(connects string) string {
	return "for i in $(seq 20); do " + connects + " && exit 0; sleep 1; done; exit 1"
}

// standIn starts a pod that runs command and has the labels of release's own, until the spec
// ends, and returns its address. The release's headless Service lists it, as it does a pod
// that is not ready, and no other Service does.
func (f *fixture) standIn(ctx context.Context, release string, command ...string) string {
	GinkgoHelper()
	pod := "stand-in-" + randomID()
	DeferCleanup(func() { f.kubectl("-n", f.foyerNamespace, "delete", "pod", pod, "--grace-period=0", "--force") })
	f.kubectl("-n", f.foyerNamespace, "run", pod, "--restart=Never", "--image="+busyboxImage,
		"--labels=app.kubernetes.io/name=krm-foyer,app.kubernetes.io/instance="+release, "--overrides="+bareOverrides(pod, command))
	f.kubectl("-n", f.foyerNamespace, "wait", "pod/"+pod, "--for=jsonpath={.status.phase}=Running", "--timeout=60s")
	ip := f.kubectl("-n", f.foyerNamespace, "get", "pod", pod, "-o", "jsonpath={.status.podIP}")
	eventually(ctx, func() (string, error) {
		return f.probe(ctx, "fixture", "app=probe", "nslookup", "-type=a", release+"-pods."+f.foyerNamespace+".svc.cluster.local")
	}).Should(ContainSubstring(ip))
	return ip
}

// bareOverrides make kubectl run's pod one that runs command, may nothing, and is never ready.
func bareOverrides(pod string, command []string) string {
	GinkgoHelper()
	args, err := json.Marshal(command)
	Expect(err).NotTo(HaveOccurred())
	return `{"spec":{"automountServiceAccountToken":false,"containers":[{"name":"` + pod + `","image":"` + busyboxImage +
		`","args":` + string(args) + `,"readinessProbe":{"exec":{"command":["false"]}},` +
		`"securityContext":{"runAsNonRoot":true,"runAsUser":65534,"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]}}}]}}`
}

// busyboxImage is start-cluster.sh's busybox.
const busyboxImage = "busybox:1.38.0@sha256:850f8d5ddea5167d5818f023fbbf809d9dcffc9d3c844e597e26b27b401ab7d5"

// logsOf is everything the pods of a deployment have logged, the pods that are gone left out.
func (f *fixture) logsOf(namespace, deployment string, args ...string) string {
	GinkgoHelper()
	return f.kubectl(append([]string{"-n", namespace, "logs", "deployment/" + deployment, "--all-pods", "--tail=-1"}, args...)...)
}

// The suite's own means of looking at several pods, which its other specs rest on.
var _ = Describe("The suite's view of krm-foyer's pods", Label("foyer"), func() {
	It("reaches each pod through a door of its own, and adds up what they count", func(ctx SpecContext) {
		series := `krm_foyer_interruptions_total{reason="BadRequest"}`
		doors := fx.doorsTo(ctx, "krm-foyer")
		wanted, _ := fx.podsOf("krm-foyer")
		Expect(doors).To(HaveLen(wanted))
		alice := signInWith(ctx, doors[0].browser(), alice)
		all, each := fx.metric(series), fx.metricEach("krm-foyer", series)
		for i, d := range doors {
			// A different number of times at each pod, so that none can pass for another, and on
			// a new connection each time, as a door that leads elsewhere does so now and then.
			times := 8 + i
			for range times {
				d.transport.CloseIdleConnections()
				a := alice.b.by(d.transport).get(ctx, "/k8s/api/v1//namespaces")
				Expect(a.Code).To(Equal(http.StatusBadRequest), "%s", a.Body)
			}
			all += float64(times)
			each[d.pod] += float64(times)
		}
		Expect(fx.metricEach("krm-foyer", series)).To(Equal(each))
		Expect(fx.metric(series)).To(Equal(all))
	})
})
