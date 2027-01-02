package auth

import (
	"encoding/json"
	"io/fs"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/pages"
)

// The types a page in TypeScript gets are what krm-foyer answers: each field, its type, and whether
// it can be missing. What the browser helper makes of it is compared in
// internal/pages/foyer.types.test.js.
func TestTypesAreWhatIsAnswered(t *testing.T) {
	// The least that a session can say: the token has no claim that may be left out.
	h := newHarness(t)
	h.issuer.mu.Lock()
	h.issuer.tamper = func(claims map[string]any) {
		for _, name := range []string{"email", "email_verified", "name", "groups"} {
			delete(claims, name)
		}
	}
	h.issuer.mu.Unlock()
	b := h.browser()
	b.login(alice, "/")
	signedIn := b.get("/auth/session").body

	types, err := fs.ReadFile(pages.Assets(), "foyer.d.ts")
	if err != nil {
		t.Fatal(err)
	}
	for name, answer := range map[string]struct {
		of    any
		least string
	}{
		"SignedIn":     {sessionState{}, signedIn},
		"OpenSessions": {openSessions{}, zero(t, openSessions{})},
		"OpenSession":  {openSession{}, zero(t, openSession{})},
		"OpenClient":   {openClient{}, zero(t, openClient{})},
	} {
		var least map[string]any
		if err := json.Unmarshal([]byte(answer.least), &least); err != nil || len(least) == 0 {
			t.Fatalf("%s: %v in %s", name, err, answer.least)
		}
		var answered []string
		for field := range reflect.TypeOf(answer.of).Fields() {
			tag, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			of := typeScript(t, field.Type)
			if tag == "authenticated" {
				of = "true" // the other is SignedOut
			}
			if _, always := least[tag]; !always {
				tag += "?"
			}
			answered = append(answered, tag+": "+of)
		}
		body := regexp.MustCompile(`(?s)export interface ` + name + ` \{\n(.*?)\n\}`).FindSubmatch(types)
		if body == nil {
			t.Fatalf("foyer.d.ts has no interface %s", name)
		}
		var declared []string
		for _, m := range regexp.MustCompile(`(?m)^  (\w+\??: .*);$`).FindAllSubmatch(body[1], -1) {
			declared = append(declared, string(m[1]))
		}
		slices.Sort(answered)
		slices.Sort(declared)
		if !slices.Equal(answered, declared) {
			t.Errorf("%s has\n%s\nin foyer.d.ts, and krm-foyer answers\n%s", name, strings.Join(declared, "\n"), strings.Join(answered, "\n"))
		}
	}
}

func zero(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// typeScript is what of is in JSON, in TypeScript's words.
func typeScript(t *testing.T, of reflect.Type) string {
	t.Helper()
	switch {
	case of.Kind() == reflect.Pointer:
		return typeScript(t, of.Elem())
	case of == reflect.TypeFor[time.Time](), of.Kind() == reflect.String:
		return "string"
	case of.Kind() == reflect.Bool:
		return "boolean"
	case of.Kind() == reflect.Slice:
		return typeScript(t, of.Elem()) + "[]"
	case of.Kind() == reflect.Struct:
		return strings.ToUpper(of.Name()[:1]) + of.Name()[1:]
	}
	t.Fatalf("what is %v in TypeScript?", of)
	return ""
}
