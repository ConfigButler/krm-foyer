// Package session keeps krm-foyer's sessions in the browser: the session, the user's
// token included, is sealed (AES-GCM) into an HttpOnly cookie with keys only krm-foyer
// holds, so a session survives a restart. With a session store, every open session has a
// record there, and one without a record has ended: a copy of its cookie too. Without one,
// krm-foyer stores nothing, and a copy of a cookie works until its session expires. The
// package also decides which requests carry enough proof that the user's own page sent
// them (CSRF and same-origin checks), and ends the responses a logout leaves open.
// docs/design.md, "Login and sessions", is the contract.
package session

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/metrics"
	"github.com/ConfigButler/krm-foyer/internal/sessionstore"
)

// CookieName is the session cookie. The __Host- prefix makes browsers refuse it
// unless it is Secure, host-only and for path /, so no other host can set it.
const CookieName = "__Host-krm-foyer-session"

// MaxCookieValue is the longest session cookie krm-foyer sets, encoded. Browsers keep
// a cookie whose name and value together are at most 4,096 bytes and drop a longer one
// without a word; this leaves room for the name, and is what voter allows. A login
// whose session does not fit is refused: a token is never cut short, split across
// cookies or kept on the server instead.
const MaxCookieValue = 3800

// cookieVersion is the format of the session in the cookie. A cookie with another
// version is no session.
const cookieVersion = 1

// ErrNoSession means the request has no live session: no cookie, more than one, or
// one that is not a session sealed with a configured key, has another version, has
// expired, or has ended.
var ErrNoSession = errors.New("no session")

// ErrTooLarge means a login's session does not fit in its cookie.
var ErrTooLarge = errors.New("the session does not fit in a cookie")

// ErrCannotEnd means that a login's token does not say what an API server would call it by. Whoever
// signed out could go on with it, so nobody signs in with it. The error says what is missing, and
// nothing that is in the token.
var ErrCannotEnd = errors.New("signing out could not end its token")

// Session is what krm-foyer knows about a signed-in user, all of it in their cookie.
type Session struct {
	// Issuer, Subject and Email identify the user as the issuer named them. They are
	// for display: the API server decides who the token belongs to.
	Issuer, Subject, Email string
	// IDToken is the credential sent to the API server. It leaves krm-foyer only
	// sealed in the cookie, which page scripts cannot read and the browser cannot open.
	IDToken string
	// TokenExpiry is when the API server stops accepting IDToken. The session ends
	// then too: there is no refresh yet. Start reads it; the cookie keeps only Expires.
	TokenExpiry time.Time
	// ID names the session, CSRFToken is the proof a mutation must carry, and Issued
	// and Expires are when it began and when it ends, however busy it is. Start sets
	// them, and nothing changes them after.
	ID, CSRFToken   string
	Issued, Expires time.Time
}

