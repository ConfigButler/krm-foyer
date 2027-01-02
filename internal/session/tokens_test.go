package session

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// newTokens is newRecorded with pods that answer API servers, and have for longer than any
// token lasts.
func newTokens(t *testing.T) *recorded {
	t.Helper()
	f := newRecorded(t)
	f.lifetime = 24 * time.Hour
	f.running()
	f.advance(2 * f.lifetime)
	return f
}

// jwt is a token with these claims. Nobody here checks its signature: krm-foyer did at login.
func jwt(t *testing.T, claims map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return "e30." + base64.RawURLEncoding.EncodeToString(raw) + ".sig"
}

// signsIn is a login of s with a token that has this jti, and what an API server says of it.
func (f *recorded) signsIn(s Session, jti string) (Session, Token) {
	f.t.Helper()
	now := f.clock.Now()
	claims := map[string]any{"iss": s.Issuer, "sub": s.Subject, "aud": "krm-foyer", "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
	if jti != "" {
		claims["jti"] = jti
	}
	s.IDToken, s.TokenExpiry = jwt(f.t, claims), now.Add(time.Hour)
	return s, Token{Issuer: s.Issuer, Subject: s.Subject, Client: "krm-foyer", ID: jti, Issued: now}
}

// kubectl is a token that somebody got without krm-foyer.
func (f *recorded) kubectl(s Session, jti string) Token {
	return Token{Issuer: s.Issuer, Subject: s.Subject, Client: "kubectl", ID: jti, Issued: f.clock.Now()}
}

// says asks as the webhook does.
func (p pod) says(t *testing.T, tok Token) Standing {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 800*time.Millisecond)
	defer cancel()
	return p.m.Token(ctx, tok)
}

func wantStanding(t *testing.T, what string, p pod, tok Token, want Standing) {
	t.Helper()
	if got := p.says(t, tok); got != want {
		t.Errorf("%s: %d, want %d", what, got, want)
	}
}

func (p pod) everywhere(t *testing.T, cookie *http.Cookie) error {
	t.Helper()
	return p.m.EndEverywhere(httptest.NewRecorder(), request(http.MethodPost, cookie), p.mustLookup(t, cookie))
}

// K1, K2 and K3 as a process tells them, and every other process with it.
func TestTokensOfEndedSessions(t *testing.T) {
	for _, jti := range []bool{true, false} {
		t.Run(fmt.Sprintf("jti %v", jti), func(t *testing.T) {
			f := newTokens(t)
			one, other := f.running(), f.running()
			id := func(name string) string {
				if jti {
					return name
				}
				f.advance(time.Second) // then the time names it
				return ""
			}
			laptop, laptopToken := f.signsIn(one.user(), id("laptop"))
			laptopCookie := one.start(t, laptop)
			phone, phoneToken := f.signsIn(one.user(), id("phone"))
			phoneCookie := one.start(t, phone)
			bob, bobToken := f.signsIn(one.bob(), id("bob"))
			one.start(t, bob)
			kubectl := f.kubectl(laptop, id("kubectl"))
			for _, p := range []pod{one, other} {
				for what, tok := range map[string]Token{"the laptop's": laptopToken, "the phone's": phoneToken, "bob's": bobToken, "kubectl's": kubectl} {
					wantStanding(t, what, p, tok, TokenOpen)
				}
			}

			if confirmed, _ := one.end(laptopCookie); !confirmed {
				t.Fatal("the logout is not confirmed")
			}
			for _, p := range []pod{one, other, f.running()} {
				wantStanding(t, "the laptop's, after its logout", p, laptopToken, TokenEnded)
				for what, tok := range map[string]Token{"the phone's": phoneToken, "bob's": bobToken, "kubectl's": kubectl} {
					wantStanding(t, what+", after the laptop's logout", p, tok, TokenOpen)
				}
			}

			if err := other.everywhere(t, phoneCookie); err != nil {
				t.Fatal(err)
			}
			if jti {
				id = func(name string) string { return name }
			}
			again, againToken := f.signsIn(one.user(), id("again"))
			one.start(t, again)
			for _, p := range []pod{one, other, f.running()} {
				for what, tok := range map[string]Token{"the laptop's": laptopToken, "the phone's": phoneToken, "kubectl's": kubectl} {
					wantStanding(t, what+", after everywhere", p, tok, TokenEnded)
				}
				wantStanding(t, "bob's, after everywhere", p, bobToken, TokenOpen)
				wantStanding(t, "the new login's", p, againToken, TokenOpen)
			}
		})
	}
}

