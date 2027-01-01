//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// fixture is what start-cluster.sh left behind: where the API server and Dex are, and
// how to trust them. Nothing in it belongs to krm-foyer; it is the ground truth that
// krm-foyer's answers are compared against.
type fixture struct {
	// The API server krm-foyer is in front of, except where a spec says otherwise.
	*cluster
	// other is a second API server, which gives the same tokens other usernames
	// (other-api.sh). krm-foyer-clusters serves both.
	other *cluster
	// kcp is kcp and its workspaces (kcp_test.go), or nil when kcp.sh has not run.
	kcp *kcpFixture

	dir             string
	dexIssuer       string
	serverContainer string
	// testIssuer is trusted by the API server under the same rules as Dex, and the suite
	// holds its signing key, so it can mint tokens with claims Dex never issues.
	testIssuer string
	signingKey *rsa.PrivateKey
	// client trusts the cluster CA and the fixture CA, and reaches Dex and krm-foyer
	// by their names without the test runner needing DNS entries for them.
	client *http.Client

	// foyerURL is krm-foyer's public URL, deployed by deploy-foyer.sh, and
	// foyerAccount the service account it runs as: cluster-admin, as bait. foyerAddr
	// is the node's address and NodePort the suite reaches it on.
	foyerURL, foyerAddr, foyerNamespace, foyerAccount string
	// sharedAccount is the identity shared watches are opened with: narrow, and not
	// the bait.
	sharedAccount string
	// sharedNamespace is the one namespace RoleBindings are shared in, and the only
	// one the shared identity may read them in.
	sharedNamespace string
	// briefTransport reaches the brief krm-foyer, whose sessions end within a minute,
	// instead of the main one.
	briefTransport http.RoundTripper
	// traefikTransport reaches krm-foyer's name through Traefik (traefik-door.sh):
	// krm-foyer's routes and the application's, on one origin. traefikAddr is where.
	traefikTransport http.RoundTripper
	traefikAddr      string
	// nginxTransport reaches krm-foyer's name through docs/auth-check.md's nginx recipe
	// (nginx-door.conf), in front of the main krm-foyer.
	nginxTransport http.RoundTripper
	// envoyTransport reaches krm-foyer's name through docs/ingress.md's Gateway API recipe on
	// Envoy Gateway (envoy-door.sh), in front of the main krm-foyer.
	envoyTransport http.RoundTripper
	// guideTransport reaches the krm-foyer that docs/gateway-api.md leads to
	// (gateway-guide.sh), a release of its own, under the same name.
	guideTransport http.RoundTripper
	// pathTransport reaches the krm-foyer whose API server is at a path
	// (foyer-path-values.yaml), instead of the main one.
	pathTransport http.RoundTripper
	// clustersTransport reaches the krm-foyer that serves both API servers
	// (foyer-clusters-values.yaml), and clustersNginxTransport the same one through
	// docs/auth-check.md's nginx recipe for several clusters.
	clustersTransport, clustersNginxTransport http.RoundTripper
	// rehearsalUsers is how many rehearsal users Dex has: rehearsal-001@example.com
	// and on, with alice's password (start-cluster.sh).
	rehearsalUsers int

	// seen is every response krm-foyer sent the suite, and tokens every token the
	// suite obtained, for the token scan.
	seenMu sync.Mutex
	seen   []seenResponse
	tokens []string
}

// remember records a token for the token scan.
func (f *fixture) remember(tokens ...string) {
	f.seenMu.Lock()
	defer f.seenMu.Unlock()
	for _, t := range tokens {
		if t != "" {
			f.tokens = append(f.tokens, t)
		}
	}
}