// Handle names s for the bounds kept per session: an opaque string, the same for every
// request of that session, wherever its cookie was sealed, and for no other. It is
// derived from the session's ID, and is neither the ID nor the cookie.
func (s Session) Handle() string {
	h := sha256.Sum256([]byte("krm-foyer session handle\x00" + s.ID))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

// Config is what a Manager needs.
type Config struct {
	// Keys seal and open session cookies.
	Keys *Keys
	// Origin is krm-foyer's public origin, such as https://foyer.example.com. A
	// mutation must come from it. It is configuration, never a request's Host.
	Origin string
	// AbsoluteTimeout ends any session this long after login. Lowering it ends
	// sessions already issued sooner too.
	AbsoluteTimeout time.Duration
	// Now is the clock. Nil means time.Now.
	Now func() time.Time
	// Store records the open sessions. Nil records none: then a logout does not reach a
	// copy of the cookie. With one, somebody has to call Run.
	Store *sessionstore.Store
	// TokenLifetime is how long the issuer's tokens last at most, for a process that answers API
	// servers (Token). The Store has the same. Zero for one that does not.
	TokenLifetime time.Duration
	// Logger hears that the store cannot be reached. Nil logs nothing.
	Logger *slog.Logger
	// Metrics counts the cookies that name a key not in Keys, and what the store answers.
	// Nil leaves it out.
	Metrics *metrics.Metrics
}

// Manager issues, opens and ends sessions.
type Manager struct {
	sealer   *Sealer
	origin   string
	absolute time.Duration
	now      func() time.Time
	metrics  *metrics.Metrics
	open     openResponses
	// records is nil without a store.
	records *records
}

// New returns a Manager for cfg.
func New(cfg Config) (*Manager, error) {
	if cfg.Keys == nil || len(cfg.Keys.sealers) == 0 {
		return nil, errors.New("no session keys")
	}
	origin, err := serializeOrigin(cfg.Origin)
	if err != nil {
		return nil, err
	}
	if cfg.AbsoluteTimeout <= 0 {
		return nil, fmt.Errorf("the session timeout must be positive, got %v", cfg.AbsoluteTimeout)
	}
	if cfg.TokenLifetime != 0 && cfg.Store == nil {
		return nil, errors.New("nobody can be told which tokens were ended without a session store")
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	m := &Manager{sealer: cfg.Keys.For(SessionCookie), origin: origin, absolute: cfg.AbsoluteTimeout, now: now,
		metrics: cfg.Metrics}
	if cfg.Store != nil {
		m.records = newRecords(cfg, now)
	}
	return m, nil
}

// Recorded reports whether open sessions are recorded in a store. Without one there is no
// list of them, and no ending them everywhere.
func (m *Manager) Recorded() bool { return m.records != nil }

// Run reaches the store, keeps track of whether it can be reached, and writes the logouts
// that it does not have yet, until ctx ends. Without a store it does nothing.
func (m *Manager) Run(ctx context.Context) {
	if m.records != nil {
		m.records.run(ctx)
	}
}

// Ready reports whether the store has been reached once. It stays true after that: a store
// that goes down is no reason to take every process out of service. Without a store it is
// always true.
func (m *Manager) Ready() bool { return m.records == nil || m.records.reached.Load() }

// Finish writes the logouts that the store does not have yet, for as long as ctx lasts. It
// is for the end of the process, after the last request.
func (m *Manager) Finish(ctx context.Context) {
	if m.records != nil {
		m.records.finish(ctx)
	}
}

// serializeOrigin turns the configured public URL into the string a browser sends
// as Origin: lower-case scheme and host, the port only when it is not the default.
func serializeOrigin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return "", fmt.Errorf("public origin must be an https URL with no path, query or user info, got %q", raw)
	}
	host := strings.ToLower(u.Hostname())
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port := u.Port(); port != "" && port != "443" {
		host += ":" + port
	}
	return "https://" + host, nil
}

// Start begins a session for s after a login, and sets its cookie on w. It always
// issues a new ID and CSRF token, so a cookie the browser held before login, its own
// or one planted in it, never becomes the signed-in one; that cookie's session is ended, as
// End does. It answers ErrTooLarge when the session does not fit in a cookie, ErrUnavailable
// when the store could not record it, and ErrCannotEnd when API servers ask about tokens and
// could not be told that this one has ended. On any error it sets no cookie and ends nothing.
func (m *Manager) Start(w http.ResponseWriter, r *http.Request, s Session) error {
	now := m.now().Truncate(time.Second)
	if s.IDToken == "" || !now.Before(s.TokenExpiry) {
		return errors.New("login produced no token the API server would accept")
	}
	s.ID, s.CSRFToken = randomString(), randomString()
	s.Issued = now
	s.Expires = now.Add(m.absolute)
	if expiry := s.TokenExpiry.Truncate(time.Second); expiry.Before(s.Expires) {
		s.Expires = expiry
	}
	if !now.Before(s.Expires) {
		return errors.New("login produced a token that expires within the second")
	}
	if m.EndsTokens() {
		if err := canEnd(s); err != nil {
			return fmt.Errorf("%w: %w", ErrCannotEnd, err)
		}
	}
	value, err := m.seal(s)
	if err != nil {
		return err
	}
	if m.records != nil {
		// Before the cookie is set: a session without a record is none.
		if err := m.records.began(r.Context(), s, sessionstore.DeviceOf(r.UserAgent())); err != nil {
			return err
		}
	}
	m.endHeld(r, s)
	http.SetCookie(w, cookie(value, int(s.Expires.Sub(now)/time.Second)))
	return nil
}

