package auth

import (
	"io/fs"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ConfigButler/krm-foyer/internal/pages"
)

// The types a page in TypeScript gets name what krm-foyer answers: no field less, and none more.
// The rest of them is compared with the browser helper in internal/pages/foyer.types.test.js.
func TestTypesAreWhatIsAnswered(t *testing.T) {
	types, err := fs.ReadFile(pages.Assets(), "foyer.d.ts")
	if err != nil {
		t.Fatal(err)
	}
	for name, answer := range map[string]any{"SignedIn": sessionState{}, "OpenSession": openSession{}} {
		var answered []string
		for field := range reflect.TypeOf(answer).Fields() {
			tag, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			answered = append(answered, tag)
		}
		body := regexp.MustCompile(`(?s)export interface ` + name + ` \{\n(.*?)\n\}`).FindSubmatch(types)
		if body == nil {
			t.Fatalf("foyer.d.ts has no interface %s", name)
		}
		var declared []string
		for _, m := range regexp.MustCompile(`(?m)^  (\w+)\??: `).FindAllSubmatch(body[1], -1) {
			declared = append(declared, string(m[1]))
		}
		slices.Sort(answered)
		slices.Sort(declared)
		if !slices.Equal(answered, declared) {
			t.Errorf("%s has %v in foyer.d.ts, and krm-foyer answers %v", name, declared, answered)
		}
	}
}
