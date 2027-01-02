package sessionstore_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2/server"

	"github.com/ConfigButler/krm-foyer/internal/sessionstore"
)

const lifetime = 24 * time.Hour

// margin is how far the issuer's clock may be off.
const margin = 5 * time.Second

// tokens is a store that keeps account of tokens, and has for longer than any token lasts.
func (f *fixture) tokens() *sessionstore.Store {
	f.t.Helper()
	s := f.store(func(c *sessionstore.Config) { c.TokenLifetime = lifetime })
	if err := s.BeginTokens(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
	f.wait(2 * lifetime)
	return s
}

// token is one that the issuer gave out at, with this jti, and that lasts for an hour.
func token(jti, client string, at time.Time) sessionstore.Token {
	t := sessionstore.Token{ByTime: sessionstore.NameToken("", client, at), Issued: at.Unix(), Expires: at.Add(time.Hour).Unix()}
	if jti != "" {
		t.ByID = sessionstore.NameToken(jti, client, at)
	}
	return t
}

var (
	open        = sessionstore.TokenStanding{}
	ended       = sessionstore.TokenStanding{Ended: true}
	unaccounted = sessionstore.TokenStanding{Unaccounted: true}
	ofSession   = sessionstore.TokenStanding{Session: true}
)

func wantToken(t *testing.T, what string, s *sessionstore.Store, p sessionstore.Person, name string, issued int64, want sessionstore.TokenStanding) {
	t.Helper()
	got, err := s.AskToken(t.Context(), p, name, time.Unix(issued, 0))
	if err != nil || got != want {
		t.Errorf("%s: %+v, %v, want %+v", what, got, err, want)
	}
}

// both asks for a token by each of its names.
func both(t *testing.T, what string, s *sessionstore.Store, p sessionstore.Person, tok sessionstore.Token, want sessionstore.TokenStanding) {
	t.Helper()
	wantToken(t, what+", by its jti", s, p, tok.ByID, tok.Issued, want)
	wantToken(t, what+", by its time", s, p, tok.ByTime, tok.Issued, want)
}

func TestNameToken(t *testing.T) {
	at := time.Unix(1798800000, 0)
	// Written out: pods of two versions have to agree on them.
	if got, want := sessionstore.NameToken("abc", "kubectl", at), sessionstore.NameToken("abc", "", time.Time{}); got != want {
		t.Errorf("a token with a jti is named by more than that: %s and %s", got, want)
	}
	names := map[string]string{}
	for what, name := range map[string]string{
		"a jti": sessionstore.NameToken("abc", "", at), "another": sessionstore.NameToken("abd", "", at),
		"no client": sessionstore.NameToken("", "", at), "a client": sessionstore.NameToken("", "abc", at),
		"a second later": sessionstore.NameToken("", "abc", at.Add(time.Second)),
	} {
		if other, twice := names[name]; twice {
			t.Errorf("%s and %s have one name", what, other)
		}
		names[name] = what
	}
}

// K2: signing out of one session ends its token, and no other.
func TestASessionsTokenEndsWithIt(t *testing.T) {
	f := newFixture(t)
	s, other := f.tokens(), f.store(func(c *sessionstore.Config) { c.TokenLifetime = lifetime })
	laptop, phone, kubectl := token("laptop", "krm-foyer", f.now), token("phone", "krm-foyer", f.now.Add(-time.Second)), token("kube", "kubectl", f.now)
	first := sessionstore.ID{Person: jane, Handle: "laptop", Token: laptop}
	f.mustRecord(s, first, f.record(time.Hour))
	f.mustRecord(s, sessionstore.ID{Person: jane, Handle: "phone", Token: phone}, f.record(time.Hour))
	both(t, "an open session's", other, jane, laptop, ofSession)
	// Another person's is not hers, whatever it is called.
	both(t, "the same token of somebody else", other, joe, laptop, open)

	if err := s.End(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	both(t, "the ended session's", other, jane, laptop, ended)
	both(t, "her other session's", other, jane, phone, ofSession)
	both(t, "her kubectl's", other, jane, kubectl, open)
	both(t, "the same token of somebody else", other, joe, laptop, open)

	f.wait(time.Hour - time.Second)
	both(t, "the ended one, a second before it expires", other, jane, laptop, ended)
	f.wait(2 * time.Minute)
	for _, key := range f.server.Keys() {
		if strings.Contains(key, string(jane)) {
			t.Errorf("after all of it expired, %s is still there", key)
		}
	}
}

// K1 and K3, with the issuer's clock right, ahead and behind by as much as it may be: signing out
// everywhere ends what was issued before, and a browser signs in again at once.
func TestEverywhereAndTheIssuersClock(t *testing.T) {
	for _, off := range []time.Duration{0, margin, -margin, 2 * time.Second, -2 * time.Second} {
		t.Run(off.String(), func(t *testing.T) {
			f := newFixture(t)
			s := f.tokens()
			issued := func() time.Time { return f.now.Add(off) }
			browser, kubectl := token("browser", "krm-foyer", issued()), token("kube", "kubectl", issued())
			hers := sessionstore.ID{Person: jane, Handle: "browser", Token: browser}
			f.mustRecord(s, hers, f.record(time.Hour))
			both(t, "kubectl's before", s, jane, kubectl, open)

			if _, err := s.EndAll(t.Context(), jane); err != nil {
				t.Fatal(err)
			}
			both(t, "the browser's", s, jane, browser, ended)
			both(t, "kubectl's", s, jane, kubectl, ended)
			both(t, "somebody else's", s, joe, kubectl, open)

			again := token("again", "krm-foyer", issued())
			f.mustRecord(s, sessionstore.ID{Person: jane, Handle: "again", Token: again}, f.record(time.Hour))
			both(t, "the browser's new one, at the same moment", s, jane, again, ofSession)
			// kubectl has nobody who vouches for it, and waits until the clocks cannot be wrong.
			f.wait(2*margin + time.Second)
			both(t, "kubectl's new one, a moment later", s, jane, token("kube2", "kubectl", issued()), open)
			both(t, "kubectl's old one", s, jane, kubectl, ended)
		})
	}
}

// A clock that is further off: what is known by name ends all the same.
func TestEverywhereEndsByNameToo(t *testing.T) {
	f := newFixture(t)
	s := f.tokens()
	ahead := f.now.Add(time.Hour)
	browser, seen := token("browser", "krm-foyer", ahead), token("kube", "kubectl", ahead)
	f.mustRecord(s, sessionstore.ID{Person: jane, Handle: "browser", Token: browser}, f.record(time.Hour))
	saw(t, s, jane, seen.ByID, "kubectl", ahead, f.now)
	if _, err := s.EndAll(t.Context(), jane); err != nil {
		t.Fatal(err)
	}
	both(t, "the browser's", s, jane, browser, ended)
	wantToken(t, "one that was in use", s, jane, seen.ByID, seen.Issued, ended)
	// A second time changes nothing.
	if _, err := s.EndAll(t.Context(), jane); err != nil {
		t.Fatal(err)
	}
	both(t, "the browser's after another time", s, jane, browser, ended)
	wantToken(t, "the one in use after another time", s, jane, seen.ByID, seen.Issued, ended)
}

// With an issuer whose clock is far ahead, T does not reach a token, and only its name ends it. So
// the name is there for as long as the token can be, and that is longer than T is.
func TestEverywhereLastsAsLongAsTokensFromAhead(t *testing.T) {
	for _, ahead := range []time.Duration{30 * time.Second, time.Hour, lifetime} {
		t.Run(ahead.String(), func(t *testing.T) {
			f := newFixture(t)
			s := f.tokens()
			at := f.now.Add(ahead)
			expires := at.Add(lifetime)
			hers, kubectl := token("hers", "krm-foyer", at), token("kube", "kubectl", at)
			hers.Expires, kubectl.Expires = expires.Unix(), expires.Unix()
			f.mustRecord(s, sessionstore.ID{Person: jane, Handle: "one", Token: hers}, f.record(time.Hour))
			saw(t, s, jane, kubectl.ByID, "kubectl", at, f.now)
			if _, err := s.EndAll(t.Context(), jane); err != nil {
				t.Fatal(err)
			}
			for f.now.Before(expires) {
				wantToken(t, f.now.String()+", the session's", s, jane, hers.ByID, hers.Issued, ended)
				wantToken(t, f.now.String()+", kubectl's", s, jane, kubectl.ByID, kubectl.Issued, ended)
				f.wait(30 * time.Minute)
			}
		})
	}
	// No clock is that far ahead. A name that lasted for such a time would stay for good.
	f := newFixture(t)
	s := f.tokens()
	wantToken(t, "one from further ahead than a token lasts", s, jane, "x", f.now.Add(lifetime+time.Second).Unix(), unaccounted)
}

// Nobody makes the store keep more than so many names of one person: whoever may ask the API server
// what somebody may do can make tokens up. What no longer fits is the longest ago, and T ends that.
// It is no bound on how many persons they make up (docs/token-webhook.md).
func TestSoManyTokensOfAPerson(t *testing.T) {
	f := newFixture(t)
	s := f.tokens()
	name := func(i int) string { return sessionstore.NameToken(fmt.Sprint(i), "", f.now) }
	start := f.now
	for i := range 1005 {
		// In no order of when they were issued.
		saw(t, s, jane, name(i*7%1005), "kubectl", start.Add(time.Duration(i*7%1005)*time.Second-time.Hour), start)
	}
	seen, err := f.server.ZMembers(prefix + ":{" + string(jane) + "}:tokens-seen")
	if err != nil || len(seen) != 1000 {
		t.Fatalf("%d names, %v, want 1000", len(seen), err)
	}
	for i := range 5 {
		if slices.Contains(seen, name(i)) {
			t.Errorf("the one that was issued as number %d is there, and a later one is not", i)
		}
	}
	if _, err := s.EndAll(t.Context(), jane); err != nil {
		t.Fatal(err)
	}
	for i := range 1005 {
		wantToken(t, fmt.Sprintf("number %d", i), s, jane, name(i), start.Add(time.Duration(i)*time.Second-time.Hour).Unix(), ended)
	}
}

// The clocks of krm-foyer and the API server are not the same, so a name stays for a minute after
// its token expired. After that the next sign-out drops it.
func TestEndedNamesStayForAMinuteMore(t *testing.T) {
	end := func(t *testing.T, s *sessionstore.Store, tok sessionstore.Token) {
		t.Helper()
		if err := s.End(t.Context(), sessionstore.ID{Person: jane, Handle: "x", Token: tok}); err != nil {
			t.Fatal(err)
		}
	}
	for name, signOut := range map[string]func(*testing.T, *fixture, *sessionstore.Store){
		"one session": func(t *testing.T, f *fixture, s *sessionstore.Store) {
			end(t, s, token(f.now.String(), "krm-foyer", f.now))
		},
		"everywhere": func(t *testing.T, _ *fixture, s *sessionstore.Store) {
			if _, err := s.EndAll(t.Context(), jane); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			s := f.tokens()
			early, late := token("early", "krm-foyer", f.now), token("late", "krm-foyer", f.now.Add(margin))
			end(t, s, early)
			end(t, s, late) // so that the key is there for long enough
			names := func() []string {
				names, err := f.server.ZMembers(prefix + ":{" + string(jane) + "}:tokens-ended")
				if err != nil {
					t.Fatal(err)
				}
				return names
			}
			f.wait(time.Hour + 59*time.Second)
			signOut(t, f, s)
			both(t, "59 seconds after it expired", s, jane, early, ended)
			f.wait(2 * time.Second)
			signOut(t, f, s)
			if slices.Contains(names(), early.ByID) || slices.Contains(names(), early.ByTime) {
				t.Error("a name is still there 61 seconds after its token expired")
			}
			if !slices.Contains(names(), late.ByID) {
				t.Error("a name is gone 56 seconds after its token expired")
			}
		})
	}
}

// What ended everything is there for as long as a token can be that it ended.
func TestEverywhereLastsAsLongAsTokens(t *testing.T) {
	f := newFixture(t)
	s := f.tokens()
	old := token("old", "kubectl", f.now.Add(margin))
	if _, err := s.EndAll(t.Context(), jane); err != nil {
		t.Fatal(err)
	}
	for range 50 {
		got, err := s.AskToken(t.Context(), jane, old.ByID, time.Unix(old.Issued, 0))
		if err != nil || (got != ended && got != unaccounted) {
			t.Fatalf("%v after signing out everywhere the token is %+v, %v", f.now, got, err)
		}
		f.wait(time.Hour)
	}
	if got := f.server.Keys(); len(got) != 1 {
		t.Errorf("there is still %q", got)
	}
	// Too old for the store to know, also of somebody who never signed out.
	wantToken(t, "a token older than any lasts", s, joe, "x", f.now.Add(-lifetime-margin).Unix(), unaccounted)
	wantToken(t, "one that is not", s, joe, "x", f.now.Add(-lifetime).Unix(), open)
}

// T is kept for longer than a lifetime: a token that the issuer's clock dated a margin ahead lasts
// that much longer, and then only T says that it ended.
func TestEverywhereAtTheEndOfATokensLife(t *testing.T) {
	f := newFixture(t)
	s := f.tokens()
	last := token("last", "kubectl", f.now.Add(margin))
	if _, err := s.EndAll(t.Context(), jane); err != nil {
		t.Fatal(err)
	}
	f.wait(lifetime - time.Second)
	for range 7 { // the last of these is when it expires
		both(t, f.now.Format(time.TimeOnly), s, jane, last, ended)
		f.wait(time.Second)
	}
	for range 10 {
		got, err := s.AskToken(t.Context(), jane, last.ByID, time.Unix(last.Issued, 0))
		if err != nil || (got != ended && got != unaccounted) {
			t.Errorf("%s: %+v, %v", f.now.Format(time.TimeOnly), got, err)
		}
		f.wait(time.Second)
	}
}

// An older sign-out that arrives late takes nothing back of a newer one.
func TestALateEverywhere(t *testing.T) {
	f := newFixture(t)
	s := f.tokens()
	behind := f.store(func(c *sessionstore.Config) {
		c.TokenLifetime = lifetime
		c.Now = func() time.Time { return f.now.Add(-time.Minute) }
	})
	before := token("before", "kubectl", f.now.Add(-time.Second))
	for _, store := range []*sessionstore.Store{s, behind} {
		if _, err := store.EndAll(t.Context(), jane); err != nil {
			t.Fatal(err)
		}
		both(t, "a token of before", s, jane, before, ended)
	}
}

// The store loses its data. No ended token comes back: nobody knows any more which ones ended,
// so none of before is accounted for. A session that begins after it is.
func TestTokensOfAStoreThatWasEmptied(t *testing.T) {
	f := newFixture(t)
	s := f.tokens()
	before, others := token("before", "kubectl", f.now), token("others", "kubectl", f.now)
	if _, err := s.EndAll(t.Context(), jane); err != nil {
		t.Fatal(err)
	}
	f.server.FlushAll()
	both(t, "the ended one, at once", s, jane, before, unaccounted)
	both(t, "somebody else's, at once", s, joe, others, unaccounted)
	again := token("again", "krm-foyer", f.now)
	f.mustRecord(s, sessionstore.ID{Person: jane, Handle: "again", Token: again}, f.record(time.Hour))
	both(t, "a new session's, at once", s, jane, again, ofSession)

	for range 2 { // also the next time somebody looks
		if err := s.BeginTokens(t.Context()); err != nil {
			t.Fatal(err)
		}
		both(t, "the ended one", s, jane, before, unaccounted)
		both(t, "somebody else's", s, joe, others, unaccounted)
		both(t, "a new session's", s, jane, again, ofSession)
		f.wait(2*margin + time.Second)
	}
	both(t, "one from after it", s, joe, token("new", "kubectl", f.now), open)
}

// The account begins a margin after the store was empty: the issuer's clock may be that much ahead,
// and a token may have ended just before.
func TestSinceHasAMargin(t *testing.T) {
	f := newFixture(t)
	s := f.store(func(c *sessionstore.Config) { c.TokenLifetime = lifetime })
	if err := s.BeginTokens(t.Context()); err != nil {
		t.Fatal(err)
	}
	began := f.now.Add(margin)
	f.wait(time.Minute)
	both(t, "issued as the margin ends", s, jane, token("last", "kubectl", began), unaccounted)
	both(t, "issued a second later", s, jane, token("first", "kubectl", began.Add(time.Second)), open)
}

// An issuer may give out one token twice. Then the last thing that happened to it counts.
func TestATokenThatIsGivenOutAgain(t *testing.T) {
	f := newFixture(t)
	s := f.tokens()
	same := token("same", "krm-foyer", f.now)
	id := sessionstore.ID{Person: jane, Handle: "one", Token: same}
	f.mustRecord(s, id, f.record(time.Hour))
	if err := s.End(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	id.Handle = "two"
	f.mustRecord(s, id, f.record(time.Hour))
	both(t, "in a new session", s, jane, same, ofSession)
	if _, err := s.EndAll(t.Context(), jane); err != nil {
		t.Fatal(err)
	}
	both(t, "after the end of that", s, jane, same, ended)
}

func saw(t *testing.T, s *sessionstore.Store, p sessionstore.Person, name, client string, issued, used time.Time) {
	t.Helper()
	if err := s.SawToken(t.Context(), p, sessionstore.Client{Name: name, Client: client, Issued: issued, Used: used}); err != nil {
		t.Fatal(err)
	}
}

func clients(t *testing.T, s *sessionstore.Store, p sessionstore.Person) []string {
	t.Helper()
	list, err := s.Clients(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range list {
		got = append(got, fmt.Sprintf("%s %d %d", c.Client, c.Issued.Unix(), c.Used.Unix()))
	}
	return got
}

// K4: who else uses her tokens, since when, and when last.
func TestClients(t *testing.T) {
	f := newFixture(t)
	s := f.tokens()
	since := f.now
	want := func(what string, p sessionstore.Person, list ...string) {
		t.Helper()
		if got := clients(t, s, p); strings.Join(got, ",") != strings.Join(list, ",") {
			t.Errorf("%s: %q, want %q", what, got, list)
		}
	}
	want("nobody", jane)
	saw(t, s, jane, "a", "kubectl", since, since)
	f.wait(time.Minute)
	saw(t, s, jane, "b", "argocd", since, f.now)
	line := func(client string, used time.Time) string {
		return fmt.Sprintf("%s %d %d", client, since.Unix(), used.Unix())
	}
	want("two", jane, line("argocd", since.Add(time.Minute)), line("kubectl", since))
	f.wait(time.Minute)
	saw(t, s, jane, "a", "kubectl", since, f.now)
	want("used again", jane, line("kubectl", since.Add(2*time.Minute)), line("argocd", since.Add(time.Minute)))
	want("of somebody else", joe)

	// A session that has the token is on the list of sessions, and not here.
	id := sessionstore.ID{Person: jane, Handle: "x", Token: sessionstore.Token{ByTime: "b", Issued: since.Unix(), Expires: f.now.Add(time.Hour).Unix()}}
	f.mustRecord(s, id, f.record(time.Hour))
	want("one in a session", jane, line("kubectl", since.Add(2*time.Minute)))

	if _, err := s.EndAll(t.Context(), jane); err != nil {
		t.Fatal(err)
	}
	want("after signing out everywhere", jane)
	// What was under way then arrives late. It ended, and does not come back.
	saw(t, s, jane, "a", "kubectl", since, f.now)
	saw(t, s, jane, "never seen before", "kubectl", since, f.now)
	want("after a late one", jane)
	wantToken(t, "the late one", s, jane, "a", since.Unix(), ended)

	f.wait(time.Minute)
	saw(t, s, jane, "c", strings.Repeat("é", 50), f.now, f.now)
	if got := clients(t, s, jane); len(got) != 1 || !strings.HasPrefix(got[0], strings.Repeat("é", 32)+" ") {
		t.Errorf("a long name: %q", got)
	}
}

// The list has an end, and so has what it costs.
func TestManyClients(t *testing.T) {
	f := newFixture(t)
	s := f.tokens()
	for i := range 50 {
		f.wait(time.Second)
		saw(t, s, jane, sessionstore.NameToken(fmt.Sprint(i), "", f.now), strings.Repeat("x", 500), f.now, f.now)
	}
	list, err := s.Clients(t.Context(), jane)
	if err != nil || len(list) != 20 {
		t.Fatalf("%d clients, %v, want the last 20", len(list), err)
	}
	if !list[0].Used.Equal(f.now) || !list[19].Used.Equal(f.now.Add(-19*time.Second)) {
		t.Errorf("the list is from %v to %v", list[0].Used, list[19].Used)
	}
	// And all of them end, those that are no longer on the list too.
	if _, err := s.EndAll(t.Context(), jane); err != nil {
		t.Fatal(err)
	}
	wantToken(t, "the first", s, jane, sessionstore.NameToken("0", "", f.now), f.now.Unix(), ended)
}

// Somebody else's value under any of the names keeps nobody signed in, and nobody out for good.
func TestTokensUnderAValueOfAnotherKind(t *testing.T) {
	for _, kind := range []string{"tokens-open", "tokens-seen", "tokens-ended", "tokens-upto", "clients"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			s := f.tokens()
			key := prefix + ":{" + string(jane) + "}:" + kind
			spoil := func() {
				t.Helper()
				f.server.Del(key)
				if kind == "clients" {
					_, _ = f.server.Lpush(key, "rubbish")
				} else if err := f.server.Set(key, "rubbish"); err != nil {
					t.Fatal(err)
				}
			}
			tok, kubectl := token("one", "krm-foyer", f.now), token("kube", "kubectl", f.now)
			id := sessionstore.ID{Person: jane, Handle: "one", Token: tok}

			spoil()
			f.mustRecord(s, id, f.record(time.Hour))
			spoil()
			if err := s.End(t.Context(), id); err != nil {
				t.Fatal(err)
			}
			wantEnded(t, s, id)
			both(t, "after the end of its session", s, jane, tok, ended)

			spoil()
			if kind == "tokens-ended" {
				both(t, "while nobody can see what ended", s, jane, tok, unaccounted)
			}
			saw(t, s, jane, kubectl.ByID, "kubectl", f.now, f.now)
			spoil()
			if _, err := s.EndAll(t.Context(), jane); err != nil {
				t.Fatal(err)
			}
			both(t, "the session's, after everywhere", s, jane, tok, ended)
			both(t, "kubectl's, after everywhere", s, jane, kubectl, ended)
			spoil()
			if got := clients(t, s, jane); len(got) != 0 {
				t.Errorf("the clients are %q", got)
			}

			spoil()
			f.wait(2*margin + time.Second)
			again := token("again", "krm-foyer", f.now)
			id = sessionstore.ID{Person: jane, Handle: "again", Token: again}
			f.mustRecord(s, id, f.record(time.Hour))
			wantOpen(t, s, id, f.record(time.Hour))
			if kind != "tokens-upto" { // which Record does not touch, and which a session goes before
				both(t, "a new session's", s, jane, again, ofSession)
			}
		})
	}
}

// The time since when the store accounts for tokens is no time: then it accounts for none, until
// somebody looks.
func TestSinceIsNoTime(t *testing.T) {
	f := newFixture(t)
	s := f.tokens()
	for _, spoil := range []func(){
		func() { _ = f.server.Set(prefix+":tokens-since", "rubbish") },
		func() {
			f.server.Del(prefix + ":tokens-since")
			_, _ = f.server.Lpush(prefix+":tokens-since", "rubbish")
		},
	} {
		spoil()
		tok := token("one", "kubectl", f.now)
		both(t, "before somebody looks", s, jane, tok, unaccounted)
		if err := s.BeginTokens(t.Context()); err != nil {
			t.Fatal(err)
		}
		both(t, "after that", s, jane, tok, unaccounted)
		f.wait(2*margin + time.Second)
		both(t, "a later one", s, jane, token("two", "kubectl", f.now), open)
	}
}

// Without a lifetime the store keeps nothing about tokens. All it does is remove what another
// krm-foyer says it knows of them.
func TestNoAccountOfTokens(t *testing.T) {
	f := newFixture(t)
	f.server.Server().SetPreHook(func(c *server.Peer, command string, args ...string) bool {
		if command == "ZUNIONSTORE" || command != "DEL" && strings.Contains(strings.Join(args, " "), "tokens-") {
			c.WriteError("NOPERM")
			return true
		}
		return false
	})
	s := f.store()
	if err := s.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginTokens(t.Context()); err != nil {
		t.Fatal(err)
	}
	id := sessionstore.ID{Person: jane, Handle: "one", Token: token("one", "krm-foyer", f.now)}
	f.mustRecord(s, id, f.record(time.Hour))
	if err := s.End(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EndAll(t.Context(), jane); err != nil {
		t.Fatal(err)
	}
	if left := f.server.Keys(); len(left) != 0 {
		t.Errorf("the store holds %q", left)
	}
}

// A sign-out at a pod without the webhook ends no token. So from then on nobody can say that a
// token of before was not ended: not while the webhook is turned on pod by pod, and not when it is
// turned off and on again.
func TestASignOutWithoutTheWebhook(t *testing.T) {
	for name, signOut := range map[string]func(*sessionstore.Store, sessionstore.ID) error{
		"one session": func(s *sessionstore.Store, id sessionstore.ID) error { return s.End(t.Context(), id) },
		"everywhere": func(s *sessionstore.Store, id sessionstore.ID) error {
			_, err := s.EndAll(t.Context(), id.Person)
			return err
		},
	} {
		for who, recordedWith := range map[string]bool{"a session from a pod with it": true, "a session from a pod without it": false} {
			t.Run(name+", "+who, func(t *testing.T) {
				f := newFixture(t)
				with, without := f.tokens(), f.store()
				ahead := f.now.Add(margin) // the issuer's clock
				hers, kubectl := token("hers", "krm-foyer", ahead), token("kube", "kubectl", ahead)
				id := sessionstore.ID{Person: jane, Handle: "one", Token: hers}
				if recordedWith {
					f.mustRecord(with, id, f.record(time.Hour))
				} else {
					f.mustRecord(without, id, f.record(time.Hour))
				}

				// Not confirmed while the store does not take that, too.
				f.server.Server().SetPreHook(func(c *server.Peer, command string, args ...string) bool {
					if command == "DEL" && slices.Contains(args, prefix+":tokens-since") {
						c.WriteError("NOPERM")
						return true
					}
					return false
				})
				if err := signOut(without, id); err == nil {
					t.Error("it is confirmed, and the store still says that it knows of every sign-out")
				}
				wantOpen(t, without, id, f.record(time.Hour)) // that goes first, and nothing has happened yet

				// A pod with the webhook begins anew at the worst moment.
				var once sync.Once
				f.server.Server().SetPreHook(func(_ *server.Peer, command string, _ ...string) bool {
					if command == "MULTI" {
						once.Do(func() {
							if f.server.Exists(prefix + ":tokens-since") {
								t.Error("the session ends before the store stops saying that it knows of every sign-out")
							}
							if err := with.BeginTokens(context.Background()); err != nil {
								t.Error(err)
							}
						})
					}
					return false
				})
				if err := signOut(without, id); err != nil {
					t.Fatal(err)
				}
				f.server.Server().SetPreHook(nil)
				if !f.server.Exists(prefix + ":tokens-since") {
					t.Fatal("no pod began between the two, so this shows nothing")
				}

				for range 2 {
					both(t, "her session's token", with, jane, hers, unaccounted)
					both(t, "her kubectl's", with, jane, kubectl, unaccounted)
					if err := with.BeginTokens(t.Context()); err != nil { // as a pod with it does every few seconds
						t.Fatal(err)
					}
					f.wait(2*margin + time.Second)
				}
				both(t, "a token from after that", with, jane, token("new", "kubectl", f.now), open)
			})
		}
	}
}

// What a store holds about tokens names nobody, and no token.
func TestWhatTheStoreHoldsOfTokens(t *testing.T) {
	f := newFixture(t)
	s := f.tokens()
	id := sessionstore.ID{Person: jane, Handle: "one", Token: token("secret-jti", "krm-foyer", f.now)}
	f.mustRecord(s, id, f.record(time.Hour))
	saw(t, s, jane, sessionstore.NameToken("other-jti", "", f.now), "kubectl", f.now, f.now)
	dump := f.server.Dump()
	for _, secret := range []string{"secret-jti", "other-jti", "kubectl", "issuer.test"} {
		if strings.Contains(dump, secret) {
			t.Errorf("the store holds %q:\n%s", secret, dump)
		}
	}
	// A record that somebody else put there is no list.
	key := prefix + ":{" + string(joe) + "}:clients"
	value, err := f.server.Get(prefix + ":{" + string(jane) + "}:clients")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.server.Set(key, value); err != nil {
		t.Fatal(err)
	}
	if got := clients(t, s, joe); len(got) != 0 {
		t.Errorf("the list of jane's clients, put under another name: %q", got)
	}
}

// Check finds out about a user who may not do what ending tokens needs, and leaves nothing.
func TestCheckOfTokens(t *testing.T) {
	f := newFixture(t)
	s := f.tokens()
	if err := s.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	if left := f.server.Keys(); len(left) != 1 || left[0] != prefix+":tokens-since" {
		t.Errorf("Check leaves %q", left)
	}
	// The first is for signing out everywhere. The second is for what Check does beside the rest,
	// and the answer comes when the rest is long done.
	for refused, step := range map[string]string{"ZUNIONSTORE": "remove all sessions", "ZREMRANGEBYRANK": "record who uses a token"} {
		f.server.Server().SetPreHook(func(c *server.Peer, command string, _ ...string) bool {
			if command != refused {
				return false
			}
			time.Sleep(200 * time.Millisecond)
			c.WriteError("NOPERM this user has no permissions to run the '" + strings.ToLower(refused) + "' command")
			return true
		})
		if err := s.Check(t.Context()); err == nil || !strings.Contains(err.Error(), step) {
			t.Errorf("Check says of a user without %s: %v", refused, err)
		}
	}
}

// slow passes on to addr, and each part of an answer comes d later.
func slow(t *testing.T, addr string, d time.Duration) string {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			from, err := l.Accept()
			if err != nil {
				return
			}
			to, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", addr)
			if err != nil {
				_ = from.Close()
				continue
			}
			go func() { _, _ = io.Copy(to, from); _ = to.Close() }()
			go func() {
				defer func() { _ = from.Close() }()
				answer := make([]byte, 1<<16)
				for {
					n, err := to.Read(answer)
					if err != nil {
						return
					}
					time.Sleep(d)
					if _, err := from.Write(answer[:n]); err != nil {
						return
					}
				}
			}()
		}
	}()
	return l.Addr().String()
}