// Lookup returns the session r belongs to. It answers ErrNoSession unless r carries
// exactly one cookie holding a live session, and ErrUnavailable when the store would have
// to say whether it is, and cannot be asked.
func (m *Manager) Lookup(r *http.Request) (Session, error) {
	s, err := m.fromCookie(r)
	if err != nil {
		return Session{}, err
	}
	if m.records != nil {
		if err := m.records.request(r.Context(), s); err != nil {
			return Session{}, err
		}
	}
	return s, nil
}

// fromCookie returns the session in r's one cookie, or ErrNoSession. It does not ask the
// store, so the session may have ended.
func (m *Manager) fromCookie(r *http.Request) (Session, error) {
	// Exactly one cookie. Two may come from a browser that kept an old one beside a
	// new one, or from something that planted one; choosing between them is a guess.
	cookies := r.CookiesNamed(CookieName)
	if len(cookies) != 1 {
		return Session{}, ErrNoSession
	}
	s, err := m.unseal(cookies[0].Value)
	if errors.Is(err, ErrUnknownKey) {
		// Counted here alone, where a request asks who it is from: so once a request.
		m.metrics.UnknownKeyCookie(metrics.CookieSession)
	}
	// A lower timeout than the one the cookie was sealed under applies to it too.
	if end := s.Issued.Add(m.absolute); end.Before(s.Expires) {
		s.Expires = end
	}
	if err != nil || !m.now().Before(s.Expires) {
		return Session{}, ErrNoSession
	}
	return s, nil
}

// Claimed returns the session that r's one cookie holds, or ErrNoSession. It does not ask the
// store, so the session may have ended, and nothing may be told or done for it. It is for
// offering to sign out while the store cannot be asked.
func (m *Manager) Claimed(r *http.Request) (Session, error) { return m.fromCookie(r) }

// Unreadable reports whether r has a session cookie that this process cannot open. Another
// process may have the key, so it says nothing about the session.
func (m *Manager) Unreadable(r *http.Request) bool {
	return slices.ContainsFunc(r.CookiesNamed(CookieName), func(c *http.Cookie) bool {
		_, err := m.unseal(c.Value)
		return err != nil
	})
}

// Use returns the session r belongs to if r may act on it: Lookup, then
// CheckMutation.
func (m *Manager) Use(r *http.Request) (Session, error) {
	s, err := m.Lookup(r)
	if err != nil {
		return Session{}, err
	}
	if err := m.CheckMutation(r, s); err != nil {
		return Session{}, err
	}
	return s, nil
}

// CheckEnd decides whether r may end its session. It has to come from krm-foyer's own origin,
// also when it shows no session: a browser keeps its Lax cookie back from another site's form,
// and would still clear it if End's answer said so. With a session it needs the proof that any
// mutation needs (CheckMutation). What the cookie says is enough for that: a store that cannot
// be asked keeps nobody from signing out.
func (m *Manager) CheckEnd(r *http.Request) error {
	if !m.sameOrigin(r.Header) {
		return ErrCrossOrigin
	}
	s, err := m.fromCookie(r)
	if err != nil {
		return nil
	}
	refused := m.CheckMutation(r, s)
	if refused != nil && m.records != nil && errors.Is(m.records.request(r.Context(), s), ErrNoSession) {
		// It has ended already, so its page can no longer ask for the proof.
		return nil
	}
	return refused
}

// End ends r's session: it clears the browser's cookie, ends the responses the session has
// open in this process, and removes its record. If the store does not take that, this process
// refuses the session all the same, and Run and Finish go on trying.
//
// confirmed is that r's session has ended everywhere, for every copy of its cookie: its
// record was removed, or it had expired. It is false for a cookie that does not open, as
// another process may have the key. Without a cookie there is nothing to end, and it is true
// unless the store is down, or a logout waits here: that may be the one of this browser.
// Without a store it is never true: a copy stays a session until it expires.
func (m *Manager) End(w http.ResponseWriter, r *http.Request) (confirmed bool) {
	confirmed = m.endHeld(r, Session{})
	http.SetCookie(w, cookie("", -1))
	return confirmed
}

