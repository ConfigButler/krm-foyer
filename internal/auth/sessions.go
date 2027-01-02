package auth

import (
	"cmp"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/interruption"
	"github.com/ConfigButler/krm-foyer/internal/pages"
	"github.com/ConfigButler/krm-foyer/internal/session"
	"github.com/ConfigButler/krm-foyer/internal/sessionstore"
)

// What can be wrong with signing out everywhere, beside what is wrong with the request.
var (
	// errNotRecorded means that there is no session store, so nobody knows the other sessions.
	errNotRecorded = errors.New("open sessions are not recorded")
	// errNotConfirmed means that the store could not be reached: it may have happened or not.
	errNotConfirmed = errors.New("not confirmed that every session has ended")
)

// openSessions is GET /auth/sessions as JSON: the open sessions of the user.
type openSessions struct {
	// Sessions has the user's own first, and then the latest login first. It is cut at a hundred.
	Sessions []openSession `json:"sessions"`
	// More is that there may be others. How many is not known without reading each of them.
	More bool `json:"more"`
	// Clients are the programs beside browsers that use a token of the user's own, the latest used
	// first. It is there, if empty, when the API servers ask krm-foyer about tokens: then signing
	// out everywhere ends theirs too. Without it nobody knows, and they go on.
	Clients []openClient `json:"clients,omitzero"`
}

// openClient is a program that the user signed in with without krm-foyer, such as kubectl. Like
// openSession it holds nothing that names the token.
type openClient struct {
	// Name is the client's ID at the issuer, and empty if the API server did not say.
	Name string `json:"name"`
	// SignedInAt is when its token was issued: one that it renews begins anew.
	SignedInAt time.Time `json:"signedInAt"`
	// LastUsedAt can be some minutes behind.
	LastUsedAt time.Time `json:"lastUsedAt"`
}

// openSession is one of them. It holds nothing that names the session, in the store or
// anywhere else: a page can show it, and do nothing to it.
type openSession struct {
	// Current is that it is the session that asked.
	Current bool `json:"current"`
	// Device is the browser and the system, in words of krm-foyer's own (sessionstore.DeviceOf).
	Device     string    `json:"device"`
	SignedInAt time.Time `json:"signedInAt"`
	// LastUsedAt can be some minutes behind. That of the current one is now.
	LastUsedAt time.Time `json:"lastUsedAt"`
	EndsAt     time.Time `json:"endsAt"`
}

// openSessions lists the sessions of s's person. The person is the one in the sealed cookie:
// nothing else in a request says whose sessions to list. It answers ErrNoSession if s ended
// while it was asked.
func (a *Auth) openSessions(ctx context.Context, s session.Session) (openSessions, error) {
	open, total, err := a.cfg.Sessions.Sessions(ctx, s)
	if err != nil {
		return openSessions{}, err
	}
	own := slices.IndexFunc(open, func(o sessionstore.Open) bool { return o.Handle == s.Handle() })
	if own < 0 {
		return openSessions{}, session.ErrNoSession
	}
	list := openSessions{Sessions: make([]openSession, 0, len(open)), More: total > len(open)}
	for i, o := range open {
		list.Sessions = append(list.Sessions, openSession{Current: i == own, Device: o.Device,
			SignedInAt: o.Began.UTC(), LastUsedAt: o.Used.UTC(), EndsAt: o.Ends.UTC()})
	}
	first := list.Sessions[own]
	first.LastUsedAt = a.now().UTC()
	copy(list.Sessions[1:], list.Sessions[:own])
	list.Sessions[0] = first
	clients, asked, err := a.cfg.Sessions.Clients(s)
	if err != nil {
		return openSessions{}, err
	}
	if asked {
		list.Clients = make([]openClient, 0, len(clients))
		for _, c := range clients {
			list.Clients = append(list.Clients, openClient{Name: c.Client, SignedInAt: c.Issued.UTC(), LastUsedAt: c.Used.UTC()})
		}
	}
	return list, nil
}

