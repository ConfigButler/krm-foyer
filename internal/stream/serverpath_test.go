package stream

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/metrics"
)

// serverPath is where the API server of these tests is on its host.
const serverPath = "/clusters/team-a"

// newSharedAPIAtPath is a sharedAPI at serverPath of its host, and a different one,
// which refuses everybody, everywhere else.
func newSharedAPIAtPath(t *testing.T) *sharedAPI {
	t.Helper()
	a := newSharedAPI(t)
	a.apiServer = newAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, serverPath+"/") {
			status(http.StatusForbidden, "Forbidden", "another API server")(w, r)
			return
		}
		http.StripPrefix(serverPath, http.HandlerFunc(a.serve)).ServeHTTP(w, r)
	})
	a.URL += serverPath
	return a
}

// assertAsked checks that the API server was asked exactly these, each under serverPath.
func (a *sharedAPI) assertAsked(t *testing.T, want ...string) {
	t.Helper()
	asked := map[string]int{}
	for _, r := range a.received() {
		asked[r.Method+" "+r.URL.EscapedPath()+" "+r.Header.Get("Authorization")]++
	}
	for _, w := range want {
		if asked[w] == 0 {
			t.Errorf("the API server was not asked %s", w)
		}
		delete(asked, w)
	}
	for other := range asked {
		t.Errorf("the API server was asked %s", other)
	}
}

const (
	reviewSelf    = "POST " + serverPath + "/apis/authentication.k8s.io/v1/selfsubjectreviews Bearer "
	reviewSubject = "POST " + serverPath + "/apis/authorization.k8s.io/v1/subjectaccessreviews Bearer "
	watchNotes    = "GET " + serverPath + "/apis/hello.krm-foyer.example/v1/namespaces/hello/notes Bearer "
)

// With an API server at a path, everything streams ask it goes to that path: a user's own
// watch, a shared one, the reviews that guard it, and who the user is. The host may serve
// another API server beside it, which must not see a token or give an answer.
func TestEverythingIsAskedUnderTheServersPath(t *testing.T) {
	t.Run("a user's own watch", func(t *testing.T) {
		api := newSharedAPIAtPath(t)
		f := newFoyer(t, api.apiServer, credentials{token: userToken}, nil)
		if got := types(f.open(t.Context(), t, notes, nil).until(t, "synced")); got != "reset,added,added,synced" {
			t.Errorf("events %s", got)
		}
		api.assertAsked(t, watchNotes+userToken)
	})
	t.Run("a shared watch and its reviews", func(t *testing.T) {
		api := newSharedAPIAtPath(t)
		f := sharedFoyer(t, api, byHeader{}, metrics.New(), time.Minute)
		if got := types(f.open(t.Context(), t, notes, as(userToken)).until(t, "synced")); got != "reset,added,added,synced" {
			t.Errorf("events %s", got)
		}
		api.assertAsked(t, reviewSelf+userToken, reviewSubject+sharedToken, watchNotes+sharedToken)
	})
	t.Run("whoami", func(t *testing.T) {
		api := newSharedAPIAtPath(t)
		front := whoamiFoyer(t, api.apiServer, expiring{credentials{token: userToken}})
		if code, _, body := getWhoami(t, front, nil); code != http.StatusOK || !strings.Contains(body, "oidc:alice@example.com") {
			t.Errorf("%d %s", code, body)
		}
		api.assertAsked(t, reviewSelf+userToken)
	})
	t.Run("the check for a domain backend", func(t *testing.T) {
		api := newSharedAPIAtPath(t)
		now := sessionEnd.Add(-time.Hour)
		_, front := identifyFoyer(t, api.apiServer, expiring{credentials{token: userToken}}, &now)
		if code, header, _ := getWhoami(t, front, nil); code != http.StatusNoContent || header.Get("X-User") != "oidc:alice@example.com" {
			t.Errorf("%d %q", code, header.Get("X-User"))
		}
		api.assertAsked(t, reviewSelf+userToken)
	})
}