// An API server that does not pass the jti on asks by time, whatever the token has.
func TestATokenWithoutItsID(t *testing.T) {
	f := newTokens(t)
	p := f.running()
	s, tok := f.signsIn(p.user(), "jti")
	cookie := p.start(t, s)
	tok.ID = ""
	wantStanding(t, "before", p, tok, TokenOpen)
	p.end(cookie)
	wantStanding(t, "after", p, tok, TokenEnded)
	wantStanding(t, "after, elsewhere", f.running(), tok, TokenEnded)
}

// testdata/tokens.json holds tokens that an issuer may make, and what a real API server says of
// each: Kubernetes 1.37, configured as docs/token-webhook.md says. An e2e spec asks one again. What
// krm-foyer makes of them has to be the same, or signing out ends nothing. Those without a client
// are ones for which the document's expression answers with an empty text.
type claimed struct {
	What       string
	Claims     json.RawMessage
	Client, ID string
	Refused    bool
}

func claimedTokens(t *testing.T) []claimed {
	t.Helper()
	raw, err := os.ReadFile("testdata/tokens.json")
	if err != nil {
		t.Fatal(err)
	}
	var all []claimed
	if err := json.Unmarshal(raw, &all); err != nil || len(all) < 30 {
		t.Fatalf("%d tokens, %v", len(all), err)
	}
	return all
}

// with is the claims c has in a token of s that is issued now and lasts an hour. They stay text: a
// claim can be there twice.
func (c claimed) with(s Session, now time.Time) string {
	times := strings.NewReplacer("1798800000", fmt.Sprint(now.Unix()), "1798803600", fmt.Sprint(now.Add(time.Hour).Unix()))
	return fmt.Sprintf(`{"iss":%q,"sub":%q,%s`, s.Issuer, s.Subject, times.Replace(string(c.Claims))[1:])
}

func TestATokenHasTheNameThatAnAPIServerGivesIt(t *testing.T) {
	for _, c := range claimedTokens(t) {
		t.Run(c.What, func(t *testing.T) {
			f := newTokens(t)
			p := f.running()
			s, now := p.user(), f.clock.Now()
			s.IDToken = "e30." + base64.RawURLEncoding.EncodeToString([]byte(c.with(s, now))) + ".sig"
			s.TokenExpiry = now.Add(time.Hour)
			if c.Refused {
				if err := p.m.Start(httptest.NewRecorder(), request(http.MethodGet), s); err == nil {
					t.Error("somebody signs in with a token that no API server accepts, and that nobody can end")
				}
				return
			}
			cookie := p.start(t, s)
			says := Token{Issuer: s.Issuer, Subject: s.Subject, Client: c.Client, ID: c.ID, Issued: now.Truncate(time.Second)}
			wantStanding(t, "while it is open", p, says, TokenOpen)
			if confirmed, _ := p.end(cookie); !confirmed {
				t.Error("the logout is not confirmed")
			}
			for _, p := range []pod{p, f.running()} {
				wantStanding(t, "after the logout", p, says, TokenEnded)
				says.ID = "" // and if the API server does not pass it on
			}
		})
	}
}