// sessions serves GET /auth/sessions: where the user is signed in, as a page with the two
// ways to sign out, or as JSON for a request whose Accept names it.
func (a *Auth) sessions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Vary", "Accept")
	refuse := (*interruption.Interruption).Serve
	asJSON := strings.Contains(strings.Join(r.Header.Values("Accept"), ","), "application/json")
	if asJSON {
		refuse = func(i *interruption.Interruption, w http.ResponseWriter, _ *http.Request) { i.Write(w) }
	}
	s, err := a.cfg.Sessions.Lookup(r)
	if errors.Is(err, session.ErrUnavailable) && !asJSON {
		a.showWayOut(w, r, a.refusal(err), "")
		return
	}
	if err != nil {
		refuse(a.refusal(err), w, r)
		return
	}
	if !asJSON {
		a.showSessions(w, r, http.StatusOK, s, "")
		return
	}
	if !a.cfg.Sessions.Recorded() {
		refuse(a.refusal(errNotRecorded), w, r)
		return
	}
	list, err := a.openSessions(r.Context(), s)
	if err != nil {
		refuse(a.refusal(err), w, r)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// sessionsPage is what sessions.html shows.
type sessionsPage struct {
	// Unsure is that the store cannot say whether this session is open. Then only Problem and
	// CSRFToken are set: whoever has the cookie may have no session, and learns nothing of it.
	Unsure bool
	User   string
	// Problem is why what was asked did not happen.
	Problem string
	// Recorded is that there is a session store. List is nil without one, and while it
	// cannot be reached.
	Recorded bool
	List     *openSessions
	// Tokens is that signing out ends tokens at the API server too.
	Tokens bool
	// SignedInAt and EndsAt are this session's, as its cookie has them.
	SignedInAt, EndsAt time.Time
	// CSRFToken is the proof the forms carry.
	CSRFToken string
}

// showSessions answers with the page, for s, which the request may use.
func (a *Auth) showSessions(w http.ResponseWriter, r *http.Request, status int, s session.Session, problem string) {
	page := sessionsPage{User: cmp.Or(s.Email, s.Subject), Problem: problem, Recorded: a.cfg.Sessions.Recorded(), Tokens: a.cfg.Sessions.EndsTokens(),
		SignedInAt: s.Issued.UTC(), EndsAt: s.Expires.UTC(), CSRFToken: s.CSRFToken}
	if page.Recorded {
		list, err := a.openSessions(r.Context(), s)
		switch {
		case errors.Is(err, session.ErrNoSession):
			a.refusal(err).Page(w, r)
			return
		case err != nil:
			if status == http.StatusOK {
				status = http.StatusServiceUnavailable
			}
		default:
			page.List = &list
		}
	}
	pages.RenderForm(w, status, "sessions.html", page)
}

// showWayOut answers with the page for a browser whose session the store cannot be asked about.
// It offers to sign out here, which needs no store: the proof for that is in the cookie.
func (a *Auth) showWayOut(w http.ResponseWriter, r *http.Request, refused *interruption.Interruption, problem string) {
	s, err := a.cfg.Sessions.Claimed(r)
	if err != nil {
		a.refusal(err).Page(w, r)
		return
	}
	refused.Mark(w.Header())
	pages.RenderForm(w, refused.Status, "sessions.html", sessionsPage{Unsure: true, Problem: problem, CSRFToken: s.CSRFToken})
}

// maxSignOutForm is how large the body of the page's forms may be: two short fields.
const maxSignOutForm = 1024

// signOutForm is what a form of the page says: which sessions to end, and the values given
// as its proof.
func signOutForm(w http.ResponseWriter, r *http.Request) (end string, proof []string, ok bool) {
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || kind != "application/x-www-form-urlencoded" {
		return "", nil, false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSignOutForm))
	if err != nil {
		return "", nil, false
	}
	// The body alone: nothing in the query is a field.
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return "", nil, false
	}
	end, ok = single(form, "end")
	return end, form["csrf"], ok && (end == "here" || end == "everywhere")
}

// signOut serves POST /auth/sessions, the forms of the page. They run no script, so their
// CSRF token is in the body. That counts on this route and on no other: it is put where
// every request has it, and then the checks are those of every mutation.
//
// The answer is the page that says what happened, and not a redirect to one: anybody can
// make a link to a page that says "you are signed out everywhere".
func (a *Auth) signOut(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	end, proof, ok := signOutForm(w, r)
	if !ok {
		badSignOut.Page(w, r)
		return
	}
	checked := r.Clone(r.Context())
	checked.Header.Del(session.CSRFHeader)
	for _, p := range proof {
		checked.Header.Add(session.CSRFHeader, p)
	}

	// For either choice, and before anything is said about being signed out: a form of another
	// site comes without the cookie, as if there were no session.
	if err := a.cfg.Sessions.CheckEnd(checked); err != nil {
		a.signOutRefused(w, r, err)
		return
	}
	if end == "everywhere" {
		switch err := a.endEverywhere(w, checked); {
		case errors.Is(err, session.ErrNoSession):
			pages.Render(w, http.StatusUnauthorized, "logged-out.html", loggedOutPage{NobodyToAsk: true, Unreadable: a.cfg.Sessions.Unreadable(r)})
		case err != nil:
			a.signOutRefused(w, r, err)
		default:
			pages.Render(w, http.StatusOK, "logged-out.html", loggedOutPage{Everywhere: true, Tokens: a.cfg.Sessions.EndsTokens()})
		}
		return
	}
	confirmed := a.cfg.Sessions.End(w, checked)
	pages.Render(w, http.StatusOK, "logged-out.html", loggedOutPage{Unconfirmed: !confirmed && a.cfg.Sessions.Recorded()})
}

