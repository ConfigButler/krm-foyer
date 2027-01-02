package main

import (
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// docs/ingress.md names the versions krm-foyer is tested with. They are the e2e fixture's pins,
// so a bump of one that leaves the document behind fails here.
func TestIngressVersionsAreTheFixtures(t *testing.T) {
	read := func(path string) string {
		t.Helper()
		b, err := os.ReadFile(path) //nolint:gosec // the paths below
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	doc := read("../../docs/ingress.md")
	const cluster = "../../test/e2e/cluster/"
	for _, tc := range []struct{ name, documented, file, pinned string }{
		{"Envoy Gateway", `Envoy Gateway (\d+\.\d+\.\d+) \|`, cluster + "install-envoy-gateway.sh", `envoyproxy/gateway:v(\d+\.\d+\.\d+)@`},
		{"Traefik", `\| Traefik (\d+\.\d+\.\d+) \|`, cluster + "traefik-values.yaml", `versionOverride: v(\d+\.\d+\.\d+)`},
		{"nginx", `\| nginx (\d+\.\d+\.\d+), `, cluster + "front-door.sh", `NGINX_IMAGE="nginx:(\d+\.\d+\.\d+)-`},
		{"Kubernetes", `Kubernetes (\d+\.\d+\.\d+) \(k3s\)`, cluster + "start-cluster.sh", `rancher/k3s:v(\d+\.\d+\.\d+)-`},
	} {
		documented := regexp.MustCompile(tc.documented).FindStringSubmatch(doc)
		pinned := regexp.MustCompile(tc.pinned).FindStringSubmatch(read(tc.file))
		if documented == nil || pinned == nil {
			t.Errorf("%s: no version found: documented %v, pinned in %s %v", tc.name, documented, tc.file, pinned)
			continue
		}
		if documented[1] != pinned[1] {
			t.Errorf("%s: docs/ingress.md says %s, %s pins %s", tc.name, documented[1], tc.file, pinned[1])
		}
	}
}

// docs/integration.md names krm-stream's version in this krm-foyer, and the oldest browser
// library the e2e suite runs. Pages are pinned by what it says.
func TestKrmStreamVersionsAreTheOnesUsed(t *testing.T) {
	find := func(path, pattern string) []string {
		t.Helper()
		b, err := os.ReadFile(path) //nolint:gosec // the paths below
		if err != nil {
			t.Fatal(err)
		}
		m := regexp.MustCompile(pattern).FindStringSubmatch(string(b))
		if m == nil {
			t.Fatalf("%s: nothing matches %s", path, pattern)
		}
		return m[1:]
	}
	const version = `(\d+\.\d+\.\d+)`
	documented := find("../../docs/integration.md", `(?m)^\| `+version+` \| `+version+` \|$`)
	inside := find("../../go.mod", `krm-stream/gateway v`+version+`\n`)[0]
	oldest := find("../../Taskfile.yml", `KRM_STREAM_OLDEST_VERSION: `+version+`\n`)[0]
	if documented[0] != inside || documented[1] != oldest {
		t.Errorf("docs/integration.md says %v; go.mod has %s, Taskfile.yml %s", documented, inside, oldest)
	}
	// What the suite serves is that version, and not only what Taskfile.yml calls it.
	if served := find("../../test/e2e/cluster/oldest-client/krm-stream.js", `var VERSION = "`+version+`"`)[0]; served != oldest {
		t.Errorf("the suite's oldest client is %s, Taskfile.yml says %s", served, oldest)
	}
}

// docs/token-webhook.md shows what an API server and a kcp have to be told. The e2e suite runs
// with the fixture's files, so the document has to say the same.
func TestTokenWebhookDocumentIsWhatIsTested(t *testing.T) {
	const cluster = "../../test/e2e/cluster/"
	read := func(path string) string {
		t.Helper()
		b, err := os.ReadFile(path) //nolint:gosec // the paths below
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	doc := read("../../docs/token-webhook.md")
	// documented is the one YAML block of the document that has what in it.
	documented := func(what string, into any) {
		t.Helper()
		found := 0
		for _, block := range regexp.MustCompile("(?s)```yaml\n(.*?)```").FindAllStringSubmatch(doc, -1) {
			if strings.Contains(block[1], what) {
				found++
				if err := yaml.Unmarshal([]byte(block[1]), into); err != nil {
					t.Fatalf("%s: %v", what, err)
				}
			}
		}
		if found != 1 {
			t.Fatalf("%d YAML blocks with %q, want 1", found, what)
		}
	}
	type extra struct{ Key, ValueExpression string }
	type rule struct{ Expression, Message string }
	type issuer struct {
		ClaimMappings        struct{ Extra []extra }
		ClaimValidationRules []rule
	}
	tokenKeys := func(all []extra) []extra {
		return slices.DeleteFunc(all, func(e extra) bool { return !strings.HasPrefix(e.Key, "configbutler.ai/token/") })
	}

	var said issuer
	documented("claimMappings:", &said)
	if len(said.ClaimMappings.Extra) != 4 || len(said.ClaimValidationRules) != 1 {
		t.Fatalf("the document maps %d claims and has %d rules", len(said.ClaimMappings.Extra), len(said.ClaimValidationRules))
	}
	var authentication struct{ JWT []issuer }
	if err := yaml.Unmarshal([]byte(strings.ReplaceAll(read(cluster+"authentication-config.yaml"), "CA_PEM\n", "\n")), &authentication); err != nil {
		t.Fatal(err)
	}
	if got := tokenKeys(authentication.JWT[0].ClaimMappings.Extra); !reflect.DeepEqual(got, said.ClaimMappings.Extra) {
		t.Errorf("the API server of the suite maps\n%+v\nthe document says\n%+v", got, said.ClaimMappings.Extra)
	}
	if !slices.Contains(authentication.JWT[0].ClaimValidationRules, said.ClaimValidationRules[0]) {
		t.Errorf("the API server of the suite has no rule %+v", said.ClaimValidationRules[0])
	}
	// The first workspace type is acme, which the specs use.
	var workspace struct {
		Metadata struct{ Name string }
		Spec     struct{ JWT []issuer }
	}
	acme, _, _ := strings.Cut(strings.ReplaceAll(read(cluster+"kcp/workspaces.yaml"), "FIXTURE_CA_PEM", "-"), "\n---\n")
	if err := yaml.Unmarshal([]byte(acme), &workspace); err != nil {
		t.Fatal(err)
	}
	if got := tokenKeys(workspace.Spec.JWT[0].ClaimMappings.Extra); workspace.Metadata.Name != "acme" || !reflect.DeepEqual(got, said.ClaimMappings.Extra) {
		t.Errorf("the workspace %q of the suite maps\n%+v\nthe document says\n%+v", workspace.Metadata.Name, got, said.ClaimMappings.Extra)
	}
	if !slices.Contains(workspace.Spec.JWT[0].ClaimValidationRules, said.ClaimValidationRules[0]) {
		t.Errorf("the workspace of the suite has no rule %+v", said.ClaimValidationRules[0])
	}

	var order, tested map[string]any
	documented("kind: AuthorizationConfiguration", &order)
	// Only where the file is differs.
	config := strings.ReplaceAll(read(cluster+"webhook-authorization-config.yaml"), "/etc/krm-foyer-e2e/", "/etc/kubernetes/krm-foyer/")
	if err := yaml.Unmarshal([]byte(config), &tested); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(order, tested) {
		t.Errorf("the API server of the suite decides by\n%v\nthe document says\n%v", tested, order)
	}

	var shard struct {
		Spec struct{ Authorization map[string]any }
	}
	documented("configSecretName", &shard)
	given := regexp.MustCompile(`(?m)^kcp_webhook='(.*)'$`).FindStringSubmatch(read(cluster + "webhook.sh"))
	if given == nil {
		t.Fatal("webhook.sh does not say what it gives kcp")
	}
	var authorization map[string]any
	if err := yaml.Unmarshal([]byte(given[1]), &authorization); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(shard.Spec.Authorization, authorization) {
		t.Errorf("the kcp of the suite has\n%v\nthe document says\n%v", authorization, shard.Spec.Authorization)
	}
}
