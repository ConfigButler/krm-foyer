package proxy

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ConfigButler/krm-foyer/internal/interruption"
)

// The page may name its request in the audit log, as any Kubernetes client may: the
// Audit-ID it sends reaches the API server byte for byte, and names nobody.
func TestPassesOnTheAuditID(t *testing.T) {
	for name, http2 := range protocols {
		t.Run(name, func(t *testing.T) {
			for _, id := range []string{
				"0b1f9a4e-5c0e-4c1b-9d0f-2f4c0b1f9a4e",
				"chg-ed-7f3a.2",
				"tenant-acme/save-7f3a:3",
				"chg-" + strings.Repeat("k", 63) + ".12", // gitops-reverser's longest change key
				strings.Repeat("x", 128),
			} {
				api := newAPIServerWith(t, http2, nil)
				f := newFoyer(t, api, credentials{token: userToken})
				resp := f.request(t, http.MethodPost, "/k8s/api/v1/namespaces/team-a/configmaps",
					strings.NewReader("{}"), http.Header{"Audit-Id": {id}})
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("Audit-ID %q: status = %d", id, resp.StatusCode)
				}
				got := api.received()[0].Header
				if v := got.Values("Audit-Id"); !slices.Equal(v, []string{id}) {
					t.Errorf("the API server received Audit-ID %q, want %q", v, id)
				}
				if v := got.Values("Authorization"); !slices.Equal(v, []string{"Bearer " + userToken}) {
					t.Errorf("Authorization = %q, want only the user's token", v)
				}
			}
		})
	}
}

// Without one the API server makes its own: krm-foyer invents none.
func TestInventsNoAuditID(t *testing.T) {
	api := newAPIServer(t, nil)
	f := newFoyer(t, api, credentials{token: userToken})
	f.get(t, "/k8s/api/v1/configmaps")
	if v := api.received()[0].Header.Values("Audit-Id"); len(v) != 0 {
		t.Errorf("the API server received Audit-ID %q, want none", v)
	}
}

// An Audit-ID that is not one plain value is refused before the API server sees the
// request, never dropped: a write that lost its ID would succeed without the link its
// sender relies on. The answer and the log do not repeat it.
func TestRefusesAnUnusableAuditID(t *testing.T) {
	for name, ids := range map[string][]string{
		"repeated":            {"chg-a.1", "chg-b.1"},
		"repeated, identical": {"chg-a.1", "chg-a.1"},
		"empty":               {""},
		"empty, then one":     {"", "chg-a.1"},
		"too long":            {strings.Repeat("x", 129)},
		"a space":             {"chg-a.1 chg-b.1"},
		"a tab":               {"chg-a.1\tb"},
		"not ASCII":           {"chg-\u00e9.1"},
	} {
		t.Run(name, func(t *testing.T) {
			api := newAPIServer(t, nil)
			f := newFoyer(t, api, credentials{token: userToken})
			resp := f.request(t, http.MethodPost, "/k8s/api/v1/namespaces/team-a/configmaps",
				strings.NewReader("{}"), http.Header{"Audit-Id": ids})
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", resp.StatusCode)
			}
			if s := readStatus(t, resp); s.Reason != "BadRequest" {
				t.Errorf("reason = %q, want BadRequest", s.Reason)
			}
			if v := resp.Header.Get(interruption.Header); v != "BadRequest" {
				t.Errorf("%s = %q, want BadRequest", interruption.Header, v)
			}
			if n := len(api.received()); n != 0 {
				t.Errorf("%d requests reached the API server", n)
			}
			if n := len(logLines(t, f.logs.String(), map[string]any{"msg": "refused", "by": "krm-foyer", "user": testUser})); n != 1 {
				t.Errorf("%d log lines name the user refused, want 1:\n%s", n, f.logs)
			}
			for _, id := range ids {
				if id != "" && (strings.Contains(resp.Body, id) || strings.Contains(f.logs.String(), id)) {
					t.Errorf("the refused Audit-ID %q is repeated", id)
				}
			}
		})
	}
}

// Who is asking comes first: without a session the answer is to sign in, whatever the
// Audit-ID.
func TestAnUnusableAuditIDWithoutASessionIsNotSignedIn(t *testing.T) {
	api := newAPIServer(t, nil)
	f := newFoyer(t, api, credentials{refused: interruption.NotSignedIn()})
	resp := f.request(t, http.MethodGet, "/k8s/api/v1/configmaps", nil, http.Header{"Audit-Id": {"a", "b"}})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", resp.StatusCode)
	}
	if n := len(api.received()); n != 0 {
		t.Errorf("%d requests reached the API server", n)
	}
}
