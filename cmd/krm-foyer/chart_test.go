package main

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/yaml"

	"github.com/ConfigButler/krm-foyer/internal/auth"
)

const chartDir = "../../charts/krm-foyer"

// chartValues are the values every render starts from: the ones the chart requires.
var chartValues = []string{
	"publicURL=https://foyer.example.test", "oidc.issuer=https://dex.example.test",
	"oidc.clientID=krm-foyer", "oidc.clientSecret.secretName=krm-foyer-oidc",
	"sessionKeys.secretName=krm-foyer-session-keys",
	// Plain HTTP, the default, needs the ingress named.
	"networkPolicy.from[0].namespaceSelector.matchLabels.role=ingress",
}

// withValkey are the values that more than one replica needs.
var withValkey = []string{"valkey.address=valkey.valkey.svc:6379", "valkey.auth.secretName=foyer-valkey"}

// renderSeveral is render with two replicas, and the values they need.
func renderSeveral(t *testing.T, set ...string) rendered {
	t.Helper()
	return render(t, nil, slices.Concat(withValkey, []string{"replicaCount=2"}, set)...)
}

// helmTemplate renders the chart with the required values, then the values files and
// --set values given. Helm reads the chart in a subprocess, which go test cannot see,
// so every chart file is read here first: that makes them inputs of the test cache,
// and a chart-only edit runs the test again rather than replaying a cached pass.
func helmTemplate(t *testing.T, valueFiles []string, set ...string) ([]byte, error) {
	t.Helper()
	return helmTemplateAs(t, "krm-foyer", "krm-foyer", valueFiles, set...)
}