// Sessions returns the open sessions of s's person, the latest login first, and how many
// there are at most: the list is cut at a hundred, and s is always in it. The one whose handle is
// s.Handle() is s. It answers ErrUnavailable when the store cannot be asked, and without a
// store.
func (m *Manager) Sessions(ctx context.Context, s Session) (open []sessionstore.Open, total int, err error) {
	if m.records == nil {
		return nil, 0, ErrUnavailable
	}
	all, total, err := m.records.list(s)
	for _, o := range all {
		// A lower timeout than the one the session began under applies to it too.
		if end := o.Began.Add(m.absolute); end.Before(o.Ends) {
			o.Ends = end
		}
		if !m.now().Before(o.Ends) {
			total--
			continue
		}
		open = append(open, o)
	}
	return open, total, err
}

// EndEverywhere ends every session of the person s belongs to, s itself and r's cookie
// included. The caller has checked that r may (Use).
//
// ErrUnavailable means that it is not confirmed: it may or may not have happened. Then the
// cookie is not cleared, so that the user can try again. If it did happen, the next request
// finds no session.
func (m *Manager) EndEverywhere(w http.ResponseWriter, r *http.Request, s Session) error {
	if m.records == nil {
		return ErrUnavailable
	}
	if err := m.records.endAll(s); err != nil {
		return err
	}
	m.End(w, r)
	return nil
}

// Watch registers a response to s as open until ctx ends, and returns what says whether s may
// still be used for it: ErrNoSession once s has expired, or has ended, or once its responses
// have been ended since, by a logout or a login in the same browser, and ErrUnavailable when
// the store gave no answer for too long. An open response asks it, and is cut short on an
// error.
func (m *Manager) Watch(ctx context.Context, s Session) (live func(context.Context) error) {
	ended := m.open.add(ctx, s.Handle())
	return func(ctx context.Context) error {
		if ended.Load() || !m.now().Before(s.Expires) {
			return ErrNoSession
		}
		if m.records == nil {
			return nil
		}
		return m.records.stream(ctx, s)
	}
}

// maxEnded is how many sessions of one request are ended in the store. A browser holds one
// cookie of this name; a request with hundreds is made by hand, and must not become hundreds
// of writes.
const maxEnded = 4

// endHeld ends the open responses of every session r's cookies hold, and the sessions
// themselves, up to maxEnded. An expired one has nothing open, here or anywhere, but its token may
// outlast it. next is the session that begins in their place, if any. Its answer is End's.
func (m *Manager) endHeld(r *http.Request, next Session) (confirmed bool) {
	cookies := r.CookiesNamed(CookieName)
	all := true
	var live []Session
	for _, c := range cookies {
		s, err := m.unseal(c.Value)
		if err != nil {
			all = false
			continue
		}
		m.open.end(s.Handle())
		if !m.now().Before(m.lasts(s)) || slices.ContainsFunc(live, func(l Session) bool { return l.ID == s.ID }) {
			continue
		}
		if len(live) == maxEnded {
			all = false
			continue
		}
		live = append(live, s)
	}
	switch {
	case m.records == nil:
		return false
	case len(cookies) == 0:
		return m.records.settled()
	}
	return m.records.end(live, next) && all
}

// lasts is when nothing is left to end of s.
func (m *Manager) lasts(s Session) time.Time {
	if m.records == nil {
		return s.Expires
	}
	return m.records.lasts(s, m.records.withToken(s))
}

// payload is a session as its cookie holds it. Times are Unix seconds.
type payload struct {
	Version   int    `json:"v"`
	ID        string `json:"id"`
	CSRFToken string `json:"csrf"`
	Issued    int64  `json:"iat"`
	Expires   int64  `json:"exp"`
	Issuer    string `json:"iss"`
	Subject   string `json:"sub"`
	Email     string `json:"email,omitempty"`
	IDToken   string `json:"idt"`
}

