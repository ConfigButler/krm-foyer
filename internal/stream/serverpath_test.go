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

// pathAPI is a sharedAPI at serverPath. With lists, it refuses to stream a list, as an
// aggregated API may, and answers a list and then a watch.
type pathAPI struct {
	*sharedAPI
	lists bool
}

func listOnly(w http.ResponseWriter, r *http.Request) {
	switch q := r.URL.Query(); {
	case q.Get("sendInitialEvents") != "":
		status(http.StatusUnprocessableEntity, "Invalid", "sendInitialEvents: Forbidden: not supported")(w, r)
	case q.Get("watch") != "":
		w.Header().Set("Content-Type", "application/json")
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	default:
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"hello.krm-foyer.example/v1","kind":"NoteList","metadata":{"resourceVersion":"10"},"items":[
			{"apiVersion":"hello.krm-foyer.example/v1","kind":"Note","metadata":{"name":"first","namespace":"hello","uid":"u","resourceVersion":"9"}}]}`))
	}
}

// newSharedAPIAtPath is a sharedAPI at serverPath of its host, and a different one,
// which refuses everybody, everywhere else.
func newSharedAPIAtPath(t *testing.T) *pathAPI {
	t.Helper()
	a := &pathAPI{sharedAPI: newSharedAPI(t)}
	a.apiServer = newAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, serverPath+"/") {
			status(http.StatusForbidden, "Forbidden", "another API server")(w, r)
			return
		}
		if a.lists && r.Method == http.MethodGet {
			listOnly(w, r)
			return
		}
		http.StripPrefix(serverPath, http.HandlerFunc(a.serve)).ServeHTTP(w, r)
	})
	a.URL += serverPath
	return a
}

// assertAsked checks that the API server was asked exactly these, each under serverPath.
func (a *pathAPI) assertAsked(t *testing.T, want ...string) {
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
		f := sharedFoyer(t, api.sharedAPI, byHeader{}, metrics.New(), time.Minute)
		if got := types(f.open(t.Context(), t, notes, as(userToken)).until(t, "synced")); got != "reset,added,added,synced" {
			t.Errorf("events %s", got)
		}
		api.assertAsked(t, reviewSelf+userToken, reviewSubject+sharedToken, watchNotes+sharedToken)
	})
	// An API that streams no lists is listed, then watched: two requests more.
	for name, shared := range map[string]bool{"a user's own list and watch": false, "a shared list and watch": true} {
		t.Run(name, func(t *testing.T) {
			api := newSharedAPIAtPath(t)
			api.lists = true
			var s *sse
			want := []string{watchNotes + userToken}
			if shared {
				s = sharedFoyer(t, api.sharedAPI, byHeader{}, metrics.New(), time.Minute).open(t.Context(), t, notes, as(userToken))
				want = []string{reviewSelf + userToken, reviewSubject + sharedToken, watchNotes + sharedToken}
			} else {
				s = newFoyer(t, api.apiServer, credentials{token: userToken}, nil).open(t.Context(), t, notes, nil)
			}
			if got := types(s.until(t, "synced")); got != "reset,added,synced" {
				t.Errorf("events %s", got)
			}
			api.assertAsked(t, want...)
			var asked []string
			for _, r := range api.received() {
				if r.Method == http.MethodGet {
					asked = append(asked, r.URL.Query().Get("watch")+r.URL.Query().Get("sendInitialEvents"))
				}
			}
			if got := strings.Join(asked, ","); got != "truetrue,,true" {
				t.Errorf("asked %s, want a streaming list, a list and a watch", got)
			}
		})
	}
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