// Nobody signs in with a token that krm-foyer could not end. Without the webhook that is no reason.
func TestATokenThatCannotBeEnded(t *testing.T) {
	now := func(f *recorded) (issued, expires int64) {
		return f.clock.Now().Unix(), f.clock.Now().Add(time.Hour).Unix()
	}
	for what, token := range map[string]func(f *recorded, s Session) string{
		"no JWT":     func(*recorded, Session) string { return "secret" },
		"no base64":  func(*recorded, Session) string { return "e30.secret%.sig" },
		"no claims":  func(*recorded, Session) string { return "e30.bnVsbA.sig" },
		"no JSON":    func(*recorded, Session) string { return "e30.c2VjcmV0.sig" },
		"four parts": func(_ *recorded, s Session) string { return s.IDToken + ".secret" },
		// go-oidc, which checked it at login, takes the last of these whatever its letters. An API
		// server tells krm-foyer the other one.
		"another issuer in other letters": func(f *recorded, s Session) string {
			iat, exp := now(f)
			return jwt(f.t, map[string]any{"ISS": s.Issuer, "iss": "https://secret.test", "sub": s.Subject, "iat": iat, "exp": exp})
		},
		"another subject in other letters": func(f *recorded, s Session) string {
			iat, exp := now(f)
			return jwt(f.t, map[string]any{"iss": s.Issuer, "SUB": s.Subject, "sub": "secret", "iat": iat, "exp": exp})
		},
		"another expiry in other letters": func(f *recorded, s Session) string {
			iat, exp := now(f)
			return jwt(f.t, map[string]any{"iss": s.Issuer, "sub": s.Subject, "iat": iat, "EXP": exp, "exp": exp - 1800})
		},
		"no time": func(f *recorded, s Session) string {
			_, exp := now(f)
			return jwt(f.t, map[string]any{"iss": s.Issuer, "sub": s.Subject, "iat": "secret", "exp": exp})
		},
	} {
		t.Run(what, func(t *testing.T) {
			f := newTokens(t)
			p := f.running()
			s, _ := f.signsIn(p.user(), "jti")
			s.IDToken = token(f, s)
			w := httptest.NewRecorder()
			err := p.m.Start(w, request(http.MethodGet), s)
			if !errors.Is(err, ErrCannotEnd) {
				t.Fatalf("signing in with it: %v", err)
			}
			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), s.Subject) {
				t.Errorf("the error shows what is in the token: %v", err)
			}
			if got := w.Result().Cookies(); len(got) != 0 {
				t.Errorf("it sets %d cookies", len(got))
			}
			f.lifetime = 0
			f.running().start(t, s)
		})
	}
}

// A session that is over leaves a token that is not, if the token lasts longer. Signing out ends
// that too.
func TestALogoutAfterTheSession(t *testing.T) {
	f := newTokens(t)
	p := f.running()
	s, tok := f.signsIn(p.user(), "long")
	now := f.clock.Now()
	s.TokenExpiry = now.Add(20 * time.Hour)
	s.IDToken = jwt(t, map[string]any{"iss": s.Issuer, "sub": s.Subject, "jti": "long", "iat": now.Unix(), "exp": s.TokenExpiry.Unix()})
	cookie := p.start(t, s)
	f.advance(maxAge + time.Minute)
	wantStanding(t, "after its session", p, tok, TokenOpen)
	if confirmed, _ := p.end(cookie); !confirmed {
		t.Error("the logout is not confirmed")
	}
	wantStanding(t, "after the logout", f.running(), tok, TokenEnded)
}

// An issuer that gives out the same token at the next login: the session that began with it goes
// on, though it replaces one with that token.
func TestTheSameTokenAgain(t *testing.T) {
	f := newTokens(t)
	p := f.running()
	s, tok := f.signsIn(p.user(), "same")
	first := p.start(t, s)
	second := p.start(t, s, first)
	wantStanding(t, "in its second session", p, tok, TokenOpen)
	wantStanding(t, "in its second session, elsewhere", f.running(), tok, TokenOpen)
	p.end(second)
	wantStanding(t, "after that one", p, tok, TokenEnded)
	p.start(t, s)
	wantStanding(t, "in a third", p, tok, TokenOpen)
}

