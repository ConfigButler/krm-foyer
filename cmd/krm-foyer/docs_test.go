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