// badSignOut answers a form that is not the page's.
var badSignOut = &interruption.Interruption{
	Status: http.StatusBadRequest, Reason: "BadRequest",
	Message: "this is not a form of the page /auth/sessions; nothing was ended",
}

// signOutRefused says why a form of the page did not end anything, or may not have. Where
// trying again can help, that is the page itself, with a fresh proof in it.
func (a *Auth) signOutRefused(w http.ResponseWriter, r *http.Request, err error) {
	problem := ""
	switch {
	case errors.Is(err, session.ErrNoCSRFProof):
		problem = "Nothing was ended. The page you used was out of date: somebody signed in again in this browser since. This is the current one."
	case errors.Is(err, errNotRecorded):
		problem = "Nothing was ended. This site keeps no record of open sessions, so it cannot sign you out everywhere."
	case errors.Is(err, errNotConfirmed):
		problem = "It is not confirmed that you are signed out everywhere. This site could not change its record of who is signed in, so it may have happened or not. Try again in a moment."
	}
	refused := a.refusal(err)
	if problem != "" {
		s, err := a.cfg.Sessions.Lookup(r)
		if err == nil {
			refused.Mark(w.Header())
			a.showSessions(w, r, refused.Status, s, problem)
			return
		}
		if errors.Is(err, session.ErrUnavailable) {
			a.showWayOut(w, r, refused, problem)
			return
		}
	}
	refused.Page(w, r)
}

// endEverywhere ends every session of the person whose session r has. It needs that session,
// and the proof of any mutation: an ended one says nothing about whose others to end.
func (a *Auth) endEverywhere(w http.ResponseWriter, r *http.Request) error {
	s, err := a.cfg.Sessions.Use(r)
	if errors.Is(err, session.ErrUnavailable) {
		// A try of before may have ended it, and lost its answer.
		return errNotConfirmed
	}
	if err != nil {
		return err
	}
	if !a.cfg.Sessions.Recorded() {
		return errNotRecorded
	}
	if err := a.cfg.Sessions.EndEverywhere(w, r, s); err != nil {
		return errNotConfirmed
	}
	return nil
}

// logoutEverywhere serves POST /auth/logout/everywhere. 204 says that it is done, and nothing
// else does. It has a path of its own, and is not an option of /auth/logout: a krm-foyer that
// does not know it, as an old pod in a rollout, then refuses it. An option it would overlook,
// and answer that the one session it ended was all.
func (a *Auth) logoutEverywhere(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if err := a.endEverywhere(w, r); err != nil {
		a.refusal(err).Write(w)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// loggedOutPage is what logged-out.html shows. With nothing set, it says that this browser
// has no session.
type loggedOutPage struct {
	// Unconfirmed is that the session may not have ended for every copy of its cookie. The
	// page cannot know why: the store could not be told, or the cookie could not be opened.
	Unconfirmed bool
	// Everywhere is that every session of the person was ended.
	Everywhere bool
	// Tokens is that this ended the tokens of other programs too.
	Tokens bool
	// NobodyToAsk is that signing out everywhere was asked for without a session.
	NobodyToAsk bool
	// Unreadable is that the browser has a cookie that this process cannot open. Another may have
	// the key, so nothing is known about its session.
	Unreadable bool
	// StillSignedIn is that the browser has a session after all.
	StillSignedIn bool
}

// loggedOut serves GET /auth/logged-out. Anybody can make a link to it, so it looks whether
// the browser is signed out, and never says that anything ended elsewhere.
func (a *Auth) loggedOut(w http.ResponseWriter, r *http.Request) {
	_, err := a.cfg.Sessions.Lookup(r)
	if err != nil && !errors.Is(err, session.ErrNoSession) {
		a.refusal(err).Serve(w, r)
		return
	}
	pages.Render(w, http.StatusOK, "logged-out.html", loggedOutPage{
		StillSignedIn: err == nil, Unreadable: a.cfg.Sessions.Unreadable(r), Unconfirmed: a.cfg.Sessions.Recorded() && r.URL.Query().Get("confirmed") == "false",
	})
}