// While the store cannot be asked: what this process saw open goes on for a while, what it ended
// has ended, and what it does not know is refused.
func TestTokensWhileTheStoreIsDown(t *testing.T) {
	f := newTokens(t)
	p, other := f.running(), f.running()
	s, leaves := f.signsIn(p.user(), "leaves")
	cookie := p.start(t, s)
	seen, unseen := f.kubectl(s, "seen"), f.kubectl(s, "unseen")
	wantStanding(t, "one it sees", p, seen, TokenOpen)
	wantStanding(t, "the same elsewhere", other, seen, TokenOpen)
	wantStanding(t, "one that ends", other, leaves, TokenOpen)

	p.way.breakIt()
	wantStanding(t, "one it saw", p, seen, TokenPresumed)
	wantStanding(t, "one it did not see", p, unseen, TokenUnknown)
	if confirmed, _ := p.end(cookie); confirmed {
		t.Error("a logout that the store does not know of is confirmed")
	}
	wantStanding(t, "one it ended", p, leaves, TokenEnded)
	wantStanding(t, "the same, where nobody knows yet", other, leaves, TokenOpen)

	f.advance(storeGrace - time.Second)
	wantStanding(t, "one it saw just within the time", p, seen, TokenPresumed)
	f.advance(time.Second)
	wantStanding(t, "one it saw too long ago", p, seen, TokenUnknown)
	wantStanding(t, "one it ended, later", p, leaves, TokenEnded)

	p.way.repair()
	eventually(t, "the logout is written", func() bool { return p.metric(t, "krm_foyer_logouts_waiting 0") })
	wantStanding(t, "the one that ended, elsewhere", other, leaves, TokenEnded)
	eventually(t, "the store is asked again", func() bool { return p.says(t, unseen) == TokenOpen })
}

// krm-foyer stops during a sign-out. What the store did not hear of is told to it before the end.
func TestTokensOfAPodThatStops(t *testing.T) {
	f := newTokens(t)
	p := f.pod()
	s, tok := f.signsIn(p.user(), "one")
	cookie := p.start(t, s)
	p.way.breakIt()
	p.end(cookie)
	p.way.repair()
	p.m.Finish(t.Context())
	wantStanding(t, "at a pod that starts later", f.running(), tok, TokenEnded)
}

// A sign-out everywhere at this process says nothing of which tokens it ended. None that was
// open before counts as open if the store goes down right after it.
func TestEverywhereAndThenDown(t *testing.T) {
	f := newTokens(t)
	p := f.running()
	s, _ := f.signsIn(p.user(), "one")
	cookie := p.start(t, s)
	kubectl := f.kubectl(s, "kubectl")
	wantStanding(t, "before", p, kubectl, TokenOpen)
	if err := p.everywhere(t, cookie); err != nil {
		t.Fatal(err)
	}
	p.way.breakIt()
	wantStanding(t, "after", p, kubectl, TokenUnknown)
}

// A sign-out overtakes an answer that is still under way. It does not count as a yes, now or
// when the store goes down.
func TestASignOutOvertakesAnAnswerAboutAToken(t *testing.T) {
	f := newTokens(t)
	p := f.running()
	s, tok := f.signsIn(p.user(), "one")
	cookie := p.start(t, s)
	kubectl := f.kubectl(s, "kubectl")
	writes := f.pod()
	p.way.hold()
	var wg sync.WaitGroup
	said := make([]Standing, 2)
	for i, asked := range []Token{tok, kubectl} {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(t.Context(), askTimeout)
			defer cancel()
			said[i] = p.m.Token(ctx, asked)
		})
	}
	eventually(t, "the answers are on their way", func() bool { return p.way.holds() >= 2 })
	// At this process as far as what it knows goes, and with a way of its own to the store.
	p.m.records.mu.Lock()
	p.m.records.endToken(p.m.records.withToken(s))
	p.m.records.mu.Unlock()
	if err := writes.everywhere(t, cookie); err != nil {
		t.Fatal(err)
	}
	p.way.release()
	wg.Wait()
	if said[0] != TokenEnded {
		t.Errorf("the answer about the token that ended here meanwhile is %d", said[0])
	}
	wantStanding(t, "the same, asked anew", p, tok, TokenEnded)
	wantStanding(t, "kubectl's, asked anew", p, kubectl, TokenEnded)
}