const (
	password    = "password"
	foyerClient = "krm-foyer"
	// The operator's command line: a client whose tokens the API server maps to
	// kubectl:<email>, not oidc:<email> (authentication-config.yaml).
	cliClient   = "kubectl"
	cliSecret   = "kubectl-e2e-secret"
	foyerSecret = "krm-foyer-e2e-secret"
	otherClient = "other-app"
	otherSecret = "other-app-e2e-secret"
	alice       = "alice@example.com"
	bob         = "bob@example.com"
	// longToken's ID token is about as large as a session cookie can hold (start-cluster.sh).
	longToken    = "long-token@example.com"
	aliceK8sName = "oidc:alice@example.com"
	bobK8sName   = "oidc:bob@example.com"
	// Who the second API server says alice is.
	aliceOtherName = "other:alice@example.com"
)

// cluster is one API server of the fixture, as its administrator and as its witness.
type cluster struct {
	// name is what krm-foyer-clusters calls it.
	name string
	// kubeconfig is its administrator's, for the suite's own setup.
	kubeconfig string
	// apiServer is its URL, for asking it directly.
	apiServer string
	// readAuditLog prints its audit log.
	readAuditLog []string
	// workspace is the kcp workspace this is, whose events alone are its own: kcp writes
	// one log for all of them. Empty for a cluster with a log to itself.
	workspace string
}

