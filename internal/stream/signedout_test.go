package stream

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"

	"github.com/ConfigButler/krm-foyer/internal/gate"
	"github.com/ConfigButler/krm-foyer/internal/interruption"
	"github.com/ConfigButler/krm-foyer/internal/recheck/rechecktest"
)

// signingOut is a user who signs out, which the API server hears of before the gate looks.
type signingOut struct{ out *atomic.Bool }

func (c signingOut) Token(r *http.Request) (gate.Credential, *interruption.Interruption) {
	cred, refused := credentials{token: userToken}.Token(r)
	cred.SignedOut = func(context.Context) bool { return c.out.Load() }
	return cred, refused
}

// wantSignedOut is that s ends, and tells the browser to sign in again. Any other code has a
// page try again, or say that its user may not read this.
func wantSignedOut(t *testing.T, s *sse, out bool, otherwise string) {
	t.Helper()
	want := "UNAUTHENTICATED"
	if !out {
		want = otherwise
	}
	e, err := s.next()
	if err != nil || e.Type != "error" || e.Code != want || (out && !e.Terminal) {
		t.Errorf("%+v, %v; want %s", e, err, want)
	}
}

// Once krm-foyer has told the API server that a token ended, the API server answers everything
// it is used for with a 403. Wherever a stream gets that, it ends as one of somebody who signed
// out; and with the same 403 and no sign-out, it says what it said before.
func TestAStreamOfWhoSignedOut(t *testing.T) {
	refuse := status(http.StatusForbidden, "Forbidden", "grant-webhook: access denied")
	for _, out := range []bool{true, false} {
		name := map[bool]string{true: "signed out", false: "not signed out"}[out]
		t.Run(name, func(t *testing.T) {
			t.Run("opening", func(t *testing.T) {
				c := signingOut{new(atomic.Bool)}
				c.out.Store(out)
				f := newFoyer(t, newAPIServer(t, refuse), c, nil)
				wantSignedOut(t, f.open(t.Context(), t, notes, nil), out, "FORBIDDEN")
			})
			t.Run("its watch", func(t *testing.T) {
				c := signingOut{new(atomic.Bool)}
				c.out.Store(out)
				f := newFoyer(t, newAPIServer(t, watchThen(watchError(http.StatusForbidden, "Forbidden", "grant-webhook: access denied"))), c, nil)
				s := f.open(t.Context(), t, notes, nil)
				s.until(t, "synced")
				wantSignedOut(t, s, out, "FORBIDDEN")
			})
			t.Run("asking again is refused", func(t *testing.T) {
				c := signingOut{new(atomic.Bool)}
				f, _, reviews := recheckedFoyer(t, c, recheckEvery, snapshot)
				s := f.open(t.Context(), t, notes, nil)
				s.until(t, "synced")
				c.out.Store(out)
				reviews.Instead(rechecktest.Status(http.StatusForbidden, "Forbidden"))
				wantSignedOut(t, s, out, "UPSTREAM_UNAVAILABLE")
			})
			t.Run("asking again is denied", func(t *testing.T) {
				c := signingOut{new(atomic.Bool)}
				f, _, reviews := recheckedFoyer(t, c, recheckEvery, snapshot)
				s := f.open(t.Context(), t, notes, nil)
				s.until(t, "synced")
				c.out.Store(out)
				reviews.Allow(func(rechecktest.Review) bool { return false })
				wantSignedOut(t, s, out, "FORBIDDEN")
			})
			t.Run("who it is, for a shared stream", func(t *testing.T) {
				c := signingOut{new(atomic.Bool)}
				c.out.Store(out)
				api := newSharedAPI(t)
				api.ssr = refuse
				f := sharedFoyer(t, api, c, nil, recheckEvery)
				wantSignedOut(t, f.open(t.Context(), t, notes, nil), out, "INTERNAL")
			})
			t.Run("a shared stream", func(t *testing.T) {
				c := signingOut{new(atomic.Bool)}
				api := newSharedAPI(t)
				f := sharedFoyer(t, api, c, nil, recheckEvery)
				s := f.open(t.Context(), t, notes, nil)
				s.until(t, "synced")
				c.out.Store(out)
				api.setDecide(func(authorizationv1.SubjectAccessReviewSpec) authorizationv1.SubjectAccessReviewStatus {
					return authorizationv1.SubjectAccessReviewStatus{Denied: true}
				})
				wantSignedOut(t, s, out, "FORBIDDEN")
			})
		})
	}
}