// The same, and the store goes down before anybody asks again: an answer from before the sign-out
// here does not keep the token going for ten minutes.
func TestALateAnswerAboutATokenAndThenDown(t *testing.T) {
	f := newTokens(t)
	p := f.running()
	s, _ := f.signsIn(p.user(), "one")
	cookie := p.start(t, s)
	kubectl := f.kubectl(s, "kubectl")
	p.way.hold()
	var wg sync.WaitGroup
	wg.Go(func() { p.m.Token(t.Context(), kubectl) })
	eventually(t, "the answer is on its way", func() bool { return p.way.holds() == 1 })
	release := p.way.part()
	if err := p.everywhere(t, cookie); err != nil {
		t.Fatal(err)
	}
	release()
	wg.Wait()
	p.way.breakIt()
	wantStanding(t, "after", p, kubectl, TokenUnknown)
}

// A store that hangs, or answers slowly: there is an answer in time, every time.
func TestTokensWithAStoreThatHangs(t *testing.T) {
	f := newTokens(t)
	p := f.running()
	s, _ := f.signsIn(p.user(), "one")
	seen, unseen := f.kubectl(s, "seen"), f.kubectl(s, "unseen")
	wantStanding(t, "before", p, seen, TokenOpen)
	p.way.hold()
	defer p.way.release()
	for range 5 {
		for tok, want := range map[Token]Standing{seen: TokenPresumed, unseen: TokenUnknown} {
			start := time.Now()
			wantStanding(t, tok.ID, p, tok, want)
			if took := time.Since(start); took > 950*time.Millisecond {
				t.Errorf("the answer took %v", took)
			}
		}
	}
	start := time.Now()
	wantStanding(t, "once it is known to hang", p, seen, TokenPresumed)
	if took := time.Since(start); took > 50*time.Millisecond {
		t.Errorf("the answer took %v, and nobody had to wait for the store", took)
	}
}

// Every question about one token that comes while another is under way shares the next one. A
// token that ended elsewhere before a question came is never open in its answer.
func TestACrowdThatUsesOneToken(t *testing.T) {
	f := newTokens(t)
	p, other := f.running(), f.running()
	s, _ := f.signsIn(p.user(), "one")
	cookie := other.start(t, s)
	kubectl := f.kubectl(s, "kubectl")
	stop := crowd(t, 200, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
		defer cancel()
		p.m.Token(ctx, kubectl)
	})
	time.Sleep(300 * time.Millisecond)
	if err := other.everywhere(t, cookie); err != nil {
		t.Fatal(err)
	}
	for range 50 {
		if got := p.says(t, kubectl); got != TokenEnded {
			t.Fatalf("after signing out everywhere the token is %d", got)
		}
	}
	stop()
}

// The store is well, and a question gets no turn in time. That its token was open a moment ago
// does not count then: it may have ended at another pod, and a crowd must not keep it going.
func TestAQuestionThatGetsNoTurn(t *testing.T) {
	f := newTokens(t)
	p := f.running()
	s, _ := f.signsIn(p.user(), "one")
	cookie := p.start(t, s)
	kubectl := f.kubectl(s, "kubectl")
	wantStanding(t, "before", p, kubectl, TokenOpen)
	turns := p.m.records.askingTokens
	for range cap(turns) {
		turns <- struct{}{}
	}
	ctx, cancel := context.WithCancel(t.Context())
	said := make(chan Standing)
	go func() { said <- p.m.Token(ctx, kubectl) }()
	eventually(t, "it waits for a turn", func() bool {
		p.m.records.mu.Lock()
		defer p.m.records.mu.Unlock()
		for _, k := range p.m.records.tokens {
			if k.question.next != nil {
				return true
			}
		}
		return false
	})
	wantSession(t, "the store answers others", p, cookie, nil)
	cancel()
	if got := <-said; got != TokenUnknown {
		t.Errorf("without a turn the token is %d, want %d", got, TokenUnknown)
	}
	for range cap(turns) {
		<-turns
	}
	wantStanding(t, "after", p, kubectl, TokenOpen)
}

