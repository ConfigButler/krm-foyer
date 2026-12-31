package main

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// installDocs are the documents that tell a reader how to install the chart.
var installDocs = []string{"../../README.md", chartDir + "/README.md"}

var (
	bashBlock     = regexp.MustCompile("(?s)```bash\n(.*?)```")
	createsSecret = regexp.MustCompile(`create secret (?:generic|tls) (\S+)`)
	// release is what a reader puts in place of <release>: this chart, unpublished.
	release = regexp.MustCompile(`oci://\S+ --version <release>`)
)

// The commands the documents give are the ones a reader pastes, so they are run here as
// written: the values they set must pass the chart's schema, and every Secret the pod
// mounts must be one the same commands created.
func TestDocumentedInstallsWork(t *testing.T) {
	for _, doc := range installDocs {
		t.Run(doc, func(t *testing.T) {
			text, err := os.ReadFile(doc) //nolint:gosec // a document of this repository
			if err != nil {
				t.Fatal(err)
			}
			installs := 0
			for _, m := range bashBlock.FindAllStringSubmatch(string(text), -1) {
				block := strings.ReplaceAll(m[1], "\\\n", " ")
				created := map[string]bool{}
				for _, s := range createsSecret.FindAllStringSubmatch(block, -1) {
					created[s[1]] = true
				}
				for _, line := range strings.Split(block, "\n") {
					if !strings.HasPrefix(line, "helm install ") {
						continue
					}
					installs++
					if !release.MatchString(line) {
						t.Fatalf("not an install of a release: %s", line)
					}
					checkInstall(t, release.ReplaceAllString(line, chartDir), created)
				}
			}
			if installs == 0 {
				t.Fatal("no helm install found: the document or this test changed")
			}
		})
	}
}

// checkInstall renders what a `helm install` line would install.
func checkInstall(t *testing.T, line string, created map[string]bool) {
	t.Helper()
	args := append([]string{"template"}, strings.Fields(line)[2:]...)
	out, err := exec.CommandContext(t.Context(), "helm", args...).CombinedOutput() //nolint:gosec // from this repository's documents
	if err != nil {
		t.Fatalf("helm refuses the documented install: %v\n%s", err, out)
	}
	r := parseManifests(t, out)
	for _, v := range r.deployment.Spec.Template.Spec.Volumes {
		if v.Secret != nil && !created[v.Secret.SecretName] {
			t.Errorf("the pod mounts the Secret %s, which the commands never create", v.Secret.SecretName)
		}
	}
}