func loadFixture() *fixture {
	dir := os.Getenv("E2E_DIR")
	if dir == "" {
		dir = filepath.Join("..", "..", ".e2e")
	}
	env := readEnv(filepath.Join(dir, "env"), "no e2e fixture found; run `task e2e-up` (or `task test-e2e`)")
	for k, v := range readEnv(filepath.Join(dir, "foyer-env"), "krm-foyer is not deployed; run `task e2e-deploy` (or `task test-e2e`)") {
		env[k] = v
	}

	roots := x509.NewCertPool()
	fixtureCA, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
	Expect(err).NotTo(HaveOccurred())
	Expect(roots.AppendCertsFromPEM(fixtureCA)).To(BeTrue())
	e2e := &cluster{
		name: "e2e", kubeconfig: filepath.Join(dir, "kubeconfig"), apiServer: env["API_SERVER"],
		readAuditLog: []string{"docker", "exec", env["SERVER_CONTAINER"], "cat", "/etc/krm-foyer-e2e/audit.log"},
	}
	other := &cluster{
		name: "other", kubeconfig: filepath.Join(dir, "other-kubeconfig"),
		readAuditLog: []string{"kubectl", "--kubeconfig", e2e.kubeconfig, "-n", "fixture", "exec", "deployment/other-api", "--",
			"cat", "/var/lib/rancher/k3s/audit.log"},
	}
	Expect(other.kubeconfig).To(BeARegularFile(), "an older deployment? run task e2e-deploy")
	other.apiServer = other.kubectl("config", "view", "-o", "jsonpath={.clusters[0].cluster.server}")
	for _, c := range []*cluster{e2e, other} {
		clusterPEM, err := base64.StdEncoding.DecodeString(c.kubectl("config", "view", "--raw", "-o",
			"jsonpath={.clusters[0].cluster.certificate-authority-data}"))
		Expect(err).NotTo(HaveOccurred())
		Expect(roots.AppendCertsFromPEM(clusterPEM)).To(BeTrue())
	}

	keyPEM, err := os.ReadFile(filepath.Join(dir, "issuer-signing.key"))
	Expect(err).NotTo(HaveOccurred())
	block, _ := pem.Decode(keyPEM)
	Expect(block).NotTo(BeNil())
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	Expect(err).NotTo(HaveOccurred())
	Expect(key).To(BeAssignableToTypeOf(&rsa.PrivateKey{}))

	issuer, err := url.Parse(env["DEX_ISSUER"])
	Expect(err).NotTo(HaveOccurred())
	rehearsalUsers, err := strconv.Atoi(env["REHEARSAL_USERS"])
	Expect(err).NotTo(HaveOccurred(), "REHEARSAL_USERS in the fixture's env (an older fixture? run task e2e-up)")
	// Every string contains the empty one: a missing account would pass assertions
	// that it never appears.
	Expect(env["FOYER_SHARED_ACCOUNT"]).NotTo(BeEmpty(), "FOYER_SHARED_ACCOUNT in foyer-env (an older deployment? run task e2e-deploy)")
	Expect(env["FOYER_NGINX_ADDR"]).NotTo(BeEmpty(), "FOYER_NGINX_ADDR in foyer-env (an older deployment? run task e2e-deploy)")
	Expect(env["FOYER_PATH_ADDR"]).NotTo(BeEmpty(), "FOYER_PATH_ADDR in foyer-env (an older deployment? run task e2e-deploy)")
	Expect(env["FOYER_CLUSTERS_ADDR"]).NotTo(BeEmpty(), "FOYER_CLUSTERS_ADDR in foyer-env (an older deployment? run task e2e-deploy)")
	Expect(env["FOYER_CLUSTERS_NGINX_ADDR"]).NotTo(BeEmpty(), "FOYER_CLUSTERS_NGINX_ADDR in foyer-env (an older deployment? run task e2e-deploy)")
	Expect(env["FOYER_ENVOY_ADDR"]).NotTo(BeEmpty(), "FOYER_ENVOY_ADDR in foyer-env (an older deployment? run task e2e-deploy)")
	Expect(env["FOYER_TRAEFIK_ADDR"]).NotTo(BeEmpty(), "FOYER_TRAEFIK_ADDR in foyer-env (an older deployment? run task e2e-deploy)")
	kcp := loadKcp(dir, env["SERVER_CONTAINER"])
	if kcp != nil {
		Expect(roots.AppendCertsFromPEM(kcp.ca)).To(BeTrue())
	}
	foyer, err := url.Parse(env["FOYER_URL"])

	Expect(err).NotTo(HaveOccurred())
	// The names the suite reaches without DNS: Dex through the port-forward on this
	// container's loopback (port-forward.sh), as a browser does, and krm-foyer directly
	// through its NodePort on the node: the foyer specs test krm-foyer, not the front door.
	// The brief instance (foyer-brief-values.yaml) answers under the same name, on another
	// NodePort.
	transportTo := func(foyerAddr string) *http.Transport {
		addrs := map[string]string{
			issuer.Host: net.JoinHostPort("127.0.0.1", issuer.Port()),
			foyer.Host:  foyerAddr,
		}
		if kcp != nil {
			addrs[kcp.host] = kcp.addr
		}
		dialer := &net.Dialer{Timeout: 5 * time.Second}
		return &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if mapped, ok := addrs[addr]; ok {
					addr = mapped
				}
				return dialer.DialContext(ctx, network, addr)
			},
		}
	}
	transport := transportTo(env["FOYER_ADDR"])
	if kcp != nil {
		kcp.siteTransport, kcp.editorTransport = transportTo(kcp.siteAddr), transportTo(kcp.editorAddr)
	}

	return &fixture{
		cluster:                e2e,
		other:                  other,
		kcp:                    kcp,
		dir:                    dir,
		dexIssuer:              env["DEX_ISSUER"],
		serverContainer:        env["SERVER_CONTAINER"],
		testIssuer:             env["TEST_ISSUER"],
		signingKey:             key.(*rsa.PrivateKey),
		foyerURL:               env["FOYER_URL"],
		foyerAddr:              env["FOYER_ADDR"],
		foyerNamespace:         env["FOYER_NAMESPACE"],
		foyerAccount:           env["FOYER_SERVICE_ACCOUNT"],
		sharedAccount:          env["FOYER_SHARED_ACCOUNT"],
		sharedNamespace:        env["FOYER_SHARED_NAMESPACE"],
		briefTransport:         transportTo(env["FOYER_BRIEF_ADDR"]),
		traefikTransport:       transportTo(env["FOYER_TRAEFIK_ADDR"]),
		traefikAddr:            env["FOYER_TRAEFIK_ADDR"],
		nginxTransport:         transportTo(env["FOYER_NGINX_ADDR"]),
		envoyTransport:         transportTo(env["FOYER_ENVOY_ADDR"]),
		guideTransport:         transportTo(env["FOYER_GUIDE_ADDR"]),
		pathTransport:          transportTo(env["FOYER_PATH_ADDR"]),
		clustersTransport:      transportTo(env["FOYER_CLUSTERS_ADDR"]),
		clustersNginxTransport: transportTo(env["FOYER_CLUSTERS_NGINX_ADDR"]),
		rehearsalUsers:         rehearsalUsers,
		client: &http.Client{
			Transport: transport,
			Timeout:   30 * time.Second,
			// A test inspects redirects itself; following them hides what was answered.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func readEnv(file, missing string) map[string]string {
	raw, err := os.ReadFile(file)
	Expect(err).NotTo(HaveOccurred(), missing)
	env := map[string]string{}
	for line := range strings.Lines(string(raw)) {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			env[k] = v
		}
	}
	return env
}