// API servers ask far more than browsers do. Neither has to wait for the other's questions.
func TestQuestionsAboutTokensHaveTurnsOfTheirOwn(t *testing.T) {
	f := newTokens(t)
	p := f.running()
	s, _ := f.signsIn(p.user(), "one")
	cookie := p.start(t, s)
	kubectl := f.kubectl(s, "kubectl")
	for name, turns := range map[string]chan struct{}{"sessions": p.m.records.asking, "tokens": p.m.records.askingTokens} {
		for range cap(turns) {
			turns <- struct{}{}
		}
		if name == "sessions" {
			wantStanding(t, "while every question about a session waits", p, kubectl, TokenOpen)
		} else {
			wantSession(t, "while every question about a token waits", p, cookie, nil)
		}
		for range cap(turns) {
			<-turns
		}
	}
}

// K4. What is in use is on the list of its person, and written every few minutes, not each time.
func TestClientsOfAPerson(t *testing.T) {
	f := newTokens(t)
	p, other := f.running(), f.running()
	s, own := f.signsIn(p.user(), "own")
	cookie := p.start(t, s)
	session := p.mustLookup(t, cookie)
	bob, _ := f.signsIn(p.bob(), "bob")
	bobs := p.mustLookup(t, p.start(t, bob))
	kubectl := f.kubectl(s, "kubectl")
	since := kubectl.Issued
	list := func(p pod, s Session) string {
		t.Helper()
		clients, asked, err := p.m.Clients(s)
		if err != nil || !asked {
			t.Fatalf("Clients = %v, %v", asked, err)
		}
		var lines []string
		for _, c := range clients {
			lines = append(lines, fmt.Sprintf("%s since %v used %v", c.Client, c.Issued.Sub(since), c.Used.Sub(since)))
		}
		return strings.Join(lines, "; ")
	}
	if got := list(p, session); got != "" {
		t.Errorf("before anything was used: %q", got)
	}
	writes := f.asked("ZADD")
	for range 20 {
		wantStanding(t, "kubectl's", p, kubectl, TokenOpen)
		wantStanding(t, "the session's own", p, own, TokenOpen)
	}
	eventually(t, "kubectl is on the list", func() bool { return list(other, session) == "kubectl since 0s used 0s" })
	if got := list(other, bobs); got != "" {
		t.Errorf("somebody else sees %q", got)
	}
	f.advance(usedEvery - time.Second)
	wantStanding(t, "kubectl's", p, kubectl, TokenOpen)
	time.Sleep(50 * time.Millisecond)
	if n := writes(); n != 1 {
		t.Errorf("it was written %d times within five minutes, want once", n)
	}
	f.advance(time.Second)
	wantStanding(t, "kubectl's", p, kubectl, TokenOpen)
	eventually(t, "the list says when it was last used", func() bool { return list(p, session) == "kubectl since 0s used 5m0s" })

	p.way.breakIt()
	if _, asked, err := p.m.Clients(session); !errors.Is(err, ErrUnavailable) || !asked {
		t.Errorf("without the store: %v, %v", asked, err)
	}
	p.way.repair()
}

// A pod with too much to write answers all the same, and the next question brings the list up to
// date: not only the one after five minutes.
func TestClientsWhileEveryWriteWaits(t *testing.T) {
	f := newTokens(t)
	p := f.running()
	s, _ := f.signsIn(p.user(), "own")
	session := p.mustLookup(t, p.start(t, s))
	kubectl := f.kubectl(s, "kubectl")
	rs := p.m.records
	for range cap(rs.writing) {
		rs.writing <- struct{}{}
	}
	wantStanding(t, "while every write waits", p, kubectl, TokenOpen)
	for range cap(rs.writing) {
		<-rs.writing
	}
	if clients, _, err := p.m.Clients(session); err != nil || len(clients) != 0 {
		t.Errorf("it was written without a turn: %v, %v", clients, err)
	}
	wantStanding(t, "after that", p, kubectl, TokenOpen)
	eventually(t, "kubectl is on the list", func() bool {
		clients, _, err := p.m.Clients(session)
		return err == nil && len(clients) == 1
	})
	eventually(t, "every turn is given back", func() bool { return len(rs.writing) == 0 })
}

