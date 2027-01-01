package sessionstore_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"

	"github.com/ConfigButler/krm-foyer/internal/session"
	"github.com/ConfigButler/krm-foyer/internal/sessionstore"
)

// miniredis stands in for Valkey. Three things it does not do, and the e2e suite tests on a
// real one: users with a part of the keys and commands, data on disk, and refusing a write
// when its memory is full.

var (
	jane = sessionstore.PersonOf("https://issuer.test", "jane")
	joe  = sessionstore.PersonOf("https://issuer.test", "joe")
)

const prefix = "foyer"

// fixture is a Valkey and a clock they all share: the server's, and that of every Store.
type fixture struct {
	t      *testing.T
	server *miniredis.Miniredis
	now    time.Time
	keys   string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, server: miniredis.RunT(t), now: time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC), keys: newKey()}
	f.server.SetTime(f.now)
	f.server.ClockTTL(true)
	return f
}

func (f *fixture) wait(d time.Duration) {
	f.now = f.now.Add(d)
	f.server.SetTime(f.now)
}

func newKey() string {
	raw := make([]byte, session.KeySize)
	_, _ = rand.Read(raw)
	return base64.StdEncoding.EncodeToString(raw)
}

// store is one pod's Store, with the fixture's keys unless change gives others.
func (f *fixture) store(change ...func(*sessionstore.Config)) *sessionstore.Store {
	f.t.Helper()
	keys, err := session.ParseKeys([]byte(f.keys))
	if err != nil {
		f.t.Fatal(err)
	}
	cfg := sessionstore.Config{
		Address: f.server.Addr(), KeyPrefix: prefix, Sealer: keys.For(session.SessionRecord),
		Now: func() time.Time { return f.now },
	}
	for _, c := range change {
		c(&cfg)
	}
	s, err := sessionstore.New(cfg)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = s.Close() })
	return s
}

func (f *fixture) record(lasts time.Duration) sessionstore.Record {
	return sessionstore.Record{Began: f.now, Ends: f.now.Add(lasts), Used: f.now, Device: "Firefox on Linux"}
}

func (f *fixture) mustRecord(s *sessionstore.Store, id sessionstore.ID, rec sessionstore.Record) {
	f.t.Helper()
	if err := s.Record(f.t.Context(), id, rec); err != nil {
		f.t.Fatal(err)
	}
}

func wantEnded(t *testing.T, s *sessionstore.Store, id sessionstore.ID) {
	t.Helper()
	if rec, err := s.Ask(t.Context(), id); !errors.Is(err, sessionstore.ErrEnded) {
		t.Errorf("Ask(%s) = %+v, %v, want ErrEnded", id.Handle, rec, err)
	}
}

func wantOpen(t *testing.T, s *sessionstore.Store, id sessionstore.ID, want sessionstore.Record) {
	t.Helper()
	got, err := s.Ask(t.Context(), id)
	if err != nil {
		t.Errorf("Ask(%s) = %v, want it open", id.Handle, err)
		return
	}
	if !got.Began.Equal(want.Began) || !got.Ends.Equal(want.Ends) || !got.Used.Equal(want.Used) || got.Device != want.Device {
		t.Errorf("Ask(%s) = %+v, want %+v", id.Handle, got, want)
	}
}