// login returns a Dex ID token for user, issued to clientID. It uses the password
// grant so the suite can hold a user's own credential and ask the API server directly.
func (f *fixture) login(ctx context.Context, user, clientID, secret string) string {
	return f.loginScopes(ctx, user, clientID, secret, "openid email profile")
}

// loginScopes is login, asking Dex for scope.
func (f *fixture) loginScopes(ctx context.Context, user, clientID, secret, scope string) string {
	form := url.Values{
		"grant_type": {"password"},
		"username":   {user},
		"password":   {password},
		"scope":      {scope},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.dexIssuer+"/token", strings.NewReader(form.Encode()))
	Expect(err).NotTo(HaveOccurred())
	req.SetBasicAuth(clientID, secret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := f.client.Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	Expect(resp.StatusCode).To(Equal(http.StatusOK), "Dex token endpoint: %s", body)
	var tok struct {
		IDToken      string `json:"id_token"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	Expect(json.Unmarshal(body, &tok)).To(Succeed())
	Expect(tok.IDToken).NotTo(BeEmpty())
	f.remember(tok.IDToken, tok.AccessToken, tok.RefreshToken)
	return tok.IDToken
}

// mint returns a token from the test issuer for the krm-foyer audience, valid for five
// minutes, carrying claims on top of iss, aud, sub, iat and exp.
func (f *fixture) mint(claims map[string]any) string {
	now := time.Now()
	payload := map[string]any{
		"iss": f.testIssuer,
		"aud": foyerClient,
		"sub": "minted-" + randomID(),
		"iat": now.Unix(),
		"exp": now.Add(5 * time.Minute).Unix(),
	}
	for k, v := range claims {
		payload[k] = v
	}
	signed := b64JSON(map[string]string{"alg": "RS256", "typ": "JWT", "kid": "e2e"}) + "." + b64JSON(payload)
	digest := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, f.signingKey, crypto.SHA256, digest[:])
	Expect(err).NotTo(HaveOccurred())
	token := signed + "." + base64.RawURLEncoding.EncodeToString(sig)
	f.remember(token)
	return token
}

func b64JSON(v any) string {
	b, err := json.Marshal(v)
	Expect(err).NotTo(HaveOccurred())
	return base64.RawURLEncoding.EncodeToString(b)
}

// selfSubjectReview asks the API server who it takes token for. The answer is 201 with
// the username, or the refusal's status code with no username.
func (f *fixture) selfSubjectReview(ctx context.Context, token string) (int, string) {
	code, name, _ := f.selfSubjectReviewGroups(ctx, token)
	return code, name
}

// selfSubjectReviewGroups is selfSubjectReview with the groups the API server mapped.
func (f *fixture) selfSubjectReviewGroups(ctx context.Context, token string) (int, string, []string) {
	a := f.direct(ctx, token, http.MethodPost, "/apis/authentication.k8s.io/v1/selfsubjectreviews",
		[]byte(`{"apiVersion":"authentication.k8s.io/v1","kind":"SelfSubjectReview"}`))
	var review struct {
		Status struct {
			UserInfo struct {
				Username string   `json:"username"`
				Groups   []string `json:"groups"`
			} `json:"userInfo"`
		} `json:"status"`
	}
	_ = json.Unmarshal(a.Body, &review)
	return a.Code, review.Status.UserInfo.Username, review.Status.UserInfo.Groups
}

// answer is one HTTP response, reduced to what the suite compares.
type answer struct {
	Code   int
	Header http.Header
	Body   []byte
	// Marker is the User-Agent the request carried, which finds it in the audit log.
	Marker string
}

// status decodes a Kubernetes Status body; it is empty for any other body.
func (a answer) status() (s struct {
	Kind    string `json:"kind"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
	Code    int    `json:"code"`
}) {
	_ = json.Unmarshal(a.Body, &s)
	return s
}

// direct asks the API server itself, with a bearer token, exactly as kubectl would.
// This is the reference answer for any request krm-foyer proxies.
func (f *fixture) direct(ctx context.Context, token, method, path string, body []byte) answer {
	return f.directWith(ctx, token, method, path, body, nil)
}

// directWith is direct with extra request headers, such as a patch's Content-Type.
func (f *fixture) directWith(ctx context.Context, token, method, path string, body []byte, header http.Header) answer {
	return f.directTo(ctx, f.cluster, token, method, path, body, header)
}

// directTo is directWith, asking the API server of c.
func (f *fixture) directTo(ctx context.Context, c *cluster, token, method, path string, body []byte, header http.Header) answer {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.apiServer+path, r)
	Expect(err).NotTo(HaveOccurred())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	marker := "krm-foyer-e2e/" + randomID()
	req.Header.Set("User-Agent", marker)
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := f.client.Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	Expect(err).NotTo(HaveOccurred())
	return answer{Code: resp.StatusCode, Header: resp.Header, Body: b, Marker: marker}
}