// SignedOut is for a refusal of the API server: is it because the user signed out?
func TestSignedOut(t *testing.T) {
	f := newTokens(t)
	p, other := f.running(), f.running()
	begin := func(jti string) (*http.Cookie, Session) {
		s, _ := f.signsIn(p.user(), jti)
		cookie := p.start(t, s)
		return cookie, p.mustLookup(t, cookie)
	}
	cookie, s := begin("one")
	if p.m.SignedOut(t.Context(), s) {
		t.Error("an open session has signed out")
	}
	other.end(cookie)
	if !p.m.SignedOut(t.Context(), s) {
		t.Error("a session that ended elsewhere has not signed out")
	}
	// The session goes on, and its token does not: the store knows nothing of the token, as it is
	// of a pod that did not answer API servers yet.
	old := *f
	old.lifetime = 0
	before := old.running()
	signs, _ := f.signsIn(before.user(), "")
	f.server.Del("foyer:tokens-since")
	s = before.mustLookup(t, before.start(t, signs))
	if !p.m.SignedOut(t.Context(), s) {
		t.Error("a session whose token is refused has not signed out")
	}
	if before.m.SignedOut(t.Context(), s) {
		t.Error("where nobody asks about tokens, the session has signed out")
	}
	_, s = begin("two")
	p.way.breakIt()
	if p.m.SignedOut(t.Context(), s) {
		t.Error("without the store, an open session has signed out")
	}
}

// What is remembered of tokens has an end, whoever makes them up.
func TestTokensAreForgotten(t *testing.T) {
	f := newTokens(t)
	p := f.running()
	s := p.user()
	for i := range 100 {
		p.says(t, f.kubectl(s, fmt.Sprint(i)))
	}
	count := func() int {
		p.m.records.mu.Lock()
		defer p.m.records.mu.Unlock()
		return len(p.m.records.tokens)
	}
	if n := count(); n != 100 {
		t.Fatalf("%d tokens are remembered, want 100", n)
	}
	f.advance(f.lifetime + 2*tokenSlack)
	p.says(t, f.kubectl(s, "later"))
	if n := count(); n != 1 {
		t.Errorf("%d tokens are remembered after all but one expired", n)
	}
	p.m.records.mu.Lock()
	for i := range maxTokens {
		p.m.records.knownToken(tokenKey{"x", fmt.Sprint(i)}, f.clock.Now().Add(time.Hour))
	}
	p.m.records.mu.Unlock()
	if n := count(); n != maxTokens {
		t.Errorf("%d tokens are remembered, want %d at most", n, maxTokens)
	}
	// One beyond that is asked about like any other, and one that ends here is always remembered.
	wantStanding(t, "one too many", p, f.kubectl(s, "one too many"), TokenOpen)
	ends, tok := f.signsIn(s, "ends")
	cookie := p.start(t, ends)
	p.way.breakIt()
	p.end(cookie)
	wantStanding(t, "one that ended here", p, tok, TokenEnded)
}

// Without API servers that ask, nothing is known of tokens, and nothing is written about them.
func TestWithoutAWebhook(t *testing.T) {
	f := newRecorded(t)
	p := f.running()
	s, tok := f.signsIn(p.user(), "one")
	cookie := p.start(t, s)
	wantStanding(t, "any token", p, tok, TokenUnknown)
	if _, asked, err := p.m.Clients(p.mustLookup(t, cookie)); asked || err != nil {
		t.Errorf("Clients = %v, %v", asked, err)
	}
	if err := p.everywhere(t, cookie); err != nil {
		t.Fatal(err)
	}
	if left := f.server.Keys(); len(left) != 0 {
		t.Errorf("the store holds %q", left)
	}
	if _, err := New(Config{Keys: testKeys(), Origin: origin, AbsoluteTimeout: maxAge, TokenLifetime: time.Hour}); err == nil {
		t.Error("a Manager answers API servers without a store")
	}
}