func handles(t *testing.T, s *sessionstore.Store, p sessionstore.Person) []string {
	t.Helper()
	open, err := s.List(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, o := range open {
		got = append(got, o.Handle)
	}
	return got
}

func TestPersonOf(t *testing.T) {
	// Written out: another function of the same two strings would lose everybody's
	// sessions, and whatever else reads the store.
	if got, want := jane, sessionstore.Person("nrVmcOrq2x21ZbFf7xRxXjJrwxDFnovkHwOoUUxZ75k"); got != want {
		t.Errorf("PersonOf = %q, want %q", got, want)
	}
	if sessionstore.PersonOf("https://a.test/x", "y") == sessionstore.PersonOf("https://a.test/", "xy") {
		t.Error("an issuer and a subject that run together to the same text are the same person")
	}
}

func TestASessionIsOpenUntilItEnds(t *testing.T) {
	f := newFixture(t)
	one, other := f.store(), f.store()
	id := sessionstore.ID{Person: jane, Handle: "laptop"}
	wantEnded(t, one, id)
	rec := f.record(time.Hour)
	f.mustRecord(one, id, rec)
	wantOpen(t, other, id, rec)
	// The same handle under another person is another session.
	wantEnded(t, other, sessionstore.ID{Person: joe, Handle: "laptop"})

	if err := one.End(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	wantEnded(t, other, id)
	if err := one.End(t.Context(), id); err != nil {
		t.Errorf("ending a session that has ended: %v", err)
	}
	if left := f.server.Keys(); len(left) != 0 {
		t.Errorf("the store still holds %q", left)
	}
}

func TestEverythingExpiresByItself(t *testing.T) {
	f := newFixture(t)
	s := f.store()
	short, long := sessionstore.ID{Person: jane, Handle: "short"}, sessionstore.ID{Person: jane, Handle: "long"}
	// Recorded longest first: a later, shorter session must not shorten the index.
	f.mustRecord(s, long, f.record(3*time.Hour))
	f.mustRecord(s, short, f.record(time.Hour+time.Millisecond))

	f.wait(time.Hour)
	if got := handles(t, s, jane); !slices.Equal(got, []string{"short", "long"}) {
		t.Errorf("a moment before the short session ends, List = %q", got)
	}
	f.wait(time.Second)
	wantEnded(t, s, short)
	if got := handles(t, s, jane); !slices.Equal(got, []string{"long"}) {
		t.Errorf("after the short session ended, List = %q", got)
	}
	f.wait(2 * time.Hour)
	if left := f.server.Keys(); len(left) != 0 {
		t.Errorf("after every session ended the store still holds %q", left)
	}
	if err := s.Record(t.Context(), short, f.record(0)); err == nil {
		t.Error("recorded a session that has ended already")
	}
}

// A later session keeps the index for as long as it lasts, and clears out the handles of
// those that expired: a person who signs in every day does not get a list that only grows.
func TestTheIndexFollowsItsSessions(t *testing.T) {
	f := newFixture(t)
	s := f.store()
	for day := range 20 {
		id := sessionstore.ID{Person: jane, Handle: string(rune('a' + day))}
		f.mustRecord(s, id, f.record(8*time.Hour))
		f.wait(5 * time.Hour)
		wantOpen(t, s, id, sessionstore.Record{Began: f.now.Add(-5 * time.Hour), Ends: f.now.Add(3 * time.Hour), Used: f.now.Add(-5 * time.Hour), Device: "Firefox on Linux"})
		members, err := f.server.ZMembers(prefix + ":{" + string(jane) + "}:sessions")
		if err != nil || len(members) > 2 {
			t.Fatalf("the index holds %q, %v, want at most the last two", members, err)
		}
	}
}

func TestUsedNeverBringsASessionBack(t *testing.T) {
	f := newFixture(t)
	s := f.store()
	id := sessionstore.ID{Person: jane, Handle: "laptop"}
	rec := f.record(time.Hour)
	f.mustRecord(s, id, rec)

	f.wait(40 * time.Minute)
	rec.Used = f.now
	if err := s.Used(t.Context(), id, rec); err != nil {
		t.Fatal(err)
	}
	wantOpen(t, s, id, rec)
	// It lasts no longer for it.
	f.wait(20 * time.Minute)
	wantEnded(t, s, id)

	f.mustRecord(s, id, f.record(time.Hour))
	if err := s.End(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if err := s.Used(t.Context(), id, rec); !errors.Is(err, sessionstore.ErrEnded) {
		t.Errorf("Used on an ended session = %v, want ErrEnded", err)
	}
	wantEnded(t, s, id)
	if left := f.server.Keys(); len(left) != 0 {
		t.Errorf("Used wrote %q for an ended session", left)
	}
}

func TestEndAllLeavesOthersAlone(t *testing.T) {
	f := newFixture(t)
	s := f.store()
	rec := f.record(time.Hour)
	for _, h := range []string{"laptop", "phone"} {
		f.mustRecord(s, sessionstore.ID{Person: jane, Handle: h}, rec)
	}
	f.mustRecord(s, sessionstore.ID{Person: joe, Handle: "desk"}, rec)
	ended, err := s.EndAll(t.Context(), jane)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(ended)
	if !slices.Equal(ended, []string{"laptop", "phone"}) {
		t.Errorf("EndAll = %q", ended)
	}
	for _, h := range ended {
		wantEnded(t, s, sessionstore.ID{Person: jane, Handle: h})
	}
	wantOpen(t, s, sessionstore.ID{Person: joe, Handle: "desk"}, rec)
	if ended, err := s.EndAll(t.Context(), jane); err != nil || len(ended) != 0 {
		t.Errorf("EndAll for a person without sessions = %q, %v", ended, err)
	}
}

// A person signs in while all their sessions are being ended. Either the new session is
// ended too, or it stays and is in the list: never one that is open and that the next
// "everywhere" would miss.
func TestALoginDuringEndAll(t *testing.T) {
	f := newFixture(t)
	s, other := f.store(), f.store()
	rec := f.record(time.Hour)
	before, during := sessionstore.ID{Person: jane, Handle: "before"}, sessionstore.ID{Person: jane, Handle: "during"}
	f.mustRecord(s, before, rec)
	var once atomic.Bool
	f.server.Server().SetPreHook(func(_ *server.Peer, command string, _ ...string) bool {
		// EndAll has read the list, and is about to remove what was in it.
		if command == "MULTI" && once.CompareAndSwap(false, true) {
			f.mustRecord(other, during, rec)
		}
		return false
	})
	ended, err := s.EndAll(t.Context(), jane)
	f.server.Server().SetPreHook(nil)
	if err != nil {
		t.Fatal(err)
	}
	wantEnded(t, s, before)
	if slices.Contains(ended, "during") {
		wantEnded(t, s, during)
	} else {
		wantOpen(t, s, during, rec)
		if got := handles(t, s, jane); !slices.Equal(got, []string{"during"}) {
			t.Errorf("List = %q, and the new session is open", got)
		}
	}
	// One after it stays.
	f.mustRecord(other, during, rec)
	wantOpen(t, s, during, rec)
}

// What somebody can do who can write to the store, and does not have the session keys.
func TestWritingToTheStoreMakesNoSession(t *testing.T) {
	f := newFixture(t)
	s := f.store()
	rec := f.record(time.Hour)
	victim, mine := sessionstore.ID{Person: jane, Handle: "victim"}, sessionstore.ID{Person: joe, Handle: "mine"}
	index := func(id sessionstore.ID) string { return prefix + ":{" + string(id.Person) + "}:sessions" }
	record := func(id sessionstore.ID) string {
		return prefix + ":{" + string(id.Person) + "}:session:" + id.Handle
	}
	f.mustRecord(s, mine, rec)
	f.mustRecord(s, victim, rec)
	sealed, err := f.server.Get(record(mine))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.End(t.Context(), victim); err != nil {
		t.Fatal(err)
	}
	forger := f.store(func(cfg *sessionstore.Config) {
		keys, err := session.ParseKeys([]byte(newKey()))
		if err != nil {
			t.Fatal(err)
		}
		cfg.Sealer = keys.For(session.SessionRecord)
	})
	sameKeys, err := session.ParseKeys([]byte(f.keys))
	if err != nil {
		t.Fatal(err)
	}
	for name, plant := range map[string]func(){
		"a record of another session": func() { _ = f.server.Set(record(victim), sealed) },
		"a record written by hand":    func() { _ = f.server.Set(record(victim), `{"iat":1,"exp":9999999999}`) },
		"a record of another type":    func() { f.server.HSet(record(victim), "exp", "9999999999") },
		"a record sealed with another key": func() {
			if err := forger.Record(t.Context(), victim, rec); err != nil {
				t.Fatal(err)
			}
		},
		"a value sealed for a cookie": func() {
			_ = f.server.Set(record(victim), string(sameKeys.For(session.SessionCookie).Seal([]byte(`{"exp":9999999999}`), record(victim))))
		},
		"nothing but a place in the index": func() {},
	} {
		t.Run(name, func(t *testing.T) {
			f.server.Del(record(victim))
			plant()
			if _, err := f.server.ZAdd(index(victim), 9999999999, victim.Handle); err != nil {
				t.Fatal(err)
			}
			wantEnded(t, s, victim)
			if got := handles(t, s, jane); len(got) != 0 {
				t.Errorf("List = %q", got)
			}
		})
	}
	// An index that is lost or broken ends the sessions in it: a session that "everywhere"
	// would miss is not open.
	f.server.Del(index(mine))
	wantEnded(t, s, mine)
	_ = f.server.Set(index(mine), "mine")
	wantEnded(t, s, mine)
}

// The store holds no name and no label that anybody can read.
func TestWhatTheStoreHolds(t *testing.T) {
	f := newFixture(t)
	s := f.store()
	f.mustRecord(s, sessionstore.ID{Person: jane, Handle: "laptop"}, f.record(time.Hour))
	dump := f.server.Dump()
	for _, secret := range []string{"jane", "issuer.test", "Firefox", "Linux"} {
		if strings.Contains(dump, secret) {
			t.Errorf("the store holds %q:\n%s", secret, dump)
		}
	}
	for _, key := range f.server.Keys() {
		if !strings.HasPrefix(key, prefix+":{"+string(jane)+"}:") {
			t.Errorf("key %q is not under the person's prefix", key)
		}
		if f.server.TTL(key) <= 0 {
			t.Errorf("key %q never expires", key)
		}
	}
}

// Every answer that is not one is an error of its own, and not "the session has ended".
func TestAStoreThatCannotBeAsked(t *testing.T) {
	f := newFixture(t)
	s := f.store()
	id := sessionstore.ID{Person: jane, Handle: "laptop"}
	rec := f.record(time.Hour)
	f.mustRecord(s, id, rec)
	fails := func(t *testing.T) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		for name, do := range map[string]func() error{
			"Ask":    func() error { _, err := s.Ask(ctx, id); return err },
			"Record": func() error { return s.Record(ctx, id, rec) },
			"Used":   func() error { return s.Used(ctx, id, rec) },
			"End":    func() error { return s.End(ctx, id) },
			"EndAll": func() error { _, err := s.EndAll(ctx, jane); return err },
			"List":   func() error { _, err := s.List(ctx, jane); return err },
			"Check":  func() error { return s.Check(ctx) },
		} {
			if err := do(); err == nil || errors.Is(err, sessionstore.ErrEnded) {
				t.Errorf("%s = %v, want an error that is not ErrEnded", name, err)
			}
		}
	}
	t.Run("it refuses", func(t *testing.T) {
		f.server.SetError("LOADING Valkey is loading the dataset in memory")
		defer f.server.SetError("")
		fails(t)
	})
	t.Run("it does not answer", func(t *testing.T) {
		stop := make(chan struct{})
		f.server.Server().SetPreHook(func(*server.Peer, string, ...string) bool { <-stop; return true })
		defer f.server.Server().SetPreHook(nil)
		defer close(stop)
		start := time.Now()
		fails(t)
		if took := time.Since(start); took > 2*time.Second {
			t.Errorf("seven calls with 300 ms between them took %v", took)
		}
	})
	t.Run("it is gone", func(t *testing.T) {
		f.server.Close()
		fails(t)
	})
	t.Run("it is back", func(t *testing.T) {
		if err := f.server.Restart(); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := s.Ask(t.Context(), id); err == nil || errors.Is(err, sessionstore.ErrEnded) {
				return
			} else if time.Now().After(deadline) {
				t.Fatal(err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
}

// A restart breaks every open connection. The next question finds a new one.
func TestARestartBreaksNoQuestion(t *testing.T) {
	f := newFixture(t)
	s := f.store()
	id := sessionstore.ID{Person: jane, Handle: "laptop"}
	rec := f.record(time.Hour)
	f.mustRecord(s, id, rec)
	errs := make(chan error)
	const atOnce = 32
	for range atOnce {
		go func() { _, err := s.Ask(t.Context(), id); errs <- err }()
	}
	for range atOnce {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	f.server.Close()
	if err := f.server.Restart(); err != nil {
		t.Fatal(err)
	}
	wantOpen(t, s, id, rec)
	if err := s.End(t.Context(), id); err != nil {
		t.Error(err)
	}
}

func TestCheck(t *testing.T) {
	f := newFixture(t)
	s := f.store()
	if err := s.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	if left := f.server.Keys(); len(left) != 0 {
		t.Errorf("Check left %q", left)
	}
	// It uses every command a Store ever uses: one that is refused fails the check, and
	// not somebody's logout.
	commands := func(do func()) map[string]bool {
		seen := map[string]bool{}
		f.server.Server().SetPreHook(func(_ *server.Peer, command string, _ ...string) bool { seen[command] = true; return false })
		do()
		f.server.Server().SetPreHook(nil)
		return seen
	}
	checked := commands(func() { _ = s.Check(t.Context()) })
	id, rec := sessionstore.ID{Person: jane, Handle: "laptop"}, f.record(time.Hour)
	used := commands(func() {
		_ = s.Record(t.Context(), id, rec)
		_, _ = s.Ask(t.Context(), id)
		_ = s.Used(t.Context(), id, rec)
		_, _ = s.List(t.Context(), jane)
		_ = s.End(t.Context(), id)
		_, _ = s.EndAll(t.Context(), jane)
	})
	for command := range used {
		if !checked[command] {
			t.Errorf("Check does not use %s", command)
		}
		t.Run("without "+command, func(t *testing.T) {
			f.server.Server().SetPreHook(func(c *server.Peer, got string, _ ...string) bool {
				if got == command {
					c.WriteError("NOPERM User krm-foyer has no permissions to run the '" + strings.ToLower(got) + "' command")
				}
				return got == command
			})
			defer f.server.Server().SetPreHook(nil)
			if err := s.Check(t.Context()); err == nil {
				t.Errorf("Check passes for a user who may not use %s", command)
			}
		})
	}
}

func TestNewRefuses(t *testing.T) {
	sealer, err := session.ParseKeys([]byte(newKey()))
	if err != nil {
		t.Fatal(err)
	}
	good := sessionstore.Config{Address: "valkey.test:6379", KeyPrefix: prefix, Sealer: sealer.For(session.SessionRecord)}
	for name, change := range map[string]func(*sessionstore.Config){
		"no address":               func(c *sessionstore.Config) { c.Address = "" },
		"no prefix":                func(c *sessionstore.Config) { c.KeyPrefix = "" },
		"a prefix with braces":     func(c *sessionstore.Config) { c.KeyPrefix = "{foyer}" },
		"a prefix with a wildcard": func(c *sessionstore.Config) { c.KeyPrefix = "foyer*" },
		"a prefix with a space":    func(c *sessionstore.Config) { c.KeyPrefix = "foyer ~*" },
		"a prefix without an end":  func(c *sessionstore.Config) { c.KeyPrefix = strings.Repeat("x", 65) },
		"nothing to seal with":     func(c *sessionstore.Config) { c.Sealer = nil },
	} {
		cfg := good
		change(&cfg)
		if s, err := sessionstore.New(cfg); err == nil {
			_ = s.Close()
			t.Errorf("New accepts %s", name)
		}
	}
	s, err := sessionstore.New(good)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
}

// A wrong password is an error, and the error does not repeat it.
func TestThePassword(t *testing.T) {
	f := newFixture(t)
	f.server.RequireUserAuth("krm-foyer", "right-password")
	with := func(username, password string) *sessionstore.Store {
		return f.store(func(c *sessionstore.Config) { c.Username, c.Password = username, password })
	}
	if err := with("krm-foyer", "right-password").Check(t.Context()); err != nil {
		t.Error(err)
	}
	for _, s := range []*sessionstore.Store{with("krm-foyer", "wrong-password"), with("", ""), with("somebody", "right-password")} {
		err := s.Check(t.Context())
		if err == nil {
			t.Error("Check passes without the right user and password")
		} else if strings.Contains(err.Error(), "-password") {
			t.Errorf("the error repeats the password: %v", err)
		}
	}
}

