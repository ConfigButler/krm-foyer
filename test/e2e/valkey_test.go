//go:build e2e

package e2e

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/ConfigButler/krm-foyer/internal/sessionstore"
)

// The Valkey that the fixture's main krm-foyer records its sessions in (install-valkey.sh).
// The suite speaks to it inside its own pod, as no other pod can.

const (
	valkeyNamespace = "valkey"
	valkeyAddress   = "valkey.valkey.svc:6379"
	valkeyPrefix    = "krm-foyer"
	storeReachable  = "krm_foyer_session_store_reachable"
	storeWritable   = "krm_foyer_session_store_writable"
	logoutsWaiting  = "krm_foyer_logouts_waiting"
)

// valkeyPassword is the password of one of Valkey's users.
func (f *fixture) valkeyPassword(user string) string {
	GinkgoHelper()
	raw, err := base64.StdEncoding.DecodeString(f.kubectl("-n", valkeyNamespace, "get", "secret", "valkey-users",
		"-o", "jsonpath={.data."+user+"}"))
	Expect(err).NotTo(HaveOccurred())
	Expect(raw).NotTo(BeEmpty())
	return string(raw)
}

// valkeyAs runs one command as user, whose password is right, and returns what Valkey
// answers, errors included.
func (f *fixture) valkeyAs(user, password string, command ...string) string {
	GinkgoHelper()
	out, login, err := f.valkeyExec(user, password, command...)
	Expect(err).NotTo(HaveOccurred(), "%s: %s %s", command, out, login)
	Expect(login).To(BeEmpty(), "%s", command)
	return out
}

// valkeyExec is valkeyAs for a command that may fail. login is what valkey-cli says of a
// password that is refused; it then sends the command all the same. They are two streams, and
// come in any order.
func (f *fixture) valkeyExec(user, password string, command ...string) (answer, login string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// The password on stdin, as the API server writes a command's arguments in its audit log.
	cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--kubeconfig", filepath.Join(f.dir, "kubeconfig"),
		"-n", valkeyNamespace, "exec", "-i", "deployment/valkey", "-c", "valkey", "--", "sh", "-c",
		`read -r VALKEYCLI_AUTH; export VALKEYCLI_AUTH; exec valkey-cli --tls --cacert /tls/ca.crt --user "$0" "$@"`, user}, command...)...)
	cmd.Stdin = strings.NewReader(password + "\n")
	var out, says strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &says
	err = cmd.Run()
	return strings.TrimSpace(out.String()), strings.TrimSpace(says.String()), err
}

// valkey runs one command as Valkey's administrator, who can do all that somebody who took
// it over could.
func (f *fixture) valkey(command ...string) string {
	GinkgoHelper()
	return f.valkeyAs("admin", f.valkeyPassword("admin"), append([]string{"-e"}, command...)...) // -e: an error fails
}

// valkeyDump is every key in Valkey and all that it holds.
func (f *fixture) valkeyDump() string {
	GinkgoHelper()
	return f.valkey("EVAL", `local out = {}
for _, key in ipairs(redis.call('KEYS', '*')) do
  out[#out+1] = key
  local type = redis.call('TYPE', key).ok
  if type == 'string' then out[#out+1] = redis.call('GET', key)
  elseif type == 'zset' then for _, m in ipairs(redis.call('ZRANGE', key, 0, -1, 'WITHSCORES')) do out[#out+1] = m end
  else out[#out+1] = 'a ' .. type end
end
return out`, "0")
}

// person is someone as Valkey knows them: the start of the names of their keys.
type person string

// personOf is who is signed in to b.
func personOf(ctx context.Context, b *browser) person {
	GinkgoHelper()
	s := b.session(ctx)
	Expect(s.Subject).NotTo(BeEmpty())
	return person(valkeyPrefix + ":{" + string(sessionstore.PersonOf(s.Issuer, s.Subject)) + "}:")
}

func (p person) index() string               { return string(p) + "sessions" }
func (p person) record(handle string) string { return string(p) + "session:" + handle }

// handles are a person's sessions, as Valkey lists them.
func (p person) handles() []string {
	GinkgoHelper()
	return strings.Fields(fx.valkey("ZRANGE", p.index(), "0", "-1"))
}

// newHandle is that of the one session p has that is not among before.
func (p person) newHandle(before []string) string {
	GinkgoHelper()
	made := slices.DeleteFunc(p.handles(), func(h string) bool { return slices.Contains(before, h) })
	Expect(made).To(HaveLen(1), "sessions that one sign-in made")
	return made[0]
}