// helmTemplateAs is helmTemplate for a release of another name, in another namespace.
func helmTemplateAs(t *testing.T, release, namespace string, valueFiles []string, set ...string) ([]byte, error) {
	t.Helper()
	chart := os.DirFS(chartDir)
	err := fs.WalkDir(chart, ".", func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			_, err = fs.ReadFile(chart, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"template", release, chartDir, "--namespace", namespace}
	for _, f := range valueFiles {
		if _, err := os.ReadFile(f); err != nil { //nolint:gosec // the test's own values files
			t.Fatal(err)
		}
		args = append(args, "-f", f)
	}
	for _, s := range append(slices.Clone(chartValues), set...) {
		args = append(args, "--set", s)
	}
	return exec.CommandContext(t.Context(), "helm", args...).CombinedOutput() //nolint:gosec // the test's own arguments
}

// rendered is the chart's output, by kind.
type rendered struct {
	deployment      appsv1.Deployment
	serviceAccounts []corev1.ServiceAccount
	secrets         []corev1.Secret
	services        []corev1.Service
	clusterRoles    []rbacv1.ClusterRole
	roles           []rbacv1.Role
	bindings        []rbacv1.ClusterRoleBinding
	roleBindings    []rbacv1.RoleBinding
	networkPolicies []networkingv1.NetworkPolicy
	configMaps      []corev1.ConfigMap
	budgets         []policyv1.PodDisruptionBudget
}

func render(t *testing.T, valueFiles []string, set ...string) rendered {
	t.Helper()
	out, err := helmTemplate(t, valueFiles, set...)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	return parseManifests(t, out)
}

// parseManifests reads the chart's output, and fails on a kind it does not know.
func parseManifests(t *testing.T, out []byte) rendered {
	t.Helper()
	var r rendered
	deployments := 0
	for _, doc := range bytes.Split(out, []byte("\n---")) {
		var meta struct{ Kind string }
		if err := yaml.Unmarshal(doc, &meta); err != nil {
			t.Fatalf("%v in\n%s", err, doc)
		}
		var target any
		switch meta.Kind {
		case "":
			continue
		case "Deployment":
			deployments++
			target = &r.deployment
		case "ServiceAccount":
			target = appendNew(&r.serviceAccounts)
		case "Secret":
			target = appendNew(&r.secrets)
		case "Service":
			target = appendNew(&r.services)
		case "ClusterRole":
			target = appendNew(&r.clusterRoles)
		case "Role":
			target = appendNew(&r.roles)
		case "ClusterRoleBinding":
			target = appendNew(&r.bindings)
		case "RoleBinding":
			target = appendNew(&r.roleBindings)
		case "NetworkPolicy":
			target = appendNew(&r.networkPolicies)
		case "ConfigMap":
			target = appendNew(&r.configMaps)
		case "PodDisruptionBudget":
			target = appendNew(&r.budgets)
		default:
			t.Fatalf("the chart renders a %s this test does not know: check it, then add it here", meta.Kind)
		}
		if err := yaml.UnmarshalStrict(doc, target); err != nil {
			t.Fatalf("%v in\n%s", err, doc)
		}
	}
	if deployments != 1 {
		t.Fatalf("%d Deployments rendered, want 1", deployments)
	}
	return r
}

func appendNew[T any](s *[]T) *T {
	*s = append(*s, *new(T))
	return &(*s)[len(*s)-1]
}

// orZero is what p points at, or the zero value when nothing is rendered.
func orZero[T any](p *T) (v T) {
	if p != nil {
		v = *p
	}
	return v
}

// container is krm-foyer's container in the rendered pod.
func (r rendered) container(t *testing.T) corev1.Container {
	t.Helper()
	if c := r.deployment.Spec.Template.Spec.Containers; len(c) == 1 {
		return c[0]
	}
	t.Fatal("want one container")
	return corev1.Container{}
}

// parseRendered hands the rendered argv to the binary's own flag parsing, with each file
// the pod mounts in place.
func parseRendered(t *testing.T, r rendered) config {
	t.Helper()
	srv := httptest.NewTLSServer(nil)
	srv.Close()
	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	mounted := map[string]string{}
	for _, m := range r.container(t).VolumeMounts {
		for _, name := range []string{"tls.crt", "tls.key", "client-secret", "ca.crt", "token", "password"} {
			mounted[m.MountPath+"/"+name] = ca
		}
		mounted[m.MountPath+"/keys"] = "c2Vzc2lvbi1rZXktZm9yLWtybS1mb3llci10ZXN0cyE=\n"
	}
	// The chart's own ConfigMaps, as the pod mounts them.
	for _, v := range r.deployment.Spec.Template.Spec.Volumes {
		if v.ConfigMap == nil {
			continue
		}
		for _, cm := range r.configMaps {
			if cm.Name != v.ConfigMap.Name {
				continue
			}
			for _, m := range r.container(t).VolumeMounts {
				if m.Name == v.Name {
					for key, data := range cm.Data {
						mounted[m.MountPath+"/"+key] = data
					}
				}
			}
		}
	}
	cfg, err := parseConfig(r.container(t).Args, files(mounted), io.Discard)
	if err != nil {
		t.Fatalf("the binary refuses the chart's arguments %q: %v", r.container(t).Args, err)
	}
	return cfg
}

// The chart writes krm-foyer's argv and the binary parses it; nothing else holds the two
// together. A flag the binary does not know, a number Helm prints as a float, or a value
// that keeps its quotes would render, lint and install cleanly, and then crash-loop. So
// each case parses what the chart emits, with the e2e fixture's own values among them.
func TestChartRendersArgsTheBinaryAccepts(t *testing.T) {
	e2e := "../../test/e2e/cluster/"
	t.Run("required values only", func(t *testing.T) {
		cfg := parseRendered(t, render(t, nil))
		if cfg.login == nil || cfg.login.auth.PublicURL != "https://foyer.example.test" || cfg.login.shared != nil {
			t.Fatalf("login %+v", cfg.login)
		}
		if cfg.tlsCert != "" || cfg.listen != ":8080" || cfg.metricsListen != ":9090" {
			t.Fatalf("listen %q, TLS %q, metrics %q", cfg.listen, cfg.tlsCert, cfg.metricsListen)
		}
		if cfg.login.kubernetes.RootCAs == nil || cfg.login.auth.RootCAs != nil {
			t.Fatal("want the API server's CA from kube-root-ca.crt, and the system's for the issuer")
		}
		if l := cfg.login.auth.Login; l.AuthorizationParameters != nil || l.SessionClaims != (auth.SessionClaims{}) {
			t.Fatalf("login configuration %+v without login values", l)
		}
	})
	t.Run("e2e fixture", func(t *testing.T) {
		cfg := parseRendered(t, render(t, []string{e2e + "foyer-values.yaml"}))
		if cfg.listen != ":8443" || cfg.tlsCert == "" || cfg.login.auth.RootCAs == nil {
			t.Fatalf("listen %q, TLS %q", cfg.listen, cfg.tlsCert)
		}
		if s := cfg.login.shared; s == nil || len(s.Resources) != 1 || s.Resources[0].Resource != "notes" ||
			s.Resources[0].Group != "hello.krm-foyer.example" {
			t.Fatalf("shared %+v", cfg.login.shared)
		}
	})
	t.Run("e2e fixture with Valkey", func(t *testing.T) {
		cfg := parseRendered(t, render(t, []string{e2e + "foyer-values.yaml", e2e + "foyer-valkey-values.yaml"}))
		if s := cfg.login.store; s == nil || s.Address != "valkey.valkey.svc:6379" || s.Username != "krm-foyer" ||
			s.Password == "" || s.KeyPrefix != "krm-foyer" || s.TLS == nil || s.TLS.RootCAs == nil || s.TLS.InsecureSkipVerify {
			t.Fatal("the store is not the fixture's")
		}
	})
	t.Run("e2e brief fixture", func(t *testing.T) {
		cfg := parseRendered(t, render(t, []string{e2e + "foyer-values.yaml", e2e + "foyer-brief-values.yaml"}))
		g, s := cfg.login.gate, cfg.login.sessions
		if s.AbsoluteTimeout != 45*time.Second || g.SessionCheckInterval != time.Second || g.MaxSessionConcurrentRequests != 2 ||
			g.SessionRequestRate != 1 || g.SessionRequestBurst != 10 || cfg.login.kubernetes.MaxResponseBytes != 131072 {
			t.Fatalf("gate %+v, sessions %+v", g, s)
		}
		if cfg.login.recheck.Interval != 2*time.Second || cfg.login.recheck.DecisionTTL != time.Second || cfg.login.shared == nil {
			t.Fatalf("recheck %+v, shared %+v", cfg.login.recheck, cfg.login.shared)
		}
	})
	t.Run("e2e fixture with the API server at a path", func(t *testing.T) {
		cfg := parseRendered(t, render(t, []string{e2e + "foyer-values.yaml", e2e + "foyer-path-values.yaml"}))
		if got := serverOf(t, cfg, ""); got != "https://api-path.fixture.svc/clusters/e2e" {
			t.Fatalf("API server %q", got)
		}
	})
	t.Run("e2e Room Pass fixture", func(t *testing.T) {
		cfg := parseRendered(t, render(t, []string{e2e + "foyer-room-values.yaml"}))
		l := cfg.login.auth
		if !slices.Equal(l.Scopes, []string{"openid", "email", "profile", "groups", "federated:id"}) || cfg.login.shared != nil {
			t.Fatalf("scopes %q, shared %+v", l.Scopes, cfg.login.shared)
		}
		p := l.Login.AuthorizationParameters
		if c := p["connector_id"]; !c.AllowFromRequest || !slices.Equal(c.AllowedValues, []string{"room-pass"}) || len(p) != 1 ||
			l.Login.SessionClaims.Connector != "/federated_claims/connector_id" {
			t.Fatalf("login %+v", l.Login)
		}
	})
	t.Run("several replicas", func(t *testing.T) {
		for _, set := range [][]string{
			{"replicaCount=2"},
			{"replicaCount=3", "metrics.enabled=false", "tls.secretName=tls", "fullnameOverride=edge"},
		} {
			if cfg := parseRendered(t, render(t, nil, append(slices.Clone(withValkey), set...)...)); cfg.login.store == nil {
				t.Fatalf("%q: no session store", set)
			}
		}
	})
	t.Run("every value set", func(t *testing.T) {
		values := filepath.Join(t.TempDir(), "values.yaml")
		// Large numbers, which Helm reads from a file as floats, and a fraction.
		err := os.WriteFile(values, []byte(`
oidc: {scopes: [openid, email], caConfigMap: {name: issuer-ca}}
tls: {secretName: krm-foyer-tls}
metrics: {enabled: false}
bounds:
  sessionAbsoluteTimeout: 10h
  sessionCheckInterval: 3s
  maxResponseDuration: 1h
  streamWriteTimeout: 15s
  maxSessionConcurrentRequests: 7
  maxConcurrentRequests: 3000000
  maxSessionStreams: 9
  maxStreams: 4000
  sessionRequestBurst: 50
  sessionRequestRate: 0.5
  maxResponseBytes: 67108864
sharedWatches:
  resources: [notes.hello.krm-foyer.example, configmaps]
  tuning: {qps: 2500000}
recheck: {interval: 1m, decisionTTL: 20s}
login:
  authorizationParameters:
    connector_id: {default: audience, allowFromRequest: true, allowedValues: [audience, operator]}
    login_hint: {allowFromRequest: true}
  sessionClaims: {displayName: /name, groups: /groups, connector: /federated_claims/connector_id}
`), 0o600)
		if err != nil {
			t.Fatal(err)
		}
		cfg := parseRendered(t, render(t, []string{values}))
		l := cfg.login
		if cfg.metricsListen != "" || !slices.Equal(l.auth.Scopes, []string{"openid", "email"}) {
			t.Fatalf("metrics %q, scopes %q", cfg.metricsListen, l.auth.Scopes)
		}
		if l.sessions.AbsoluteTimeout != 10*time.Hour ||
			l.gate.SessionCheckInterval != 3*time.Second || l.gate.MaxResponseDuration != time.Hour ||
			l.streamWrites != 15*time.Second || l.gate.MaxSessionConcurrentRequests != 7 ||
			l.gate.MaxConcurrentRequests != 3000000 || l.gate.MaxSessionStreams != 9 || l.gate.MaxStreams != 4000 ||
			l.gate.SessionRequestBurst != 50 || l.gate.SessionRequestRate != 0.5 ||
			l.kubernetes.MaxResponseBytes != 67108864 {
			t.Fatalf("gate %+v, sessions %+v, bytes %d", l.gate, l.sessions, l.kubernetes.MaxResponseBytes)
		}
		if s := l.shared; len(s.Resources) != 2 || s.QPS != 2500000 ||
			l.recheck.Interval != time.Minute || l.recheck.DecisionTTL != 20*time.Second {
			t.Fatalf("shared %+v, recheck %+v", s, l.recheck)
		}
		p := l.auth.Login.AuthorizationParameters
		if c := p["connector_id"]; c.Default != "audience" || !c.AllowFromRequest || !slices.Equal(c.AllowedValues, []string{"audience", "operator"}) ||
			!p["login_hint"].AllowFromRequest || len(p) != 2 ||
			l.auth.Login.SessionClaims != (auth.SessionClaims{DisplayName: "/name", Groups: "/groups", Connector: "/federated_claims/connector_id"}) {
			t.Fatalf("login %+v", l.auth.Login)
		}
	})
}

// The API's path, the clusters behind one host and their names reach krm-foyer, and the
// notes name the path the ingress must route.
func TestChartAPIPath(t *testing.T) {
	const several = "kubernetes.server=https://clusters.example.com/clusters/\\{cluster\\}"
	for name, tc := range map[string]struct {
		set                   []string
		path, cluster, server string
		route                 string
	}{
		"defaults":         {nil, "/k8s", "", "https://kubernetes.default.svc", "/k8s"},
		"a path":           {[]string{"apiPath=/data"}, "/data", "", "https://kubernetes.default.svc", "/data"},
		"several clusters": {[]string{several}, "/k8s/clusters/{cluster}", "team-a", "https://clusters.example.com/clusters/team-a", "/k8s/clusters"},
		"several clusters, a path and names": {[]string{several, "apiPath=/workspaces/\\{cluster\\}/data", "kubernetes.clusterNamePattern=team-[a-z0-9-]+"},
			"/workspaces/{cluster}/data", "team-a", "https://clusters.example.com/clusters/team-a", "/workspaces"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := parseRendered(t, render(t, nil, tc.set...))
			api := cfg.login.kubernetes.API
			if api.Path() != tc.path || serverOf(t, cfg, tc.cluster) != tc.server {
				t.Errorf("at %s to %s", api.Path(), serverOf(t, cfg, tc.cluster))
			}
			if _, ok := api.Named("root"); ok != (name == "several clusters") {
				t.Errorf("root is served: %v", ok)
			}
			args := []string{"install", "krm-foyer", chartDir, "--dry-run=client", "--namespace", "krm-foyer"}
			for _, s := range append(slices.Clone(chartValues), tc.set...) {
				args = append(args, "--set", s)
			}
			out, err := exec.CommandContext(t.Context(), "helm", args...).CombinedOutput() //nolint:gosec // the test's own arguments
			if want := "Route the paths it owns there: /auth, " + tc.route + ", /stream and /_foyer"; err != nil || !strings.Contains(string(out), want) {
				t.Errorf("the notes do not say %q: %v\n%s", want, err, out)
			}
		})
	}
}