// directAs asks the API server directly with token, impersonating username. The
// suite uses it to check its own setup: that an impersonation grant works.
func (f *fixture) directAs(ctx context.Context, token, username, path string) answer {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.apiServer+path, nil)
	Expect(err).NotTo(HaveOccurred())
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Impersonate-User", username)
	resp, err := f.client.Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	Expect(err).NotTo(HaveOccurred())
	return answer{Code: resp.StatusCode, Header: resp.Header, Body: b}
}

// auditEvent is the part of a kube-apiserver audit event the suite asserts on.
type auditEvent struct {
	AuditID string `json:"auditID"`
	Stage   string `json:"stage"`
	// When the API server received the request, and when it completed it.
	RequestReceivedTimestamp time.Time `json:"requestReceivedTimestamp"`
	StageTimestamp           time.Time `json:"stageTimestamp"`
	RequestURI               string    `json:"requestURI"`
	Verb                     string    `json:"verb"`
	UserAgent                string    `json:"userAgent"`
	User                     struct {
		Username string              `json:"username"`
		Groups   []string            `json:"groups"`
		Extra    map[string][]string `json:"extra"`
	} `json:"user"`
	ImpersonatedUser *struct {
		Username string `json:"username"`
	} `json:"impersonatedUser"`
	ResponseStatus struct {
		Code int `json:"code"`
	} `json:"responseStatus"`
	Annotations map[string]string `json:"annotations"`
}