// docs/session-store.md says how slow a Valkey may be. krm-foyer gives Check five seconds, and does
// not serve before it has succeeded.
func TestCheckWithASlowStore(t *testing.T) {
	for name, kept := range map[string]time.Duration{"without the webhook": 0, "with it": lifetime} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			s := f.store(func(c *sessionstore.Config) {
				c.Address, c.TokenLifetime = slow(t, f.server.Addr(), 200*time.Millisecond), kept
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			start := time.Now()
			if err := s.Check(ctx); err != nil {
				t.Errorf("after %v: %v", time.Since(start), err)
			}
			t.Logf("it took %v", time.Since(start))
		})
	}
}

// A Valkey in cluster mode takes everything a Store does, as long as one server has all the slots:
// no step and no command names keys of two. Every other test checks that too, where it has no hook
// of its own.
func TestEveryStepIsInOneSlot(t *testing.T) {
	for name, kept := range map[string]time.Duration{"without the webhook": 0, "with it": lifetime} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			seen := f.oneSlotEach()
			s := f.store(func(c *sessionstore.Config) { c.TokenLifetime = kept })
			if err := s.Check(t.Context()); err != nil {
				t.Fatal(err)
			}
			id := sessionstore.ID{Person: jane, Handle: "one", Token: token("one", "krm-foyer", f.now)}
			everything := func() {
				t.Helper()
				f.mustRecord(s, id, f.record(time.Hour))
				if err := s.Used(t.Context(), id, f.record(time.Hour)); err != nil {
					t.Fatal(err)
				}
				saw(t, s, jane, "x", "kubectl", f.now, f.now)
				clients(t, s, jane)
				if _, err := s.AskToken(t.Context(), jane, "x", f.now); err != nil {
					t.Fatal(err)
				}
				if _, _, err := s.List(t.Context(), jane, 10); err != nil {
					t.Fatal(err)
				}
				if err := s.End(t.Context(), id); err != nil {
					t.Fatal(err)
				}
				f.mustRecord(s, id, f.record(time.Hour))
				if _, err := s.EndAll(t.Context(), jane); err != nil {
					t.Fatal(err)
				}
			}
			everything()
			// And what it does about somebody else's values.
			for _, kind := range []string{"sessions", "tokens-open", "tokens-seen", "tokens-ended", "tokens-upto"} {
				key := prefix + ":{" + string(jane) + "}:" + kind
				f.server.Del(key)
				if err := f.server.Set(key, "rubbish"); err != nil {
					t.Fatal(err)
				}
				everything()
				f.server.Del(key)
			}
			want := []string{"ZADD", "DEL", "ZREM", "ZRANGE"}
			if kept > 0 {
				want = append(want, "ZUNIONSTORE")
			}
			for _, command := range want {
				if !slices.Contains(seen(), command) {
					t.Errorf("no %s was seen in a step, so this tests less than it says", command)
				}
			}
		})
	}
}