// What the store once said of a token, this process still knows when the store goes down: that it
// has ended, or that nobody can know. Having seen it open before does not count then.
func TestWhatTheStoreSaidAndThenDown(t *testing.T) {
	for what, c := range map[string]struct {
		happens     func(t *testing.T, f *recorded, other pod, cookie *http.Cookie)
		said, after Standing
	}{
		"ended elsewhere": {func(t *testing.T, _ *recorded, other pod, cookie *http.Cookie) {
			if err := other.everywhere(t, cookie); err != nil {
				t.Fatal(err)
			}
		}, TokenEnded, TokenEnded},
		"lost its data": {func(_ *testing.T, f *recorded, _ pod, _ *http.Cookie) { f.server.FlushAll() }, TokenUnaccounted, TokenUnknown},
	} {
		t.Run(what, func(t *testing.T) {
			f := newTokens(t)
			p, other := f.running(), f.running()
			s, _ := f.signsIn(p.user(), "one")
			cookie := p.start(t, s)
			kubectl := f.kubectl(s, "kubectl")
			wantStanding(t, "before", p, kubectl, TokenOpen)
			c.happens(t, f, other, cookie)
			wantStanding(t, "after", p, kubectl, c.said)
			p.way.breakIt()
			wantStanding(t, "with the store down", p, kubectl, c.after)
		})
	}
}

// A store that lost its data while everything runs accounts for tokens again, without a restart.
func TestTheStoreLosesItsDataWhileRunning(t *testing.T) {
	f := newTokens(t)
	p := f.running()
	s := p.user()
	f.server.FlushAll()
	p.m.records.look() // as it does every few seconds
	eventually(t, "the store says again since when it knows", func() bool { return f.server.Exists("foyer:tokens-since") })
	wantStanding(t, "a token of before", p, f.kubectl(s, "before"), TokenUnaccounted)
	f.advance(time.Minute)
	wantStanding(t, "a token of after", p, f.kubectl(s, "after"), TokenOpen)
}

// The store is down from the logout until after the session would have expired. Its token lasts
// longer, and so does the wait to end it.
func TestALogoutWaitsForAsLongAsTheToken(t *testing.T) {
	f := newTokens(t)
	p := f.running()
	s, tok := f.signsIn(p.user(), "long")
	now := f.clock.Now()
	s.TokenExpiry = now.Add(20 * time.Hour)
	s.IDToken = jwt(t, map[string]any{"iss": s.Issuer, "sub": s.Subject, "aud": "krm-foyer", "jti": "long", "iat": now.Unix(), "exp": s.TokenExpiry.Unix()})
	cookie := p.start(t, s)
	p.way.breakIt()
	if confirmed, _ := p.end(cookie); confirmed {
		t.Fatal("the logout is confirmed without the store")
	}
	// At this process the token has ended by both of its names.
	byTime := tok
	byTime.ID = ""
	wantStanding(t, "by its jti", p, tok, TokenEnded)
	wantStanding(t, "by its time", p, byTime, TokenEnded)
	f.advance(maxAge + time.Minute)
	eventually(t, "it was tried since", func() bool { return p.metric(t, "krm_foyer_logouts_waiting 1") })
	time.Sleep(tryEvery + tryEvery/2)
	p.way.repair()
	eventually(t, "the logout is written", func() bool { return p.metric(t, "krm_foyer_logouts_waiting 0") })
	wantStanding(t, "elsewhere", f.running(), tok, TokenEnded)
}

// Whoever got a refusal is told to sign in again if their token has ended, or if nobody can know
// whether it has: that does not change either.
func TestSignedOutWithATokenNobodyKnows(t *testing.T) {
	f := newTokens(t)
	p, other := f.running(), f.running()
	s, _ := f.signsIn(p.user(), "one")
	cookie := p.start(t, s)
	s = p.mustLookup(t, cookie)
	if p.m.SignedOut(t.Context(), s) {
		t.Error("with an open session and its token open")
	}
	// The session goes on, and the store no longer knows of its token.
	f.server.Del("foyer:tokens-since")
	f.server.Del("foyer:{" + string(recordID(s).Person) + "}:tokens-open")
	if !p.m.SignedOut(t.Context(), s) {
		t.Error("with a token that is unaccounted for, they are not told to sign in again")
	}
	if err := p.everywhere(t, cookie); err != nil {
		t.Fatal(err)
	}
	if !other.m.SignedOut(t.Context(), s) {
		t.Error("after signing out everywhere")
	}
}