// audited returns the completed audit events for requests that carried marker as
// their User-Agent. The API server writes the log asynchronously, so callers poll.
func (c *cluster) audited(marker string) []auditEvent {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, c.readAuditLog[0], c.readAuditLog[1:]...).Output() //nolint:gosec // the fixture's own commands
	Expect(err).NotTo(HaveOccurred())
	var events []auditEvent
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		if !bytes.Contains(sc.Bytes(), []byte(marker)) {
			continue
		}
		// kcp's lines start with what the node wrote in front of them. A line that is no whole
		// event fails here, rather than being missed.
		line := sc.Bytes()
		line = line[max(0, bytes.IndexByte(line, '{')):]
		var e auditEvent
		Expect(json.Unmarshal(line, &e)).To(Succeed(), "%s", line)
		if c.workspace != "" && e.Annotations["kcp.io/cluster"] != c.workspace {
			continue
		}
		if e.Stage == "ResponseComplete" {
			events = append(events, e)
		}
	}
	return events
}

// namespace creates a namespace for the current spec and deletes it afterwards.
func (c *cluster) namespace() string {
	ns := "e2e-" + randomID()
	c.createNamespace(ns)
	return ns
}

// createNamespace is namespace, for a spec that needs one name on two clusters.
func (c *cluster) createNamespace(ns string) {
	c.kubectl("create", "namespace", ns)
	DeferCleanup(func() { c.kubectl("delete", "namespace", ns, "--wait=false") })
}

// grant binds a Role allowing verbs on core resources in ns to a Kubernetes username.
// The returned function removes the binding again.
func (c *cluster) grant(ns, username, resource string, verbs ...string) (revoke func()) {
	name := "e2e-" + randomID()
	c.kubectl("-n", ns, "create", "role", name, "--resource="+resource, "--verb="+strings.Join(verbs, ","))
	c.kubectl("-n", ns, "create", "rolebinding", name, "--role="+name, "--user="+username)
	return func() { c.kubectl("-n", ns, "delete", "rolebinding", name) }
}

// grantGroup is grant, to a Kubernetes group instead of a username.
func (c *cluster) grantGroup(ns, group, resource string, verbs ...string) {
	name := "e2e-" + randomID()
	c.kubectl("-n", ns, "create", "role", name, "--resource="+resource, "--verb="+strings.Join(verbs, ","))
	c.kubectl("-n", ns, "create", "rolebinding", name, "--role="+name, "--group="+group)
}

// replaceFoyer replaces the main krm-foyer's pod by running kubectl with args in its
// namespace (a rollout restart, or a forced delete), and returns once the new pod is
// the only one and answers. Sessions are in their cookies, so they survive this.
func (f *fixture) replaceFoyer(ctx context.Context, args ...string) {
	GinkgoHelper()
	pods := func() string {
		return f.kubectl("-n", f.foyerNamespace, "get", "pods", "-l", "app.kubernetes.io/instance=krm-foyer",
			"-o", `jsonpath={range .items[*]}{.metadata.name}={.status.phase}{" "}{end}`)
	}
	old := pods()
	f.kubectl(append([]string{"-n", f.foyerNamespace}, args...)...)
	f.kubectl("-n", f.foyerNamespace, "rollout", "status", "deployment/krm-foyer", "--timeout=120s")
	// The old pod stops listening as soon as it is told to stop, and may still be
	// routed to for a moment: wait until it is gone, and the new one answers.
	eventually(ctx, func() error {
		now := strings.Fields(pods())
		if len(now) != 1 || !strings.HasSuffix(now[0], "=Running") || strings.Contains(old, now[0]) {
			return fmt.Errorf("pods %q, before %q", now, old)
		}
		return nil
	}).WithTimeout(2 * time.Minute).Should(Succeed())
	eventually(ctx, func() error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.foyerURL+"/auth/session", nil)
		if err != nil {
			return err
		}
		resp, err := f.browser().client.Do(req)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			return fmt.Errorf("/auth/session answered %d", resp.StatusCode)
		}
		return nil
	}).Should(Succeed())
	f.forgetGonePods()
}

