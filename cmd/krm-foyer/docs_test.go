package main

import (
	"os"
	"regexp"
	"testing"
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
