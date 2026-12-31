//go:build e2e

package e2e

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// kcpFixture is kcp as kcp.sh left it: three customers' workspaces, each a cluster to its
// users, and two krm-foyers in front of them. docs/kcp.md has the picture.
type kcpFixture struct {
	// acme and globex trust Dex, krm-foyer's issuer, and give the same person different
	// usernames. initech trusts another issuer only.
	acme, globex, initech *cluster
	// shard is every workspace at once, for finding a request wherever it went. It has an
	// audit log and nothing else.
	shard *cluster
	// root is the workspace the others are made in, for its administrator.
	root *cluster

	// siteTransport reaches the krm-foyer that serves acme alone (foyer-kcp-site-values.yaml),
	// and editorTransport the one that serves every workspace (foyer-kcp-values.yaml).
	siteTransport, editorTransport http.RoundTripper

	server, host, addr   string
	siteAddr, editorAddr string
	dir, node            string
	ca                   []byte
}

// loadKcp reads what kcp.sh wrote under e2eDir, or returns nil without it. node is the
// container of the cluster kcp runs in.
func loadKcp(e2eDir, node string) *kcpFixture {
	dir := filepath.Join(e2eDir, "kcp")
	if _, err := os.Stat(filepath.Join(dir, "env")); err != nil {
		return nil
	}
	env := readEnv(filepath.Join(dir, "env"), "")
	ca, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	Expect(err).NotTo(HaveOccurred())
	server, err := url.Parse(env["KCP_SERVER"])
	Expect(err).NotTo(HaveOccurred())
	k := &kcpFixture{
		server: env["KCP_SERVER"], host: server.Host, addr: env["KCP_ADDR"],
		siteAddr: env["FOYER_KCP_SITE_ADDR"], editorAddr: env["FOYER_KCP_ADDR"], dir: dir, ca: ca, node: node,
	}
	k.shard = k.cluster("", "")
	k.root = k.cluster("root", "root")
	k.acme = k.cluster("acme", env["KCP_WORKSPACE_acme"])
	k.globex = k.cluster("globex", env["KCP_WORKSPACE_globex"])
	k.initech = k.cluster("initech", env["KCP_WORKSPACE_initech"])
	return k
}

// cluster is the workspace file.kubeconfig is for, which kcp calls id in a URL.
func (k *kcpFixture) cluster(file, id string) *cluster {
	return &cluster{
		name: id, workspace: id, kubeconfig: filepath.Join(k.dir, file+".kubeconfig"),
		apiServer: k.server + "/clusters/" + id,
		// kcp writes its audit events to standard output (kcp/instance.yaml). Read from the
		// node, and not with kubectl logs, which has nothing from before the last rotation.
		readAuditLog: []string{"docker", "exec", k.node, "sh", "-c",
			"cat /var/log/pods/kcp_root-kcp-*/kcp/*.log /var/log/pods/kcp_root-kcp-*/kcp/*.log.*[0-9] 2>/dev/null | grep ' stdout '"},
	}
}

// workspaceOfType makes a workspace of its own for a spec that ends it.
func (k *kcpFixture) workspaceOfType(ctx context.Context, typ string) (c *cluster, remove func()) {
	GinkgoHelper()
	name := "e2e-" + randomID()
	k.root.kubectlApply(`{"apiVersion": "tenancy.kcp.io/v1alpha1", "kind": "Workspace", "metadata": {"name": "` + name + `"},
		"spec": {"type": {"name": "` + typ + `", "path": "root"}}}`)
	remove = func() { k.root.kubectl("delete", "workspace", name, "--ignore-not-found", "--wait=false") }
	DeferCleanup(remove)
	k.root.kubectl("wait", "--for=jsonpath={.status.phase}=Ready", "workspace/"+name, "--timeout=50s")
	id := k.root.kubectl("get", "workspace", name, "-o", "jsonpath={.spec.cluster}")
	config, err := os.ReadFile(filepath.Join(k.dir, "root.kubeconfig"))
	Expect(err).NotTo(HaveOccurred())
	file := filepath.Join(GinkgoT().TempDir(), name)
	c = k.cluster("", id)
	c.kubeconfig = file + ".kubeconfig"
	// Every one of them: a context left at root would do the spec's work there.
	here := strings.ReplaceAll(string(config), "/clusters/root\n", "/clusters/"+id+"\n")
	Expect(here).NotTo(ContainSubstring("/clusters/root"))
	Expect(os.WriteFile(c.kubeconfig, []byte(here), 0o600)).To(Succeed())
	return c, remove
}

// letIn grants username the verb access on the workspace itself. kcp asks for that before it
// looks at any role. The returned function takes it away again, as the end of the spec does.
func (c *cluster) letIn(username string) (shutOut func()) {
	GinkgoHelper()
	name := "e2e-" + randomID()
	c.kubectl("create", "clusterrolebinding", name, "--clusterrole=system:kcp:workspace:access", "--user="+username)
	shutOut = func() { c.kubectl("delete", "clusterrolebinding", name, "--ignore-not-found") }
	DeferCleanup(shutOut)
	return shutOut
}

// answers waits until c itself gives token's user code for path. kcp's authorizer and its
// logins follow the objects that configure them, a moment behind.
func (c *cluster) answers(ctx context.Context, token, path string, code int) {
	GinkgoHelper()
	var last answer
	Eventually(func() int {
		last = fx.directTo(ctx, c, token, http.MethodGet, path, nil, nil)
		return last.Code
	}).WithContext(ctx).WithTimeout(60*time.Second).WithPolling(250*time.Millisecond).
		Should(Equal(code), func() string { return c.name + " " + path + ": " + string(last.Body) })
}