// forgetGonePods removes the node's connection tracking for krm-foyer's NodePort that
// still leads to a pod that is gone. A connection is tracked with the pod it was sent
// to, and kube-proxy forgets TCP entries only when they time out (up to two minutes).
// Until then a new connection from the same client port can follow the old entry to
// an address nobody answers: a dial timeout. One client making thousands of connections
// a minute, as this suite does, reuses ports that soon after a pod is replaced. So
// whatever replaces a pod forgets it, as kube-proxy does for UDP.
func (f *fixture) forgetGonePods() {
	GinkgoHelper()
	live := map[string]bool{}
	for _, ip := range strings.Fields(f.kubectl("-n", f.foyerNamespace, "get", "pods",
		"-o", "jsonpath={.items[*].status.podIP}")) {
		live[ip] = true
	}
	_, port, err := net.SplitHostPort(f.foyerAddr)
	Expect(err).NotTo(HaveOccurred())
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "exec", f.serverContainer,
		"conntrack", "-L", "-p", "tcp", "--orig-port-dst", port).Output()
	Expect(err).NotTo(HaveOccurred())
	gone := map[string]bool{}
	for line := range strings.Lines(string(out)) {
		// The reply's source is the pod the connection was sent to.
		for _, field := range strings.Fields(line) {
			if ip, ok := strings.CutPrefix(field, "src="); ok && strings.HasPrefix(ip, "10.42.") && !live[ip] {
				gone[ip] = true
			}
		}
	}
	for ip := range gone {
		// Exit status 1 when there was nothing left to delete.
		_ = exec.CommandContext(ctx, "docker", "exec", f.serverContainer,
			"conntrack", "-D", "-p", "tcp", "--orig-port-dst", port, "--reply-src", ip).Run()
	}
}

// kubectl runs as the fixture's admin, for setup only. Nothing a spec asserts on is
// obtained this way: an admin's answer says nothing about what a user may do.
func (c *cluster) kubectl(args ...string) string { return kubectlOut(c.kubeconfig, args...) }

func kubectlOut(kubeconfig string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--kubeconfig", kubeconfig}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	Expect(err).NotTo(HaveOccurred(), "kubectl %s: %s", strings.Join(args, " "), stderr.String())
	return strings.TrimSpace(string(out))
}

// kubectlApply applies a manifest as the fixture's admin, for setup only.
func (c *cluster) kubectlApply(manifest string) {
	GinkgoHelper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", c.kubeconfig, "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	out, err := cmd.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "kubectl apply: %s", out)
}

// kubectlWithWarnings runs kubectl as the fixture's admin and returns what it printed,
// the API server's warnings, which kubectl writes to stderr, included.
func (f *fixture) kubectlWithWarnings(args ...string) string {
	GinkgoHelper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "kubectl", append([]string{"--kubeconfig", filepath.Join(f.dir, "kubeconfig")}, args...)...).CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "kubectl %s: %s", strings.Join(args, " "), out)
	return string(out)
}

func randomID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// impersonateIn rewrites the email claim of a genuine token to someone else's, keeping
// the original header and signature. The payload stays valid JSON, so a refusal can only
// come from the signature check, not from a token the API server could not parse.
func impersonateIn(jwt, email string) string {
	parts := strings.Split(jwt, ".")
	Expect(parts).To(HaveLen(3))
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	Expect(err).NotTo(HaveOccurred())
	var claims map[string]any
	Expect(json.Unmarshal(raw, &claims)).To(Succeed())
	Expect(claims).To(HaveKey("email"))
	claims["email"] = email
	parts[1] = b64JSON(claims)

	// The altered payload must still decode to the intended claims.
	raw, err = base64.RawURLEncoding.DecodeString(parts[1])
	Expect(err).NotTo(HaveOccurred())
	Expect(json.Unmarshal(raw, &claims)).To(Succeed())
	Expect(claims).To(HaveKeyWithValue("email", email))
	return strings.Join(parts, ".")
}