// A name can look like a number, and a key like a yes. They stay text.
func TestChartWithOddValkeyNames(t *testing.T) {
	values := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(values, []byte(`valkey:
  address: valkey:6379
  auth: {secretName: "123", key: "true"}
  tls: {caConfigMap: {name: "456", key: "1.0"}}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := helmTemplate(t, []string{values})
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	// Not read as a Deployment, which makes a string of a number, as the API server does not.
	found := map[any]bool{}
	for _, doc := range bytes.Split(out, []byte("\n---")) {
		var m map[string]any
		if err := yaml.Unmarshal(doc, &m); err != nil {
			t.Fatal(err)
		}
		if m["kind"] != "Deployment" {
			continue
		}
		volumes, _, err := unstructured.NestedSlice(m, "spec", "template", "spec", "volumes")
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range volumes {
			for kind, name := range map[string]string{"secret": "secretName", "configMap": "name"} {
				source, _, _ := unstructured.NestedMap(v.(map[string]any), kind)
				found[source[name]] = true
				items, _, _ := unstructured.NestedSlice(source, "items")
				for _, item := range items {
					found[item.(map[string]any)["key"]] = true
				}
			}
		}
	}
	for _, want := range []string{"123", "true", "456", "1.0"} {
		if !found[want] {
			t.Errorf("the volumes name %v, want the string %q among them", found, want)
		}
	}
}

// A Valkey is used only if it is named, over TLS unless that is turned off by name, and with
// a password that is mounted from a Secret: it is in no argument and no environment variable.
func TestChartWithValkey(t *testing.T) {
	const address, secret = "valkey.address=valkey.valkey.svc:6379", "valkey.auth.secretName=foyer-valkey" //nolint:gosec // the name of a Secret
	for name, tc := range map[string]struct {
		set            []string
		username       string
		prefix         string
		tls, ca        bool
		want, wantNone string // in the notes
	}{
		"none":                       {nil, "", "", false, false, "It records no sessions", "in Valkey at"},
		"none, in an older release":  {[]string{"valkey=null"}, "", "", false, false, "It records no sessions", "in Valkey at"},
		"with no more than it needs": {[]string{address, secret}, "", "krm-foyer", true, false, "in Valkey at valkey.valkey.svc:6379", "without TLS"},
		"with everything": {[]string{address, secret, "valkey.auth.username=foyer", "valkey.auth.key=foyer-password", "valkey.keyPrefix=app:foyer",
			"valkey.tls.caConfigMap.name=ca", "valkey.tls.caConfigMap.key=valkey.crt"}, "foyer", "app:foyer", true, true, "app.kubernetes.io/name: krm-foyer", "without TLS"},
		"without TLS": {[]string{address, secret, "valkey.tls.enabled=false"}, "", "krm-foyer", false, false, "connects without TLS", "It records no sessions"},
	} {
		t.Run(name, func(t *testing.T) {
			r := render(t, nil, tc.set...)
			got := parseRendered(t, r).login.store
			if tc.prefix == "" {
				if got != nil || strings.Contains(strings.Join(r.container(t).Args, " "), "valkey") {
					t.Fatalf("a store: %q", r.container(t).Args)
				}
			} else if got == nil || got.Address != "valkey.valkey.svc:6379" || got.Username != tc.username || got.Password == "" ||
				got.KeyPrefix != tc.prefix || (got.TLS != nil) != tc.tls || tc.tls && (got.TLS.RootCAs != nil) != tc.ca {
				t.Fatalf("arguments %q give another store", r.container(t).Args)
			}
			mounts := map[string]string{} // by the key and the file it is mounted as
			for _, v := range r.deployment.Spec.Template.Spec.Volumes {
				if v.Secret != nil && v.Secret.SecretName == "foyer-valkey" && len(v.Secret.Items) == 1 {
					mounts["password"] = v.Secret.Items[0].Key + " as " + v.Secret.Items[0].Path
				}
				if v.ConfigMap != nil && v.ConfigMap.Name == "ca" && len(v.ConfigMap.Items) == 1 {
					mounts["ca"] = v.ConfigMap.Items[0].Key + " as " + v.ConfigMap.Items[0].Path
				}
			}
			want := map[string]string{}
			if tc.prefix != "" {
				want["password"] = "password as password"
			}
			if tc.ca {
				want = map[string]string{"password": "foyer-password as password", "ca": "valkey.crt as ca.crt"}
			}
			if !maps.Equal(mounts, want) {
				t.Errorf("mounts %q, want %q", mounts, want)
			}
			for _, e := range r.container(t).Env {
				if strings.Contains(strings.ToLower(e.Name), "valkey") {
					t.Errorf("%s in the environment", e.Name)
				}
			}
			args := []string{"install", "krm-foyer", chartDir, "--dry-run=client", "--namespace", "krm-foyer"}
			for _, s := range append(slices.Clone(chartValues), tc.set...) {
				args = append(args, "--set", s)
			}
			out, err := exec.CommandContext(t.Context(), "helm", args...).CombinedOutput() //nolint:gosec // the test's own arguments
			if _, notes, ok := strings.Cut(string(out), "NOTES:"); err != nil || !ok || !strings.Contains(notes, tc.want) || strings.Contains(notes, tc.wantNone) {
				t.Errorf("the notes do not say %q, or say %q: %v\n%s", tc.want, tc.wantNone, err, notes)
			}
		})
	}
}

// withWebhook are the values that the token webhook needs.
var withWebhook = slices.Concat(withValkey, []string{"tokenWebhook.enabled=true", "tokenWebhook.tls.secretName=webhook-tls", "tokenWebhook.clientCAConfigMap.name=api-servers"})

// API servers are answered only where that is turned on, on a port and a Service of their own.
func TestChartWithATokenWebhook(t *testing.T) {
	for name, set := range map[string][]string{"off": withValkey, "in an older release": append(slices.Clone(withValkey), "tokenWebhook=null")} {
		r := render(t, nil, set...)
		if got := parseRendered(t, r).webhook; got != nil || len(r.services) != 2 || len(r.container(t).Ports) != 2 {
			t.Errorf("%s: %+v, %d Services", name, got, len(r.services))
		}
	}
	r := render(t, nil, append(slices.Clone(withWebhook), "tokenWebhook.tokenLifetime=90m", "tokenWebhook.clientCAConfigMap.key=clients.pem",
		"tokenWebhook.service.type=NodePort", "tokenWebhook.service.clusterIP=10.43.0.7", "tokenWebhook.service.nodePort=30444", "tokenWebhook.service.annotations.a=b")...)
	cfg := parseRendered(t, r)
	if cfg.webhook == nil || cfg.webhook.listen != ":8444" || cfg.login.store.TokenLifetime != 90*time.Minute {
		t.Fatalf("arguments %q", r.container(t).Args)
	}
	files := r.files(t)
	if files[cfg.webhook.tlsCert] != "webhook-tls" || files[cfg.webhook.tlsKey] != "webhook-tls" || files[cfg.webhook.clientCA] != "api-servers/clients.pem" {
		t.Errorf("the files are %v, and the arguments %+v", files, *cfg.webhook)
	}
	i := slices.IndexFunc(r.services, func(s corev1.Service) bool { return s.Name == "krm-foyer-webhook" })
	if i < 0 {
		t.Fatal("no Service for the webhook")
	}
	s := r.services[i]
	if s.Spec.Type != corev1.ServiceTypeNodePort || s.Spec.ClusterIP != "10.43.0.7" || s.Annotations["a"] != "b" || len(s.Spec.Ports) != 1 ||
		s.Spec.Ports[0].Port != 443 || s.Spec.Ports[0].NodePort != 30444 || s.Spec.Ports[0].TargetPort.StrVal != "webhook" {
		t.Errorf("the Service is %+v", s.Spec)
	}
	// Without an address of its own, its name stands for the pods: whoever asks uses their port.
	headless := render(t, nil, append(slices.Clone(withWebhook), "tokenWebhook.service.clusterIP=None")...)
	i = slices.IndexFunc(headless.services, func(s corev1.Service) bool { return s.Name == "krm-foyer-webhook" })
	if p := containerPort(t, headless, "webhook"); i < 0 || headless.services[i].Spec.ClusterIP != "None" || headless.services[i].Spec.Ports[0].Port != p {
		t.Errorf("the headless Service is %+v, and the pod's port %d", headless.services, p)
	}
	for _, s := range r.services {
		if s.Name != "krm-foyer-webhook" && slices.ContainsFunc(s.Spec.Ports, func(p corev1.ServicePort) bool {
			return p.TargetPort.StrVal == "webhook" || p.TargetPort.IntVal == 8444
		}) {
			t.Errorf("the Service %s leads to the webhook too", s.Name)
		}
	}
}

// Every lifetime that krm-foyer takes, the chart takes too.
func TestChartTakesALifetime(t *testing.T) {
	for lifetime, want := range map[string]time.Duration{"60s": time.Minute, "1m": time.Minute, "0.5h": 30 * time.Minute, "1h30m": 90 * time.Minute, "90000ms": 90 * time.Second} {
		if got := parseRendered(t, render(t, nil, append(slices.Clone(withWebhook), "tokenWebhook.tokenLifetime="+lifetime)...)).login.store.TokenLifetime; got != want {
			t.Errorf("%s is %v, want %v", lifetime, got, want)
		}
	}
}

// withCalls are the values that taking calls to check what is open needs.
var withCalls = []string{"recheck.calls.enabled=true", "recheck.calls.tls.secretName=calls-tls", "recheck.calls.clientCAConfigMap.name=operators"}

// Calls to check what is open are taken only where that is turned on, on a port and a Service of
// their own. It needs no Valkey.
func TestChartWithCalls(t *testing.T) {
	for name, set := range map[string][]string{"off": nil, "in an older release": {"recheck=null"}, "in one that had settings": {"recheck.calls=null", "recheck.interval=40s"}} {
		r := render(t, nil, set...)
		if got := parseRendered(t, r).calls; got != nil || len(r.services) != 2 || len(r.container(t).Ports) != 2 {
			t.Errorf("%s: %+v, %d Services", name, got, len(r.services))
		}
	}
	r := render(t, nil, append(slices.Clone(withCalls), "recheck.calls.clientCAConfigMap.key=clients.pem")...)
	cfg := parseRendered(t, r)
	if cfg.calls == nil || cfg.calls.listen != fmt.Sprintf(":%d", containerPort(t, r, "recheck")) {
		t.Fatalf("arguments %q", r.container(t).Args)
	}
	files := r.files(t)
	if files[cfg.calls.tlsCert] != "calls-tls" || files[cfg.calls.tlsKey] != "calls-tls" || files[cfg.calls.clientCA] != "operators/clients.pem" {
		t.Errorf("the files are %v, and the arguments %+v", files, *cfg.calls)
	}
	leads := 0
	for _, s := range r.services {
		for _, p := range s.Spec.Ports {
			if p.TargetPort.StrVal != "recheck" && p.TargetPort.IntVal != 8445 {
				continue
			}
			leads++
			if s.Name != "krm-foyer-recheck" || p.Port != 443 || s.Spec.Type != "" && s.Spec.Type != corev1.ServiceTypeClusterIP {
				t.Errorf("the Service %s is %+v", s.Name, s.Spec)
			}
		}
	}
	if leads != 1 {
		t.Errorf("%d Services lead to it", leads)
	}
}

// files says for the path of each mounted file what it comes from.
func (r rendered) files(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{} // by the path that is mounted, where it comes from
	for _, v := range r.deployment.Spec.Template.Spec.Volumes {
		for _, m := range r.container(t).VolumeMounts {
			switch {
			case m.Name != v.Name:
			case v.Secret != nil && len(v.Secret.Items) == 0:
				files[m.MountPath+"/tls.crt"], files[m.MountPath+"/tls.key"] = v.Secret.SecretName, v.Secret.SecretName
			case v.ConfigMap != nil && len(v.ConfigMap.Items) == 1:
				files[m.MountPath+"/"+v.ConfigMap.Items[0].Path] = v.ConfigMap.Name + "/" + v.ConfigMap.Items[0].Key
			}
		}
	}
	return files
}

// containerPort is the port of the pod that has name.
func containerPort(t *testing.T, r rendered, name string) int32 {
	t.Helper()
	for _, p := range r.container(t).Ports {
		if p.Name == name {
			return p.ContainerPort
		}
	}
	t.Fatalf("no port %q", name)
	return 0
}

// Rechecks can be turned off with the chart too.
func TestChartTurnsRechecksOff(t *testing.T) {
	values := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(values, []byte("recheck: {interval: 0s}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := parseRendered(t, render(t, []string{values})).login.recheck.Interval; got != 0 {
		t.Fatalf("interval %v", got)
	}
}

// The schema is the chart's contract: a misspelt key, a missing value or a malformed
// one fails the install, naming the value, instead of rendering something krm-foyer
// refuses at start or, worse, something it accepts and does differently.
func TestChartRefusesValues(t *testing.T) {
	tests := map[string]struct {
		set  []string
		want string
	}{
		"no public URL":                       {[]string{"publicURL="}, "/publicURL"},
		"a public URL with a path":            {[]string{"publicURL=https://foyer.example.test/app"}, "/publicURL"},
		"an issuer over plain HTTP":           {[]string{"oidc.issuer=http://dex.example.test"}, "/oidc/issuer"},
		"no client secret":                    {[]string{"oidc.clientSecret.secretName="}, "/oidc/clientSecret/secretName"},
		"no session keys":                     {[]string{"sessionKeys.secretName="}, "/sessionKeys/secretName"},
		"a misspelt login option":             {[]string{"login.authorizationParameters.x.allowFromRequests=true"}, "allowFromRequests"},
		"a parameter name with a space":       {[]string{"login.authorizationParameters.a\\ b.allowFromRequest=true"}, "invalid propertyName 'a b'"},
		"a claim path that is no pointer":     {[]string{"login.sessionClaims.groups=groups"}, "/login/sessionClaims/groups"},
		"a numeric default":                   {[]string{"login.authorizationParameters.x.default=1"}, "/login/authorizationParameters/x/default"},
		"the idle timeout of 0.1":             {[]string{"bounds.sessionIdleTimeout=1h"}, "sessionIdleTimeout"},
		"a misspelt key":                      {[]string{"publicUrl=https://foyer.example.test"}, "publicUrl"},
		"a misspelt bound":                    {[]string{"bounds.maxStream=10"}, "maxStream"},
		"a duration without a unit":           {[]string{"bounds.sessionAbsoluteTimeout=45"}, "/bounds/sessionAbsoluteTimeout"},
		"a bound of zero":                     {[]string{"bounds.maxStreams=0"}, "/bounds/maxStreams"},
		"a resource with a wildcard":          {[]string{"sharedWatches.resources={*}"}, "/sharedWatches/resources/0"},
		"a resource with a subresource":       {[]string{"sharedWatches.resources={pods/log}"}, "/sharedWatches/resources/0"},
		"a namespace that is no label":        {[]string{"sharedWatches.namespacedResources.Voter={configmaps}"}, "invalid propertyName 'Voter'"},
		"a namespace with no resource":        {[]string{"sharedWatches.namespacedResources.voter=null"}, "/sharedWatches/namespacedResources/voter"},
		"a namespaced subresource":            {[]string{"sharedWatches.namespacedResources.voter={pods/log}"}, "/sharedWatches/namespacedResources/voter/0"},
		"the shared recheck of 0.5":           {[]string{"sharedWatches.tuning.recheckInterval=30s"}, "recheckInterval"},
		"the shared lifetime of 0.5":          {[]string{"sharedWatches.tuning.decisionTTL=10s"}, "decisionTTL"},
		"a recheck without a unit":            {[]string{"recheck.interval=30"}, "/recheck/interval"},
		"an API path with a slash at its end": {[]string{"apiPath=/data/"}, "/apiPath"},
		"an API path of krm-foyer's own":      {[]string{"apiPath=/auth/k8s"}, "/apiPath"},
		"an API path with no slash":           {[]string{"apiPath=data"}, "/apiPath"},
		"a cluster in the API path alone":     {[]string{"apiPath=/c/\\{cluster\\}"}, "in both apiPath and kubernetes.server, or in neither"},
		"a cluster in the server alone": {[]string{"apiPath=/c", "kubernetes.server=https://api.example/\\{cluster\\}"},
			"in both apiPath and kubernetes.server, or in neither"},
		"cluster names without clusters": {[]string{"kubernetes.clusterNamePattern=team-.*"}, "kubernetes.clusterNamePattern needs"},
		"shared watches with several clusters": {[]string{"kubernetes.server=https://api.example/\\{cluster\\}", "sharedWatches.resources={configmaps}"},
			"sharedWatches needs one API server"},
		"Valkey without a password":    {[]string{"valkey.address=valkey:6379"}, "valkey.address needs valkey.auth.secretName"},
		"Valkey's password without it": {[]string{"valkey.auth.secretName=valkey"}, "need valkey.address"},
		"Valkey's CA without it":       {[]string{"valkey.tls.caConfigMap.name=ca"}, "need valkey.address"},
		"Valkey by a URL":              {[]string{"valkey.address=redis://valkey:6379", "valkey.auth.secretName=valkey"}, "/valkey/address"},
		"Valkey without a port":        {[]string{"valkey.address=valkey", "valkey.auth.secretName=valkey"}, "/valkey/address"},
		"Valkey at port 0":             {[]string{"valkey.address=valkey:0", "valkey.auth.secretName=valkey"}, "/valkey/address"},
		"Valkey at port 65536":         {[]string{"valkey.address=valkey:65536", "valkey.auth.secretName=valkey"}, "/valkey/address"},
		"Valkey at port 99999":         {[]string{"valkey.address=valkey:99999", "valkey.auth.secretName=valkey"}, "/valkey/address"},
		"Valkey's TLS taken out":       {[]string{"valkey.address=valkey:6379", "valkey.auth.secretName=valkey", "valkey.tls.enabled=null"}, "'enabled'"},
		"all about Valkey's TLS out":   {[]string{"valkey.address=valkey:6379", "valkey.auth.secretName=valkey", "valkey.tls=null"}, "'tls'"},
		"Valkey's key prefix out":      {[]string{"valkey.address=valkey:6379", "valkey.auth.secretName=valkey", "valkey.keyPrefix=null"}, "'keyPrefix'"},
		"Valkey's password's key out":  {[]string{"valkey.address=valkey:6379", "valkey.auth.secretName=valkey", "valkey.auth.key=null"}, "'key'"},
		"a password among the values":  {[]string{"valkey.auth.password=secret"}, "password"},
		"a key prefix with a brace":    {[]string{"valkey.keyPrefix=a\\{b"}, "/valkey/keyPrefix"},
		"no key prefix":                {[]string{"valkey.keyPrefix="}, "/valkey/keyPrefix"},
		"TLS turned off in words":      {[]string{"valkey.tls.enabled=off"}, "/valkey/tls/enabled"},
		"TLS that is not checked":      {[]string{"valkey.tls.insecureSkipVerify=true"}, "insecureSkipVerify"},
		"a CA without TLS": {[]string{"valkey.address=valkey:6379", "valkey.auth.secretName=valkey", "valkey.tls.enabled=false",
			"valkey.tls.caConfigMap.name=ca"}, "of no use with valkey.tls.enabled=false"},
		"a webhook without Valkey": {[]string{"tokenWebhook.enabled=true", "tokenWebhook.tls.secretName=a", "tokenWebhook.clientCAConfigMap.name=b"},
			"tokenWebhook.enabled needs valkey.address"},
		"a webhook without a certificate":  {append(slices.Clone(withWebhook), "tokenWebhook.tls.secretName="), "needs tokenWebhook.tls.secretName"},
		"a webhook without a client CA":    {append(slices.Clone(withWebhook), "tokenWebhook.clientCAConfigMap.name="), "tokenWebhook.clientCAConfigMap.name"},
		"a lifetime without a unit":        {append(slices.Clone(withWebhook), "tokenWebhook.tokenLifetime=24"), "/tokenWebhook/tokenLifetime"},
		"a webhook's address that is none": {append(slices.Clone(withWebhook), "tokenWebhook.service.clusterIP=none"), "/tokenWebhook/service/clusterIP"},
		"a headless webhook at a node port": {append(slices.Clone(withWebhook), "tokenWebhook.service.clusterIP=None", "tokenWebhook.service.type=NodePort"),
			"clusterIP None cannot be a NodePort"},
		"a headless webhook behind a load balancer": {append(slices.Clone(withWebhook), "tokenWebhook.service.clusterIP=None", "tokenWebhook.service.type=LoadBalancer"),
			"clusterIP None cannot be a LoadBalancer"},
		"a lifetime of nothing":             {append(slices.Clone(withWebhook), "tokenWebhook.tokenLifetime=0s"), "tokenLifetime must be a minute at least"},
		"a lifetime under a minute":         {append(slices.Clone(withWebhook), "tokenWebhook.tokenLifetime=59s"), "tokenLifetime must be a minute at least"},
		"a lifetime in milliseconds":        {append(slices.Clone(withWebhook), "tokenWebhook.tokenLifetime=0h0m900ms"), "tokenLifetime must be a minute at least"},
		"calls without a certificate":       {append(slices.Clone(withCalls), "recheck.calls.tls.secretName="), "recheck.calls.tls.secretName"},
		"calls without a client CA":         {append(slices.Clone(withCalls), "recheck.calls.clientCAConfigMap.name="), "recheck.calls.clientCAConfigMap.name"},
		"calls with the webhook's CA":       {slices.Concat(withWebhook, withCalls, []string{"recheck.calls.clientCAConfigMap.name=api-servers"}), "recheck.calls.clientCAConfigMap"},
		"calls' misspelt key":               {append(slices.Clone(withCalls), "recheck.calls.clientCA=x"), "clientCA"},
		"a webhook's misspelt key":          {append(slices.Clone(withWebhook), "tokenWebhook.clientCA=x"), "clientCA"},
		"no replicas":                       {[]string{"replicaCount=0"}, "/replicaCount"},
		"fewer than no replicas":            {[]string{"replicaCount=-1"}, "/replicaCount"},
		"a number of replicas in words":     {[]string{"replicaCount=two"}, "/replicaCount"},
		"several replicas without a Valkey": {[]string{"replicaCount=2"}, "replicaCount 2 needs valkey.address"},
		"a misspelt budget":                 {[]string{"podDisruptionBudget.enable=false"}, "enable"},
		"a spread that is no list":          {[]string{"topologySpreadConstraints=none"}, "/topologySpreadConstraints"},
		"another port on the Service":       {[]string{"service.ports[0].port=9999"}, "ports"},
		"plain HTTP open to anyone":         {[]string{"networkPolicy.from=null"}, "networkPolicy.from must name the ingress"},
		"an account named by no one":        {[]string{"serviceAccount.create=false"}, "/serviceAccount"},
		"the pod's account as the shared identity": {
			[]string{"sharedWatches.resources={configmaps}", "sharedWatches.serviceAccount.name=krm-foyer"},
			"must not be the pod's own service account",
		},
		"the pod's own named account as the shared identity": {
			[]string{"sharedWatches.resources={configmaps}", "serviceAccount.create=false", "serviceAccount.name=app",
				"sharedWatches.serviceAccount.create=false", "sharedWatches.serviceAccount.name=app"},
			"must not be the pod's own service account",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			out, err := helmTemplate(t, nil, tc.set...)
			if err == nil {
				t.Fatalf("rendered:\n%s", out)
			}
			if !strings.Contains(string(out), tc.want) {
				t.Fatalf("want an error naming %q, got:\n%s", tc.want, out)
			}
		})
	}
}

// krm-foyer never sends a request as its pod (docs/design.md): every request carries
// the user's token, or the shared-watch identity's. The chart is where that could quietly
// stop being true, by mounting the pod's token or granting its account something. This
// renders the chart with every grant it can make and looks for a way to the pod's
// account: a binding, a mounted token, or a shared-watch token that is the pod's own.
func TestChartGivesThePodsAccountNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		set []string
		// sharedToken is the Secret the shared-watch token must come from; empty
		// when no token may be mounted at all.
		sharedToken string
	}{
		"defaults":       {nil, ""},
		"shared watches": {[]string{"sharedWatches.resources={notes.hello.krm-foyer.example,configmaps}"}, "krm-foyer-shared-token"},
		"namespaced shared watches": {[]string{"sharedWatches.resources=null",
			"sharedWatches.namespacedResources.voter={rolebindings.rbac.authorization.k8s.io}"}, "krm-foyer-shared-token"},
		"an account it brings": {[]string{"serviceAccount.create=false", "serviceAccount.name=app",
			"sharedWatches.resources={configmaps}"}, "krm-foyer-shared-token"},
		"a shared account it brings": {[]string{"sharedWatches.resources={configmaps}",
			"sharedWatches.serviceAccount.create=false", "sharedWatches.serviceAccount.name=watcher"}, "watcher-token"},
		"several replicas": {append(slices.Clone(withValkey), "replicaCount=3", "sharedWatches.resources={configmaps}"), "krm-foyer-shared-token"},
	} {
		t.Run(name, func(t *testing.T) {
			r := render(t, nil, tc.set...)
			pod := r.deployment.Spec.Template.Spec
			account := pod.ServiceAccountName
			if account == "" || account == "default" {
				t.Fatalf("the pod runs as %q", account)
			}
			if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
				t.Fatal("the pod mounts its account's token")
			}
			for _, sa := range r.serviceAccounts {
				if sa.AutomountServiceAccountToken == nil || *sa.AutomountServiceAccountToken {
					t.Fatalf("service account %s mounts its token by default", sa.Name)
				}
			}
			// The only token mounted is the shared-watch identity's, from its own Secret.
			var tokens []string
			for _, v := range pod.Volumes {
				if v.Projected != nil {
					t.Fatalf("volume %s is projected, which can only carry the pod's own token", v.Name)
				}
				if v.Secret != nil && slices.ContainsFunc(v.Secret.Items, func(k corev1.KeyToPath) bool { return k.Key == "token" }) {
					tokens = append(tokens, v.Secret.SecretName)
				}
			}
			if want := []string{tc.sharedToken}; tc.sharedToken == "" && len(tokens) > 0 ||
				tc.sharedToken != "" && !slices.Equal(tokens, want) {
				t.Fatalf("tokens mounted from %q, want %q", tokens, tc.sharedToken)
			}
			for _, s := range r.secrets {
				if s.Annotations[corev1.ServiceAccountNameKey] == account {
					t.Fatalf("Secret %s holds the pod's own token", s.Name)
				}
			}
			for _, b := range r.bindings {
				for _, s := range b.Subjects {
					if s.Name == account {
						t.Fatalf("%s binds the pod's account to %s", b.Name, b.RoleRef.Name)
					}
				}
			}
			for _, b := range r.roleBindings {
				for _, s := range b.Subjects {
					if s.Name == account {
						t.Fatalf("%s in %s binds the pod's account to %s", b.Name, b.Namespace, b.RoleRef.Name)
					}
				}
			}
		})
	}
}

// The shared-watch identity sees what every user of a shared resource might, so the
// chart grants it the least that works (docs/watches.md): list and watch on exactly the
// resources named, and asking the API server about users.
func TestChartGrantsTheSharedIdentityOnlyWhatItNeeds(t *testing.T) {
	r := render(t, nil, "sharedWatches.resources={notes.hello.krm-foyer.example,configmaps,deployments.apps}")
	if len(r.clusterRoles) != 2 {
		t.Fatalf("%d ClusterRoles, want 2", len(r.clusterRoles))
	}
	want := []rbacv1.PolicyRule{
		{APIGroups: []string{"hello.krm-foyer.example"}, Resources: []string{"notes"}, Verbs: []string{"list", "watch"}},
		{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"list", "watch"}},
		{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"list", "watch"}},
	}
	got := r.clusterRoles[0].Rules
	reviews := r.clusterRoles[1].Rules
	if len(reviews) != 1 || !slices.Equal(reviews[0].APIGroups, []string{"authorization.k8s.io"}) ||
		!slices.Equal(reviews[0].Resources, []string{"subjectaccessreviews"}) || !slices.Equal(reviews[0].Verbs, []string{"create"}) ||
		len(reviews[0].ResourceNames) > 0 || len(reviews[0].NonResourceURLs) > 0 {
		t.Fatalf("the reviews role is %+v", reviews)
	}
	if len(got) != len(want) {
		t.Fatalf("rules %+v", got)
	}
	for i := range want {
		if !slices.Equal(got[i].APIGroups, want[i].APIGroups) || !slices.Equal(got[i].Resources, want[i].Resources) ||
			!slices.Equal(got[i].Verbs, want[i].Verbs) || len(got[i].ResourceNames) > 0 || len(got[i].NonResourceURLs) > 0 {
			t.Fatalf("rule %d is %+v, want %+v", i, got[i], want[i])
		}
	}
	roles := map[string]bool{}
	for _, b := range r.bindings {
		if len(b.Subjects) != 1 || b.Subjects[0].Name != "krm-foyer-shared" || b.Subjects[0].Namespace != "krm-foyer" {
			t.Fatalf("%s binds %+v", b.Name, b.Subjects)
		}
		roles[b.RoleRef.Name] = true
	}
	if len(roles) != 2 || !roles[r.clusterRoles[0].Name] || !roles[r.clusterRoles[1].Name] {
		t.Fatalf("the shared identity is bound to %v", roles)
	}
}

// A resource shared in some namespaces is granted there alone: a Role and a
// RoleBinding in each, and no ClusterRole that lets the identity list or watch it
// anywhere else. RoleBindings are why this exists: a ClusterRole for them would let
// the identity read every grant in the cluster. krm-foyer is told the same
// namespaces, so it sends no stream elsewhere to the identity.
func TestChartGrantsANamespacedResourceInItsNamespacesAlone(t *testing.T) {
	r := render(t, nil, "sharedWatches.resources={configmaps}",
		"sharedWatches.namespacedResources.voter={rolebindings.rbac.authorization.k8s.io}",
		"sharedWatches.namespacedResources.team={rolebindings.rbac.authorization.k8s.io,notes.hello.krm-foyer.example}")
	for _, cr := range r.clusterRoles {
		for _, rule := range cr.Rules {
			if slices.Contains(rule.Resources, "rolebindings") || slices.Contains(rule.Resources, "notes") {
				t.Fatalf("ClusterRole %s grants %+v cluster-wide", cr.Name, rule)
			}
		}
	}
	want := map[string][]rbacv1.PolicyRule{
		"team": {
			{APIGroups: []string{"rbac.authorization.k8s.io"}, Resources: []string{"rolebindings"}, Verbs: []string{"list", "watch"}},
			{APIGroups: []string{"hello.krm-foyer.example"}, Resources: []string{"notes"}, Verbs: []string{"list", "watch"}},
		},
		"voter": {
			{APIGroups: []string{"rbac.authorization.k8s.io"}, Resources: []string{"rolebindings"}, Verbs: []string{"list", "watch"}},
		},
	}
	if len(r.roles) != len(want) {
		t.Fatalf("%d Roles, want %d", len(r.roles), len(want))
	}
	for _, role := range r.roles {
		rules, ok := want[role.Namespace]
		if !ok || len(role.Rules) != len(rules) {
			t.Fatalf("Role %s in %q has %+v", role.Name, role.Namespace, role.Rules)
		}
		for i := range rules {
			got := role.Rules[i]
			if !slices.Equal(got.APIGroups, rules[i].APIGroups) || !slices.Equal(got.Resources, rules[i].Resources) ||
				!slices.Equal(got.Verbs, rules[i].Verbs) || len(got.ResourceNames) > 0 || len(got.NonResourceURLs) > 0 {
				t.Fatalf("Role in %s, rule %d is %+v, want %+v", role.Namespace, i, got, rules[i])
			}
		}
	}
	bound := map[string]bool{}
	for _, b := range r.roleBindings {
		if len(b.Subjects) != 1 || b.Subjects[0].Name != "krm-foyer-shared" || b.Subjects[0].Namespace != "krm-foyer" ||
			b.RoleRef.Kind != "Role" || b.RoleRef.Name != "krm-foyer-shared-watches" {
			t.Fatalf("RoleBinding %s in %s binds %+v to %+v", b.Name, b.Namespace, b.Subjects, b.RoleRef)
		}
		bound[b.Namespace] = true
	}
	if !bound["voter"] || !bound["team"] || len(bound) != 2 {
		t.Fatalf("RoleBindings in %v", bound)
	}

	sh := parseRendered(t, r).login.shared
	if len(sh.Resources) != 1 || len(sh.NamespacedResources) != 2 {
		t.Fatalf("shared %+v", sh)
	}
	namespaces := map[string][]string{}
	for _, nr := range sh.NamespacedResources {
		namespaces[nr.Resource] = nr.Namespaces
	}
	if !slices.Equal(namespaces["rolebindings"], []string{"team", "voter"}) || !slices.Equal(namespaces["notes"], []string{"team"}) {
		t.Fatalf("krm-foyer is told %v", namespaces)
	}

	// Without a cluster-wide resource there is no cluster-wide watch grant at all.
	only := render(t, nil, "sharedWatches.resources=null",
		"sharedWatches.namespacedResources.voter={rolebindings.rbac.authorization.k8s.io}")
	if len(only.clusterRoles) != 1 || only.clusterRoles[0].Name != "krm-foyer-shared-subject-access-reviews" {
		t.Fatalf("ClusterRoles %+v, want the reviews one alone", only.clusterRoles)
	}
}

// With plain HTTP, the hop from the ingress carries session cookies, so only the
// ingress may reach the origin port (docs/ingress.md); the chart refuses to render
// without it being named. With TLS the origin is open, and metrics are open unless
// limited. No other port is admitted. A policy holds only for the pods it selects, and not for
// what is open on the node's own network, so that is checked along with it.
func TestChartAdmitsOnlyTheIngress(t *testing.T) {
	type rule struct {
		port int32
		from string // as JSON; null is everybody
	}
	const ingress = `[{"namespaceSelector":{"matchLabels":{"role":"ingress"}}}]`
	for name, tc := range map[string]struct {
		set  []string
		want []rule
	}{
		"plain HTTP":           {nil, []rule{{8080, ingress}, {9090, "null"}}},
		"TLS":                  {[]string{"tls.secretName=tls", "networkPolicy.from=null"}, []rule{{8443, "null"}, {9090, "null"}}},
		"metrics limited":      {[]string{"networkPolicy.metricsFrom[0].podSelector.matchLabels.app=prometheus"}, []rule{{8080, ingress}, {9090, `[{"podSelector":{"matchLabels":{"app":"prometheus"}}}]`}}},
		"metrics off":          {[]string{"metrics.enabled=false"}, []rule{{8080, ingress}}},
		"a token webhook":      {withWebhook, []rule{{8080, ingress}, {9090, "null"}, {8444, "null"}}},
		"a limited webhook":    {append(slices.Clone(withWebhook), "networkPolicy.webhookFrom[0].ipBlock.cidr=10.0.0.0/24"), []rule{{8080, ingress}, {9090, "null"}, {8444, `[{"ipBlock":{"cidr":"10.0.0.0/24"}}]`}}},
		"calls":                {withCalls, []rule{{8080, ingress}, {9090, "null"}, {8445, "null"}}},
		"limited calls":        {append(slices.Clone(withCalls), "networkPolicy.recheckFrom[0].podSelector.matchLabels.app=operator"), []rule{{8080, ingress}, {9090, "null"}, {8445, `[{"podSelector":{"matchLabels":{"app":"operator"}}}]`}}},
		"two replicas":         {append(slices.Clone(withValkey), "replicaCount=2"), []rule{{8080, ingress}, {9090, "null"}}},
		"other names":          {[]string{"nameOverride=gate", "fullnameOverride=edge"}, []rule{{8080, ingress}, {9090, "null"}}},
		"turned off with TLS":  {[]string{"tls.secretName=tls", "networkPolicy.enabled=false"}, nil},
		"turned off, explicit": {[]string{"networkPolicy.from=null", "networkPolicy.enabled=false"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			r := render(t, nil, tc.set...)
			if r.deployment.Spec.Template.Spec.HostNetwork {
				t.Error("the pods are on the node's network, where no policy holds")
			}
			if c := r.deployment.Spec.Template.Spec.InitContainers; len(c) != 0 {
				t.Errorf("init containers %+v, which nothing here looks at", c)
			}
			for _, p := range r.container(t).Ports {
				if p.HostPort != 0 {
					t.Errorf("port %d is open on the node", p.ContainerPort)
				}
			}
			if tc.want == nil {
				if len(r.networkPolicies) != 0 {
					t.Fatalf("%d NetworkPolicies, want none", len(r.networkPolicies))
				}
				return
			}
			if len(r.networkPolicies) != 1 {
				t.Fatalf("%d NetworkPolicies, want 1", len(r.networkPolicies))
			}
			if ns := r.networkPolicies[0].Namespace; ns != r.deployment.Namespace {
				t.Fatalf("the policy is in namespace %q, and the pods in %q", ns, r.deployment.Namespace)
			}
			p := r.networkPolicies[0].Spec
			if !slices.Equal(p.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}) {
				t.Fatalf("policy %+v", p)
			}
			own := r.deployment.Spec.Template.Labels
			if len(own) == 0 || !maps.Equal(p.PodSelector.MatchLabels, own) || len(p.PodSelector.MatchExpressions) > 0 {
				t.Fatalf("the policy is for %+v, and the pods are labelled %v", p.PodSelector, own)
			}
			var got []rule
			for _, in := range p.Ingress {
				if len(in.Ports) != 1 {
					t.Fatalf("a rule with ports %+v", in.Ports)
				}
				port := in.Ports[0]
				if port.Port == nil || port.Port.Type != intstr.Int || port.EndPort != nil {
					t.Fatalf("a rule for more than one port, or for a named one: %+v", port)
				}
				from, err := json.Marshal(in.From)
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, rule{port.Port.IntVal, string(from)})
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("admits %+v, want %+v", got, tc.want)
			}
		})
	}
}

// Without a Valkey the pod is stopped before its successor starts: two pods side by side
// would leave the streams of a logout at one of them open at the other. And one pod needs
// nothing of what several need.
func TestChartWithOneReplica(t *testing.T) {
	for name, set := range map[string][]string{
		"by default": nil,
		"asked for":  {"replicaCount=1", "podDisruptionBudget.enabled=true"},
		// helm upgrade --reuse-values, from a chart that did not have them
		"without the values": {"replicaCount=null", "podDisruptionBudget=null", "topologySpreadConstraints=null", "valkey=null"},
	} {
		t.Run(name, func(t *testing.T) {
			r := render(t, nil, set...)
			if n := orZero(r.deployment.Spec.Replicas); n != 1 {
				t.Errorf("replicas %d, want 1", n)
			}
			if s := r.deployment.Spec.Strategy; s.Type != appsv1.RecreateDeploymentStrategyType || s.RollingUpdate != nil {
				t.Errorf("strategy %+v, want Recreate", s)
			}
			if l := r.container(t).Lifecycle; l != nil {
				t.Errorf("lifecycle %+v", l)
			}
			wantAlone(t, r)
		})
	}
	t.Run("with a Valkey", func(t *testing.T) {
		r := render(t, nil, withValkey...)
		if n := orZero(r.deployment.Spec.Replicas); n != 1 {
			t.Errorf("replicas %d, want 1", n)
		}
		wantRolling(t, r)
		wantAlone(t, r)
	})
}

// wantAlone checks that nothing is there that only several pods need.
func wantAlone(t *testing.T, r rendered) {
	t.Helper()
	if len(r.budgets) != 0 {
		t.Errorf("a disruption budget, which would stop every drain: %+v", r.budgets)
	}
	if c := r.deployment.Spec.Template.Spec.TopologySpreadConstraints; len(c) != 0 {
		t.Errorf("spread %+v", c)
	}
}

// wantRolling checks that a new pod is ready before an old one stops, which serves on for 10
// seconds and then has krm-foyer's own 25 to stop in.
func wantRolling(t *testing.T, r rendered) {
	t.Helper()
	s := r.deployment.Spec.Strategy
	if u := s.RollingUpdate; s.Type != appsv1.RollingUpdateDeploymentStrategyType || u == nil ||
		u.MaxUnavailable == nil || *u.MaxUnavailable != intstr.FromInt32(0) ||
		u.MaxSurge == nil || *u.MaxSurge != intstr.FromInt32(1) {
		t.Errorf("strategy %+v, want RollingUpdate with maxUnavailable 0 and maxSurge 1", s)
	}
	const sleep = 10
	if l := r.container(t).Lifecycle; l == nil || l.PreStop == nil || l.PreStop.Sleep == nil || l.PreStop.Sleep.Seconds != sleep {
		t.Errorf("lifecycle %+v, want preStop to sleep %d seconds", l, sleep)
	}
	const stops = shutdownDrain + shutdownTimeout // at most, the last logouts included
	if g := orZero(r.deployment.Spec.Template.Spec.TerminationGracePeriodSeconds); g != 45 || time.Duration(g-sleep)*time.Second <= stops {
		t.Errorf("grace period %d, want 45: more than the sleep and krm-foyer's own %v", g, stops)
	}
	if p := r.container(t).ReadinessProbe; p == nil || p.HTTPGet == nil || p.HTTPGet.Path != "/readyz" {
		t.Errorf("readiness %+v: the rollout waits for this, and /readyz says that a login can work", p)
	}
}

// Two or more roll like one with a Valkey does. A drain takes one pod at a time, and the
// pods prefer different nodes.
func TestChartWithSeveralReplicas(t *testing.T) {
	for _, n := range []string{"2", "20"} {
		t.Run(n, func(t *testing.T) {
			r := render(t, nil, append(slices.Clone(withValkey), "replicaCount="+n)...)
			wantRolling(t, r)
			d := r.deployment.Spec
			if got := orZero(d.Replicas); strconv.Itoa(int(got)) != n {
				t.Errorf("replicas %d, want %s", got, n)
			}
			pod := d.Template.Spec
			if len(r.budgets) != 1 {
				t.Fatalf("%d disruption budgets, want 1", len(r.budgets))
			}
			if b := r.budgets[0].Spec; b.MinAvailable != nil || b.MaxUnavailable == nil || *b.MaxUnavailable != intstr.FromInt32(1) ||
				!maps.Equal(b.Selector.MatchLabels, d.Selector.MatchLabels) || len(b.Selector.MatchExpressions) > 0 {
				t.Errorf("budget %+v, want one pod of these at a time", b)
			}
			if len(pod.TopologySpreadConstraints) != 1 {
				t.Fatalf("spread %+v, want one constraint", pod.TopologySpreadConstraints)
			}
			// Of the same version: in a rollout the old pods would count as well.
			if c := pod.TopologySpreadConstraints[0]; !slices.Equal(c.MatchLabelKeys, []string{"pod-template-hash"}) {
				t.Errorf("spread %+v counts pods of every version", c)
			}
			if c := pod.TopologySpreadConstraints[0]; c.TopologyKey != corev1.LabelHostname || c.MaxSkew != 1 ||
				c.WhenUnsatisfiable != corev1.ScheduleAnyway || c.LabelSelector == nil ||
				!maps.Equal(c.LabelSelector.MatchLabels, d.Selector.MatchLabels) {
				t.Errorf("spread %+v, want to prefer different nodes", c)
			}
		})
	}
	t.Run("without a budget", func(t *testing.T) {
		if r := renderSeveral(t, "podDisruptionBudget.enabled=false"); len(r.budgets) != 0 {
			t.Fatalf("budgets %+v", r.budgets)
		}
	})
	// helm upgrade --reuse-values, from a chart that did not have them
	t.Run("without the values", func(t *testing.T) {
		if r := renderSeveral(t, "podDisruptionBudget=null", "topologySpreadConstraints=null"); len(r.budgets) != 1 {
			t.Fatalf("budgets %+v, want one", r.budgets)
		}
	})
	t.Run("without a spread", func(t *testing.T) {
		if c := renderSeveral(t, "topologySpreadConstraints=null").deployment.Spec.Template.Spec.TopologySpreadConstraints; len(c) != 0 {
			t.Fatalf("spread %+v", c)
		}
	})
	t.Run("a spread of one's own", func(t *testing.T) {
		values := filepath.Join(t.TempDir(), "values.yaml")
		if err := os.WriteFile(values, []byte(`
replicaCount: 2
valkey: {address: "valkey:6379", auth: {secretName: valkey}}
topologySpreadConstraints:
  - {maxSkew: 1, topologyKey: topology.kubernetes.io/zone, whenUnsatisfiable: DoNotSchedule}
  - {maxSkew: 2, topologyKey: rack, whenUnsatisfiable: ScheduleAnyway, labelSelector: {matchLabels: {tier: edge}}}
`), 0o600); err != nil {
			t.Fatal(err)
		}
		r := render(t, []string{values})
		c := r.deployment.Spec.Template.Spec.TopologySpreadConstraints
		if len(c) != 2 || c[0].TopologyKey != corev1.LabelTopologyZone || c[0].WhenUnsatisfiable != corev1.DoNotSchedule ||
			!maps.Equal(c[0].LabelSelector.MatchLabels, r.deployment.Spec.Selector.MatchLabels) ||
			!maps.Equal(c[1].LabelSelector.MatchLabels, map[string]string{"tier": "edge"}) {
			t.Fatalf("spread %+v", c)
		}
	})
}

// A number of replicas that is not a whole one comes from a values file as a number, which
// --set cannot give.
func TestChartRefusesAFractionOfAReplica(t *testing.T) {
	values := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(values, []byte("replicaCount: 1.5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := helmTemplate(t, []string{values}); err == nil || !strings.Contains(string(out), "/replicaCount") {
		t.Fatalf("want an error naming /replicaCount, got %v:\n%s", err, out)
	}
}

// preStop.sleep is on by default from Kubernetes 1.30. An older API server refuses the
// Deployment for a reason that does not say so; the chart does. Without a Valkey there is no
// need of it.
func TestChartSaysWhichKubernetesARollingUpdateNeeds(t *testing.T) {
	for _, tc := range []struct {
		version string
		set     []string
		refused bool
	}{{"v1.29.9", withValkey, true}, {"v1.29.9", nil, false}, {"v1.30.0", withValkey, false}, {"v1.30.1-gke.5", withValkey, false}} {
		args := []string{"template", "krm-foyer", chartDir, "--kube-version", tc.version}
		for _, s := range append(slices.Clone(chartValues), tc.set...) {
			args = append(args, "--set", s)
		}
		out, err := exec.CommandContext(t.Context(), "helm", args...).CombinedOutput() //nolint:gosec // the test's own arguments
		if refused := err != nil; refused != tc.refused || refused && !strings.Contains(string(out), "needs Kubernetes 1.30") {
			t.Errorf("%q on %s: refused is %v, want %v\n%s", tc.set, tc.version, refused, tc.refused, out)
		}
	}
}

// Two releases in one namespace keep to themselves: every selector has the release's name.
func TestChartSelectsItsOwnPods(t *testing.T) {
	out, err := helmTemplateAs(t, "shop", "team-a", nil, append(slices.Clone(withValkey), "replicaCount=2")...)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	r := parseManifests(t, out)
	selectors := map[string]map[string]string{
		"the Deployment": r.deployment.Spec.Selector.MatchLabels, "the pods": r.deployment.Spec.Template.Labels,
	}
	for _, s := range r.services {
		selectors["Service "+s.Name] = s.Spec.Selector
	}
	for _, c := range r.deployment.Spec.Template.Spec.TopologySpreadConstraints {
		selectors["the spread"] = c.LabelSelector.MatchLabels
	}
	for _, b := range r.budgets {
		selectors["the budget"] = b.Spec.Selector.MatchLabels
	}
	for _, p := range r.networkPolicies {
		selectors["the policy"] = p.Spec.PodSelector.MatchLabels
	}
	if len(selectors) != 7 {
		t.Errorf("%d selectors, want 7: %v", len(selectors), selectors)
	}
	for what, labels := range selectors {
		if labels["app.kubernetes.io/instance"] != "shop" {
			t.Errorf("%s: %v, want those of the release shop", what, labels)
		}
	}
}