// stopValkey stops it, its data kept. It is started again after the spec, if that did not.
func (f *fixture) stopValkey(ctx context.Context) {
	GinkgoHelper()
	DeferCleanup(func(ctx SpecContext) { f.startValkey(ctx) }, NodeTimeout(3*time.Minute))
	f.kubectl("-n", valkeyNamespace, "scale", "deployment/valkey", "--replicas=0")
	eventually(ctx, func() string {
		return f.kubectl("-n", valkeyNamespace, "get", "pods", "-l", "app.kubernetes.io/name=valkey", "-o", "name")
	}).WithTimeout(time.Minute).Should(BeEmpty())
}

// startValkey starts it, and returns once it is ready.
func (f *fixture) startValkey(ctx context.Context) {
	GinkgoHelper()
	f.kubectl("-n", valkeyNamespace, "scale", "deployment/valkey", "--replicas=1")
	f.valkeyReady(ctx)
}

// valkeyReady returns once Valkey is ready, and each of the main krm-foyer's pods has found
// that out.
func (f *fixture) valkeyReady(ctx context.Context) {
	GinkgoHelper()
	f.kubectl("-n", valkeyNamespace, "rollout", "status", "deployment/valkey", "--timeout=55s")
	eventually(ctx, func() map[string]float64 { return f.metricEach("krm-foyer", storeReachable) }).
		WithTimeout(30 * time.Second).Should(HaveEach(1.0))
}

// trial starts a pod that is the main krm-foyer's in everything but what change does to its
// arguments and its volumes, until the spec ends. No Service sends it anything.
func (f *fixture) trial(name string, change func(args []string, volumes map[string]map[string]any) []string) string {
	GinkgoHelper()
	var deployment struct {
		Spec struct {
			Template struct {
				Spec map[string]any `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	Expect(json.Unmarshal([]byte(f.kubectl("-n", f.foyerNamespace, "get", "deployment", "krm-foyer", "-o", "json")), &deployment)).To(Succeed())
	spec := deployment.Spec.Template.Spec
	container := spec["containers"].([]any)[0].(map[string]any)
	var args []string
	for _, a := range container["args"].([]any) {
		args = append(args, a.(string))
	}
	volumes := map[string]map[string]any{}
	for _, v := range spec["volumes"].([]any) {
		v := v.(map[string]any)
		volumes[v["name"].(string)] = v
	}
	container["args"] = change(args, volumes)
	pod := "trial-" + name + "-" + randomID()
	manifest, err := json.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": pod, "namespace": f.foyerNamespace,
			// Valkey's NetworkPolicy goes by the name.
			"labels": map[string]string{"app.kubernetes.io/name": "krm-foyer", "app.kubernetes.io/instance": pod}},
		"spec": spec,
	})
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { f.kubectl("-n", f.foyerNamespace, "delete", "pod", pod, "--wait=false") })
	f.kubectlApply(string(manifest))
	f.kubectl("-n", f.foyerNamespace, "wait", "pod/"+pod, "--for=jsonpath={.status.phase}=Running", "--timeout=50s")
	return pod
}

// withFlag is args with the value of flag replaced, which must be among them.
func withFlag(args []string, flag, value string) []string {
	GinkgoHelper()
	args = slices.Clone(args)
	i := slices.IndexFunc(args, func(a string) bool { return strings.HasPrefix(a, "-"+flag+"=") })
	Expect(i).To(BeNumerically(">=", 0), "no -%s among %v", flag, args)
	args[i] = "-" + flag + "=" + value
	return args
}

// plainValkey starts a Valkey without TLS that takes any password of krm-foyer's user, until
// the spec ends, and returns its address.
func (f *fixture) plainValkey() string {
	GinkgoHelper()
	pod := "plain-valkey-" + randomID()
	image := f.kubectl("-n", valkeyNamespace, "get", "deployment", "valkey", "-o", "jsonpath={.spec.template.spec.containers[0].image}")
	DeferCleanup(func() { f.kubectl("-n", "fixture", "delete", "pod", pod, "--wait=false") })
	f.kubectlApply(fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata: {name: %s, namespace: fixture}
spec:
  automountServiceAccountToken: false
  containers:
  - name: valkey
    image: %s
    command: [sh, -c, "echo 'user krm-foyer on nopass ~* &* +@all' > /tmp/users.acl && exec valkey-server --save '' --aclfile /tmp/users.acl --dir /tmp"]
    readinessProbe: {exec: {command: [valkey-cli, ping]}, periodSeconds: 1}
    securityContext: {runAsNonRoot: true, runAsUser: 1000, allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
`, pod, image))
	f.kubectl("-n", "fixture", "wait", "pod/"+pod, "--for=condition=Ready", "--timeout=50s")
	return f.kubectl("-n", "fixture", "get", "pod", pod, "-o", "jsonpath={.status.podIP}") + ":6379"
}