// seal turns s into a cookie value, sealed for the cookie's name.
func (m *Manager) seal(s Session) (string, error) {
	plain, err := json.Marshal(payload{
		Version: cookieVersion, ID: s.ID, CSRFToken: s.CSRFToken,
		Issued: s.Issued.Unix(), Expires: s.Expires.Unix(),
		Issuer: s.Issuer, Subject: s.Subject, Email: s.Email, IDToken: s.IDToken,
	})
	if err != nil {
		return "", err
	}
	value := base64.RawURLEncoding.EncodeToString(m.sealer.Seal(plain, CookieName))
	if len(value) > MaxCookieValue {
		return "", fmt.Errorf("%w: %d bytes, at most %d", ErrTooLarge, len(value), MaxCookieValue)
	}
	return value, nil
}

// unseal returns the session a cookie value holds, if a configured key sealed it, in
// this version, for this cookie; or else ErrUnknownKey or ErrNotSealed. It does not check
// expiry, and Expires is as it was sealed: another process can have a higher timeout.
func (m *Manager) unseal(value string) (Session, error) {
	if len(value) > MaxCookieValue {
		return Session{}, ErrNotSealed
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil {
		return Session{}, ErrNotSealed
	}
	plain, err := m.sealer.Open(raw, CookieName)
	if err != nil {
		return Session{}, err
	}
	var p payload
	dec := json.NewDecoder(bytes.NewReader(plain))
	dec.DisallowUnknownFields()
	if dec.Decode(&p) != nil || dec.More() || p.Version != cookieVersion ||
		len(p.ID) != idLength || len(p.CSRFToken) != idLength || p.IDToken == "" || p.Expires <= p.Issued {
		return Session{}, ErrNotSealed
	}
	return Session{
		Issuer: p.Issuer, Subject: p.Subject, Email: p.Email, IDToken: p.IDToken,
		ID: p.ID, CSRFToken: p.CSRFToken, Issued: time.Unix(p.Issued, 0), Expires: time.Unix(p.Expires, 0),
	}, nil
}

func cookie(value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name: CookieName, Value: value, Path: "/", MaxAge: maxAge,
		Secure: true, HttpOnly: true,
		// Lax, not Strict: the browser arrives from the issuer by a cross-site
		// navigation, and a link to a /k8s URL from elsewhere should open signed in.
		// Every request that changes state needs CSRF proof regardless.
		SameSite: http.SameSiteLaxMode,
	}
}

// idLength is the length of a session ID or CSRF token: 32 random bytes in
// unpadded base64url.
var idLength = base64.RawURLEncoding.EncodedLen(32)

func randomString() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails; it panics if the system has no randomness
	return base64.RawURLEncoding.EncodeToString(b)
}

// openResponses are the responses open in this process, by the handle of their
// session, so that a logout can end them. It holds nothing once they have ended: it
// is not a list of sessions, nor of revoked ones.
type openResponses struct {
	mu   sync.Mutex
	open map[string]map[*atomic.Bool]struct{}
}

// add registers a response of the session handle names until ctx ends, and returns
// the flag end sets.
func (o *openResponses) add(ctx context.Context, handle string) *atomic.Bool {
	ended := new(atomic.Bool)
	o.mu.Lock()
	if o.open == nil {
		o.open = map[string]map[*atomic.Bool]struct{}{}
	}
	if o.open[handle] == nil {
		o.open[handle] = map[*atomic.Bool]struct{}{}
	}
	o.open[handle][ended] = struct{}{}
	o.mu.Unlock()
	context.AfterFunc(ctx, func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		if set := o.open[handle]; set != nil {
			delete(set, ended)
			if len(set) == 0 {
				delete(o.open, handle)
			}
		}
	})
	return ended
}

// end ends every response registered for handle. Responses registered later, by a
// copy of the same cookie, are not affected.
func (o *openResponses) end(handle string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for ended := range o.open[handle] {
		ended.Store(true)
	}
	delete(o.open, handle)
}

// count is how many responses are registered, for tests.
func (o *openResponses) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for _, set := range o.open {
		n += len(set)
	}
	return n
}
