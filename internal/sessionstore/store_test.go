package sessionstore_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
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
	f.oneSlotEach()
	return f
}

// oneSlotEach has the test fail when a step, or a command with several keys, names keys of two
// slots. A Valkey in cluster mode refuses that, also one that has all the slots, and miniredis
// does not. It returns the commands that were in a step or had several keys. A test that sets a
// hook of its own takes this one away.
func (f *fixture) oneSlotEach() (seen func() []string) {
	type step struct {
		open bool
		// watched and named are the keys of what is watched, and of the step.
		watched, named []string
	}
	var mu sync.Mutex
	steps, several := map[*server.Peer]*step{}, []string{}
	// slot is what decides the slot of a key: what is in braces, or all of it.
	slot := func(key string) string {
		if _, rest, ok := strings.Cut(key, "{"); ok {
			if tag, _, ok := strings.Cut(rest, "}"); ok && tag != "" {
				return tag
			}
		}
		return key
	}
	together := func(what string, keys []string) {
		for _, key := range keys {
			if slot(key) != slot(keys[0]) {
				f.t.Errorf("%s names %q, which are of two slots", what, keys)
				return
			}
		}
	}
	f.server.Server().SetPreHook(func(c *server.Peer, command string, args ...string) bool {
		mu.Lock()
		defer mu.Unlock()
		at := steps[c]
		if at == nil {
			at = &step{}
			steps[c] = at
		}
		var keys []string
		for _, arg := range args {
			if strings.HasPrefix(arg, prefix+":") {
				keys = append(keys, arg)
			}
		}
		together(command, keys)
		if at.open || len(keys) > 1 {
			several = append(several, command)
		}
		switch command {
		case "MULTI":
			at.open = true
		case "EXEC", "DISCARD":
			together("a step", append(at.watched, at.named...))
			*at = step{}
		case "UNWATCH":
			at.watched = nil
		case "WATCH":
			at.watched = append(at.watched, keys...)
		default:
			if at.open {
				at.named = append(at.named, keys...)
			}
		}
		return false
	})
	return func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(several) }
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
	open, total, err := s.List(t.Context(), p, 10)
	if err != nil {
		t.Fatal(err)
	}
	if total != len(open) {
		t.Errorf("List says there are %d sessions, and returns %d", total, len(open))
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
	f.mustRecord(s, short, f.record(time.Hour+time.Second))

	f.wait(time.Hour)
	if got := handles(t, s, jane); !slices.Equal(got, []string{"long", "short"}) {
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
	if left := f.server.Keys(); len(left) != 0 {
		t.Errorf("%q outlive the session", left)
	}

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
// ended too, or it stays: it is never ended without EndAll saying so.
func TestALoginDuringEndAll(t *testing.T) {
	f := newFixture(t)
	s, other := f.store(), f.store()
	rec := f.record(time.Hour)
	before, during := sessionstore.ID{Person: jane, Handle: "before"}, sessionstore.ID{Person: jane, Handle: "during"}
	f.mustRecord(s, before, rec)
	var once atomic.Bool
	f.server.Server().SetPreHook(func(_ *server.Peer, command string, _ ...string) bool {
		if command == "DEL" && once.CompareAndSwap(false, true) {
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
	}
	// One after it stays.
	after := sessionstore.ID{Person: jane, Handle: "after"}
	f.mustRecord(other, after, rec)
	wantOpen(t, s, after, rec)
}

// Somebody can sign in very often. The list stays short and says how many there are, and
// "everywhere" still means all of them.
func TestManySessions(t *testing.T) {
	f := newFixture(t)
	s := f.store()
	const many, limit = 1234, 20
	ids := make([]sessionstore.ID, many)
	for i := range ids {
		ids[i] = sessionstore.ID{Person: jane, Handle: fmt.Sprintf("session-%04d", i)}
		f.mustRecord(s, ids[i], f.record(time.Hour+time.Duration(i)*time.Second))
	}
	open, total, err := s.List(t.Context(), jane, limit)
	if err != nil || len(open) != limit || total != many {
		t.Fatalf("List returns %d sessions of %d, %v, want %d of %d", len(open), total, err, limit, many)
	}
	for i, o := range open {
		if want := ids[many-1-i].Handle; o.Handle != want {
			t.Errorf("session %d in the list is %s, want %s: the one that ends last comes first", i, o.Handle, want)
		}
	}
	// The expired ones are not counted, also while their place in the index is still there.
	f.wait(time.Hour + 999*time.Second)
	if _, total, err := s.List(t.Context(), jane, limit); err != nil || total != many-1000 {
		t.Errorf("after 1000 of them expired, List counts %d, %v", total, err)
	}

	ended, err := s.EndAll(t.Context(), jane)
	if err != nil || len(ended) != many {
		t.Fatalf("EndAll ended %d, %v, want %d", len(ended), err, many)
	}
	for _, id := range ids {
		wantEnded(t, s, id)
	}
	if left := f.server.Keys(); len(left) != 0 {
		t.Errorf("EndAll left %d keys", len(left))
	}
}

// lossy passes connections on to the server, and can lose the answer to an EXEC: the server
// has done it, and the client does not hear so.
type lossy struct {
	addr string
	// shut refuses new connections, and leaves those that are open.
	shut func()
	// lose says whether this answer gets lost. It is called when the server has answered.
	lose atomic.Pointer[func() bool]
	// answered is how many bytes the server has sent.
	answered atomic.Int64
	// hold is called when an EXEC is on its way, with the connection of whoever sent it. It goes
	// on when hold returns, also if that connection is closed by then: that takes nothing back.
	hold atomic.Pointer[func(client net.Conn)]
	// hangs is a server that takes connections and questions, and answers nothing.
	hangs atomic.Bool
	// accepted is how many connections were opened, open is how many there are, and most is how
	// many there were at once.
	accepted, open, most atomic.Int64
	// gone is how many times the server was replaced by another at the same address. Whatever
	// is sent on a connection from before that reaches nobody, and no answer says so.
	gone atomic.Int64
}

func newLossy(t *testing.T, server string) *lossy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // closed below
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	l := &lossy{addr: ln.Addr().String(), shut: func() { _ = ln.Close() }}
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			go l.pass(client, server)
		}
	}()
	return l
}

func (l *lossy) pass(client net.Conn, server string) {
	defer func() { _ = client.Close() }()
	up, err := net.Dial("tcp", server) //nolint:noctx // closed below
	if err != nil {
		return
	}
	defer func() { _ = up.Close() }()
	l.accepted.Add(1)
	now := l.open.Add(1)
	for most := l.most.Load(); now > most && !l.most.CompareAndSwap(most, now); most = l.most.Load() {
	}
	opened := l.gone.Load()
	// The client sends a question and waits for the answer, so a question is in one piece.
	var exec atomic.Bool
	go func() {
		defer l.open.Add(-1)
		// The server still answers what it was sent before this.
		defer func() { _ = up.(*net.TCPConn).CloseWrite() }()
		in := make([]byte, 64<<10)
		for {
			n, err := client.Read(in)
			if err != nil {
				return
			}
			if l.gone.Load() != opened || l.hangs.Load() {
				continue
			}
			exec.Store(bytes.Contains(bytes.ToLower(in[:n]), []byte("\r\nexec\r\n")))
			if hold := l.hold.Load(); exec.Load() && hold != nil {
				(*hold)(client)
			}
			if _, err := up.Write(in[:n]); err != nil {
				return
			}
		}
	}()
	out := make([]byte, 64<<10)
	for {
		n, err := up.Read(out)
		if err != nil {
			return
		}
		l.answered.Add(int64(n))
		// Only the answer to an EXEC is a list.
		if lose := l.lose.Load(); exec.Load() && lose != nil && bytes.Contains(out[:n], []byte("*")) && (*lose)() {
			return
		}
		if _, err := client.Write(out[:n]); err != nil {
			return
		}
	}
}

// The step ran, and its answer got lost. So an error is not "nothing was ended", and trying
// again succeeds.
func TestEndAllWhoseAnswerIsLost(t *testing.T) {
	f := newFixture(t)
	between := newLossy(t, f.server.Addr())
	s, other := f.store(func(c *sessionstore.Config) { c.Address = between.addr }), f.store()
	id := sessionstore.ID{Person: jane, Handle: "laptop"}
	f.mustRecord(other, id, f.record(time.Hour))

	always := func() bool { return true }
	between.lose.Store(&always)
	if ended, err := s.EndAll(t.Context(), jane); err == nil {
		t.Fatalf("EndAll = %q without an answer", ended)
	}
	wantEnded(t, other, id)
	between.lose.Store(nil)
	if _, err := s.EndAll(t.Context(), jane); err != nil {
		t.Errorf("trying again: %v", err)
	}
	wantEnded(t, other, id)
}

// A login's record is written, its answer gets lost, somebody ends all sessions of the
// person, and the record is sent again. The login was still going on, so it may
// stay. But it is in the list, and the next "everywhere" ends it.
func TestARetriedRecordIsNeverHidden(t *testing.T) {
	f := newFixture(t)
	between := newLossy(t, f.server.Addr())
	s, other := f.store(func(c *sessionstore.Config) { c.Address = between.addr }), f.store()
	before, during := sessionstore.ID{Person: jane, Handle: "before"}, sessionstore.ID{Person: jane, Handle: "during"}
	rec := f.record(time.Hour)
	f.mustRecord(other, before, rec)

	tries := 0
	first := func() bool {
		tries++
		if tries > 1 {
			return false
		}
		if _, err := other.EndAll(context.Background(), jane); err != nil {
			t.Error(err)
		}
		return true
	}
	between.lose.Store(&first)
	f.mustRecord(s, during, rec)
	if tries != 2 {
		t.Fatalf("the record was sent %d times, so this tests nothing", tries)
	}
	wantEnded(t, other, before)
	wantOpen(t, other, during, rec)
	if got := handles(t, other, jane); !slices.Equal(got, []string{"during"}) {
		t.Errorf("List = %q, and the session is open", got)
	}
	if _, err := other.EndAll(t.Context(), jane); err != nil {
		t.Fatal(err)
	}
	wantEnded(t, other, during)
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

// Somebody put something else where a person's index was. None of their sessions is open then
// (above). Ending them succeeds all the same, and so does signing in.
func TestAnIndexOfAnotherType(t *testing.T) {
	f := newFixture(t)
	s, other := f.store(), f.store()
	rec := f.record(time.Hour)
	before, after := sessionstore.ID{Person: jane, Handle: "before"}, sessionstore.ID{Person: jane, Handle: "after"}
	index := prefix + ":{" + string(jane) + "}:sessions"
	for name, plant := range map[string]func(){
		"a string": func() { _ = f.server.Set(index, "x") },
		"a hash":   func() { f.server.HSet(index, "before", "1") },
		"a list":   func() { _, _ = f.server.RPush(index, "before") },
		"a set":    func() { _, _ = f.server.SAdd(index, "before") },
	} {
		t.Run(name, func(t *testing.T) {
			broken := func() {
				f.server.FlushAll()
				f.mustRecord(other, before, rec)
				f.server.Del(index)
				plant()
			}
			broken()
			if err := s.End(t.Context(), before); err != nil {
				t.Errorf("End: %v", err)
			}
			if got := f.server.Keys(); !slices.Equal(got, []string{index}) {
				t.Errorf("after End the store holds %q, want no record", got)
			}
			if err := s.Record(t.Context(), after, rec); err != nil {
				t.Fatalf("Record: %v", err)
			}
			wantOpen(t, other, after, rec)
			wantEnded(t, other, before)
			broken()
			if _, err := s.EndAll(t.Context(), jane); err != nil {
				t.Errorf("EndAll: %v", err)
			}
			wantEnded(t, other, before)
			f.mustRecord(s, after, rec)
			wantEnded(t, other, before)
			wantOpen(t, other, after, rec)
		})
	}
}

// Whoever writes a huge value does not have krm-foyer read it.
func TestAHugeRecordIsNotRead(t *testing.T) {
	f := newFixture(t)
	between := newLossy(t, f.server.Addr())
	s := f.store(func(c *sessionstore.Config) { c.Address = between.addr })
	id := sessionstore.ID{Person: jane, Handle: "laptop"}
	f.mustRecord(s, id, f.record(time.Hour))
	wantOpen(t, s, id, f.record(time.Hour))
	record := prefix + ":{" + string(jane) + "}:session:laptop"
	sealed, err := f.server.Get(record)
	if err != nil {
		t.Fatal(err)
	}
	// It starts with a genuine one, and there is more.
	if err := f.server.Set(record, sealed+strings.Repeat("x", 8<<20)); err != nil {
		t.Fatal(err)
	}
	before := between.answered.Load()
	wantEnded(t, s, id)
	if got := handles(t, s, jane); len(got) != 0 {
		t.Errorf("List = %q", got)
	}
	if n := between.answered.Load() - before; n > 8<<10 {
		t.Errorf("it read %d bytes", n)
	}
	rec := f.record(time.Hour)
	rec.Device = strings.Repeat("x", 2000)
	if err := s.Record(t.Context(), id, rec); err == nil {
		t.Error("it wrote a record that it would not read")
	}
}

// As many questions as can be under way at once each have a connection, however many people
// sign in and out meanwhile.
func TestQuestionsHaveConnectionsOfTheirOwn(t *testing.T) {
	f := newFixture(t)
	s := f.store()
	id := sessionstore.ID{Person: jane, Handle: "laptop"}
	rec := f.record(time.Hour)
	f.mustRecord(s, id, rec)
	stop := make(chan struct{})
	var asking atomic.Int32
	f.server.Server().SetPreHook(func(_ *server.Peer, command string, _ ...string) bool {
		switch command {
		case "MULTI":
			<-stop
		case "GETRANGE":
			asking.Add(1)
			<-stop
		}
		return false
	})
	done := make(chan error)
	for range 100 {
		go func() { done <- s.End(t.Context(), sessionstore.ID{Person: joe, Handle: "x"}) }()
	}
	for range sessionstore.Questions {
		go func() { _, err := s.Ask(t.Context(), id); done <- err }()
	}
	for deadline := time.Now().Add(5 * time.Second); asking.Load() < sessionstore.Questions; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Errorf("%d questions are under way, want %d", asking.Load(), sessionstore.Questions)
			break
		}
	}
	close(stop)
	for range 100 + sessionstore.Questions {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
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
			"List":   func() error { _, _, err := s.List(ctx, jane, 10); return err },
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
		// Nobody waits to hear that, and the error says why.
		start := time.Now()
		if _, err := s.Ask(t.Context(), id); !errors.Is(err, syscall.ECONNREFUSED) || time.Since(start) > 300*time.Millisecond {
			t.Errorf("Ask = %v after %v", err, time.Since(start))
		}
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

// Valkey can have an address of either family, and a name can have one of each of which only one
// answers.
func TestEveryFamilyOfAddress(t *testing.T) {
	for name, at := range map[string]struct{ listens, host string }{
		"IPv4":                          {"127.0.0.1:0", "127.0.0.1"},
		"IPv6":                          {"[::1]:0", "::1"},
		"a name, and only IPv4 answers": {"127.0.0.1:0", "localhost"},
		"a name, and only IPv6 answers": {"[::1]:0", "localhost"},
	} {
		t.Run(name, func(t *testing.T) {
			if addrs, err := (&net.Resolver{}).LookupHost(t.Context(), at.host); err != nil ||
				strings.HasPrefix(at.listens, "[") && !slices.Contains(addrs, "::1") {
				t.Skipf("%s is %v here", at.host, addrs)
			}
			f := newFixture(t)
			server := miniredis.NewMiniRedis()
			if err := server.StartAddr(at.listens); err != nil {
				t.Skip(err) // no IPv6 here
			}
			t.Cleanup(server.Close)
			s := f.store(func(c *sessionstore.Config) { c.Address = net.JoinHostPort(at.host, server.Port()) })
			id, rec := sessionstore.ID{Person: jane, Handle: "laptop"}, f.record(time.Hour)
			f.mustRecord(s, id, rec)
			wantOpen(t, s, id, rec)
		})
	}
}

// A restart breaks every open connection. The next question finds a new one. Over TLS, no
// connection shows that it is broken before it is used.
func TestARestartBreaksNoQuestion(t *testing.T) {
	t.Run("without TLS", func(t *testing.T) { restartBreaksNothing(t, nil, nil) })
	t.Run("with TLS", func(t *testing.T) {
		// For its certificate.
		web := httptest.NewTLSServer(http.NotFoundHandler())
		defer web.Close()
		roots := x509.NewCertPool()
		roots.AddCert(web.Certificate())
		restartBreaksNothing(t, &tls.Config{Certificates: web.TLS.Certificates, MinVersion: tls.VersionTLS12},
			&tls.Config{RootCAs: roots, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12})
	})
}

func restartBreaksNothing(t *testing.T, server, client *tls.Config) {
	f := newFixture(t)
	start := f.server.Restart
	if server != nil {
		start = func() error { return f.server.StartTLS(server) }
		f.server.Close()
		if err := start(); err != nil {
			t.Fatal(err)
		}
	}
	s := f.store(func(c *sessionstore.Config) { c.TLS = client })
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
	// And as many that write.
	for i := range atOnce {
		go func() {
			errs <- s.Record(t.Context(), sessionstore.ID{Person: joe, Handle: fmt.Sprint(i)}, rec)
		}()
	}
	for range atOnce {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	f.server.Close()
	if err := start(); err != nil {
		t.Fatal(err)
	}
	wantOpen(t, s, id, rec)
	if err := s.End(t.Context(), id); err != nil {
		t.Error(err)
	}
}

// Valkey's node is lost, and another Valkey takes its address. The connections to the first lead
// nowhere, and nothing says so: no reset, no end. Whatever comes first after that succeeds all
// the same, however many such connections there are; and once they have been idle for some
// seconds, it does not wait either.
func TestConnectionsThatGoSilent(t *testing.T) {
	laptop, phone := sessionstore.ID{Person: jane, Handle: "laptop"}, sessionstore.ID{Person: jane, Handle: "phone"}
	for _, idle := range []time.Duration{0, 5500 * time.Millisecond} {
		for what, do := range map[string]func(context.Context, *sessionstore.Store, sessionstore.Record) error{
			"a login": func(ctx context.Context, s *sessionstore.Store, rec sessionstore.Record) error {
				return s.Record(ctx, phone, rec)
			},
			"a question": func(ctx context.Context, s *sessionstore.Store, _ sessionstore.Record) error {
				_, err := s.Ask(ctx, laptop)
				return err
			},
			"a logout": func(ctx context.Context, s *sessionstore.Store, _ sessionstore.Record) error {
				return s.End(ctx, laptop)
			},
			"a logout everywhere": func(ctx context.Context, s *sessionstore.Store, _ sessionstore.Record) error {
				_, err := s.EndAll(ctx, jane)
				return err
			},
			"a list": func(ctx context.Context, s *sessionstore.Store, _ sessionstore.Record) error {
				_, _, err := s.List(ctx, jane, 10)
				return err
			},
			"when it was last used": func(ctx context.Context, s *sessionstore.Store, rec sessionstore.Record) error {
				return s.Used(ctx, laptop, rec)
			},
		} {
			t.Run(fmt.Sprintf("%s, %v later", what, idle), func(t *testing.T) {
				t.Parallel()
				f := newFixture(t)
				between := newLossy(t, f.server.Addr())
				s := f.store(func(c *sessionstore.Config) { c.Address = between.addr })
				rec := f.record(time.Hour)
				f.mustRecord(s, laptop, rec)

				// As many connections as there can be, for questions and for the rest.
				const atOnce = 40
				errs := make(chan error)
				f.server.Server().SetPreHook(func(*server.Peer, string, ...string) bool { time.Sleep(time.Millisecond); return false })
				for range atOnce {
					go func() { _, err := s.Ask(t.Context(), laptop); errs <- err }()
					go func() { _, _, err := s.List(t.Context(), joe, 1); errs <- err }()
				}
				for range 2 * atOnce {
					if err := <-errs; err != nil {
						t.Fatal(err)
					}
				}
				f.server.Server().SetPreHook(nil)
				between.gone.Add(1)
				time.Sleep(idle)

				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				start := time.Now()
				if err := do(ctx, s, rec); err != nil {
					t.Error(err)
				}
				if took := time.Since(start); idle > 0 && took > 400*time.Millisecond {
					t.Errorf("it took %v", took)
				}
			})
		}
	}
}

// What a Store can be asked to do, on a session that is there. Each says what it needs once.
var calls = map[string]func(context.Context, *sessionstore.Store, sessionstore.ID, sessionstore.Record) error{
	"Record": func(ctx context.Context, s *sessionstore.Store, id sessionstore.ID, rec sessionstore.Record) error {
		return s.Record(ctx, id, rec)
	},
	"Ask": func(ctx context.Context, s *sessionstore.Store, id sessionstore.ID, _ sessionstore.Record) error {
		_, err := s.Ask(ctx, id)
		return err
	},
	"Used": func(ctx context.Context, s *sessionstore.Store, id sessionstore.ID, rec sessionstore.Record) error {
		return s.Used(ctx, id, rec)
	},
	"End": func(ctx context.Context, s *sessionstore.Store, id sessionstore.ID, _ sessionstore.Record) error {
		return s.End(ctx, id)
	},
	"EndAll": func(ctx context.Context, s *sessionstore.Store, id sessionstore.ID, _ sessionstore.Record) error {
		_, err := s.EndAll(ctx, id.Person)
		return err
	},
	"List": func(ctx context.Context, s *sessionstore.Store, id sessionstore.ID, _ sessionstore.Record) error {
		_, _, err := s.List(ctx, id.Person, 10)
		return err
	},
}

// A server that says no has answered. It is not asked again, and nobody waits.
func TestARefusalIsNoSilence(t *testing.T) {
	last := map[string]string{"Record": "EXEC", "Ask": "ZSCORE", "Used": "SET", "End": "EXEC", "EndAll": "EXEC", "List": "ZCOUNT"}
	for _, refusal := range []string{"NOPERM no", "NOREPLICAS no", "LOADING no", "READONLY no", "MISCONF no", "ERR no"} {
		for name, call := range calls {
			t.Run(name+", "+refusal, func(t *testing.T) {
				f := newFixture(t)
				s := f.store()
				id, rec := sessionstore.ID{Person: jane, Handle: "laptop"}, f.record(time.Hour)
				f.mustRecord(s, id, rec)
				var asked atomic.Int64
				f.server.Server().SetPreHook(func(c *server.Peer, got string, _ ...string) bool {
					if got != last[name] {
						return false
					}
					asked.Add(1)
					c.WriteError(refusal)
					return true
				})
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				start := time.Now()
				if err := call(ctx, s, id, rec); err == nil || !strings.Contains(err.Error(), refusal) {
					t.Errorf("error = %v, want %q", err, refusal)
				}
				if n := asked.Load(); n != 1 {
					t.Errorf("it was asked %d times, want once", n)
				}
				if took := time.Since(start); took > time.Second {
					t.Errorf("it took %v", took)
				}
			})
		}
	}
}

// A store that is slow, and slow every time, still has all the time there is.
func TestASlowStoreIsWaitedFor(t *testing.T) {
	slow := map[string]string{"Record": "MULTI", "Ask": "GETRANGE", "Used": "SET", "End": "MULTI", "EndAll": "MULTI", "List": "ZRANGE"}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			s := f.store()
			id, rec := sessionstore.ID{Person: jane, Handle: "laptop"}, f.record(time.Hour)
			f.mustRecord(s, id, rec)
			f.server.Server().SetPreHook(func(_ *server.Peer, got string, _ ...string) bool {
				if got == slow[name] {
					time.Sleep(700 * time.Millisecond)
				}
				return false
			})
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if err := call(ctx, s, id, rec); err != nil {
				t.Error(err)
			}
		})
	}
}

// The two attempts do not come from neighbouring ports. After an outage, the ports that were used
// during it can lead nowhere (dialer), and they lie side by side: two neighbours fail together.
// A test cannot have the connection tracking of a node, so this looks at the ports alone.
func TestTheTwoAttemptsComeFromFarApart(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // closed below
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	from := make(chan int)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }() // it gets no answer
			from <- c.RemoteAddr().(*net.TCPAddr).Port
		}
	}()
	f := newFixture(t)
	s := f.store(func(c *sessionstore.Config) { c.Address = ln.Addr().String() })
	const logins = 20
	neighbours := 0
	for range logins {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		failed := make(chan error, 1)
		go func() { failed <- s.Record(ctx, sessionstore.ID{Person: jane, Handle: "laptop"}, f.record(time.Hour)) }()
		usual, fresh := <-from, <-from
		if err := <-failed; err == nil {
			t.Error("a login without an answer")
		}
		cancel()
		if apart := usual - fresh; -200 < apart && apart < 200 {
			neighbours++
		}
	}
	// By chance it is one in a hundred.
	if neighbours > logins/4 {
		t.Errorf("at %d of %d logins both attempts came from neighbouring ports", neighbours, logins)
	}
}

// Of the two attempts at a login, one writes: the one whose connection answers first. The other
// never does, however late it hears that it may, so nothing of it can come later.
func TestOneAttemptAtALoginWrites(t *testing.T) {
	const wait = 2 * time.Second
	for name, holds := range map[string]struct {
		command, until string
		nth            int
	}{
		// The first of command waits for the nth of until, which comes from the second attempt.
		"the first connection is good, and slow": {"MULTI", "WATCH", 2},
		"the first answers too late":             {"WATCH", "EXEC", 1},
		"both answer at the same time":           {"WATCH", "WATCH", 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			s := f.store()
			id, rec := sessionstore.ID{Person: jane, Handle: "laptop"}, f.record(time.Hour)
			f.mustRecord(s, sessionstore.ID{Person: jane, Handle: "phone"}, rec)
			ctx, cancel := context.WithTimeout(t.Context(), wait)
			defer cancel()
			second := make(chan struct{})
			arrive := sync.OnceFunc(func() { close(second) })
			var mu sync.Mutex
			came := map[string]int{}
			f.server.Server().SetPreHook(func(_ *server.Peer, got string, _ ...string) bool {
				mu.Lock()
				came[got]++
				n := came[got]
				mu.Unlock()
				if got == holds.command && n == 1 {
					select {
					case <-second:
					case <-ctx.Done():
					}
				} else if got == holds.until && n == holds.nth {
					arrive()
				}
				return false
			})
			if err := s.Record(ctx, id, rec); err != nil {
				t.Fatal(err)
			}
			wantOpen(t, s, id, rec)
			<-ctx.Done() // until then the other attempt can go on
			time.Sleep(wait / 20)
			mu.Lock()
			defer mu.Unlock()
			if came["WATCH"] != 2 || came["EXEC"] != 1 {
				t.Errorf("%d attempts, and %d of them wrote, want 2 and 1", came["WATCH"], came["EXEC"])
			}
		})
	}
}

// The second attempt is turned away, and the first is only slow. It still has its time.
func TestTheSecondAttemptIsRefused(t *testing.T) {
	for name, refuse := range map[string]func(*fixture, *lossy){
		"no new connection": func(_ *fixture, between *lossy) { between.shut() },
		"another password":  func(f *fixture, _ *lossy) { f.server.RequireUserAuth("krm-foyer", "new") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.server.RequireUserAuth("krm-foyer", "old")
			between := newLossy(t, f.server.Addr())
			s := f.store(func(c *sessionstore.Config) { c.Address, c.Username, c.Password = between.addr, "krm-foyer", "old" })
			id, rec := sessionstore.ID{Person: jane, Handle: "laptop"}, f.record(time.Hour)
			f.mustRecord(s, id, rec)
			if _, err := s.Ask(t.Context(), id); err != nil {
				t.Fatal(err)
			}
			refuse(f, between)
			f.server.Server().SetPreHook(func(_ *server.Peer, got string, _ ...string) bool {
				if got == "GETRANGE" {
					time.Sleep(700 * time.Millisecond)
				}
				return false
			})
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if _, err := s.Ask(ctx, id); err != nil {
				t.Error(err)
			}
		})
	}
}

// A login that is sent and never answered fails for that reason, and not because the other
// attempt stood back.
func TestWhyALoginFails(t *testing.T) {
	f := newFixture(t)
	s := f.store()
	done := make(chan struct{})
	f.server.Server().SetPreHook(func(_ *server.Peer, got string, _ ...string) bool {
		if got == "MULTI" {
			<-done
		}
		return false
	})
	defer close(done)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	err := s.Record(ctx, sessionstore.ID{Person: jane, Handle: "laptop"}, f.record(time.Hour))
	if late := net.Error(nil); !errors.As(err, &late) || !late.Timeout() {
		t.Errorf("error = %v, want that the time ran out", err)
	}
}

// A second attempt starts after half the time, and not before: a server that answers within
// that is asked once if the connection is good, and still in time if it was not. The second
// attempt has a connection of its own every time, and Close closes those too.
func TestTheSecondAttempt(t *testing.T) {
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			between := newLossy(t, f.server.Addr())
			s := f.store(func(c *sessionstore.Config) { c.Address = between.addr })
			id, rec := sessionstore.ID{Person: jane, Handle: "laptop"}, f.record(time.Hour)
			f.mustRecord(s, id, rec)
			if _, err := s.Ask(t.Context(), id); err != nil {
				t.Fatal(err)
			}
			var asked atomic.Int64
			f.server.Server().SetPreHook(func(_ *server.Peer, got string, _ ...string) bool {
				switch got {
				case "GETRANGE", "MULTI", "SET", "ZRANGE":
				default:
					return false
				}
				if asked.Add(1) == 1 {
					time.Sleep(600 * time.Millisecond)
				}
				return false
			})
			for i, want := range []string{"a good connection", "one that leads nowhere", "and again"} {
				if i > 0 {
					between.gone.Add(1)
				}
				asked.Store(0)
				opened := between.accepted.Load()
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				if err := call(ctx, s, id, rec); err != nil {
					t.Errorf("%s: %v", want, err)
				}
				cancel()
				if n := between.accepted.Load() - opened; i == 0 && n != 0 {
					t.Errorf("%s: %d new ones, so there was a second attempt", want, n)
				}
			}
			if err := s.Close(); err != nil {
				t.Error(err)
			}
			for range 200 {
				if between.open.Load() == 0 {
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
			t.Errorf("%d connections are open after Close", between.open.Load())
		})
	}
}

// The connection breaks once a login was sent, and it is sent again on another. Then the first
// is carried out after all: the network can hold it for minutes. Whatever ended the session in
// between, it stays ended.
func TestALateLoginBringsNothingBack(t *testing.T) {
	id, other := sessionstore.ID{Person: jane, Handle: "laptop"}, sessionstore.ID{Person: jane, Handle: "phone"}
	for kind, held := range map[string]int64{
		"no index yet": 1, "an index": 1, "an index of another type": 1,
		// That one is removed in a step of its own, the second.
		"an index of another type, removed late": 2,
	} {
		for name, end := range map[string]func(context.Context, *sessionstore.Store, sessionstore.Record) error{
			"this session": func(ctx context.Context, s *sessionstore.Store, _ sessionstore.Record) error { return s.End(ctx, id) },
			"everywhere": func(ctx context.Context, s *sessionstore.Store, _ sessionstore.Record) error {
				_, err := s.EndAll(ctx, jane)
				return err
			},
			"everywhere, and then another login": func(ctx context.Context, s *sessionstore.Store, rec sessionstore.Record) error {
				if _, err := s.EndAll(ctx, jane); err != nil {
					return err
				}
				return s.Record(ctx, other, rec)
			},
		} {
			t.Run(kind+", "+name, func(t *testing.T) {
				t.Parallel()
				f := newFixture(t)
				between := newLossy(t, f.server.Addr())
				s, direct := f.store(func(c *sessionstore.Config) { c.Address = between.addr }), f.store()
				switch kind {
				case "an index":
					f.mustRecord(direct, other, f.record(time.Hour))
				case "an index of another type", "an index of another type, removed late":
					if err := f.server.Set(prefix+":{"+string(jane)+"}:sessions", "mine"); err != nil {
						t.Fatal(err)
					}
				}
				release, late := make(chan struct{}), make(chan struct{})
				var execs atomic.Int64
				hold := func(client net.Conn) {
					if execs.Add(1) == held {
						_ = client.Close()
						<-release
						close(late)
					}
				}
				between.hold.Store(&hold)
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				if err := s.Record(ctx, id, f.record(time.Hour)); err != nil {
					t.Fatal(err)
				}
				if execs.Load() <= held {
					t.Fatal("there was no second attempt")
				}
				if _, err := direct.Ask(t.Context(), id); err != nil {
					t.Fatalf("the login did not work: %v", err)
				}
				if err := end(t.Context(), direct, f.record(time.Hour)); err != nil {
					t.Fatal(err)
				}

				// The late one arrives, and the server answers it.
				before := between.answered.Load()
				close(release)
				<-late
				for range 200 {
					if between.answered.Load() > before {
						break
					}
					time.Sleep(5 * time.Millisecond)
				}
				if between.answered.Load() == before {
					t.Fatal("the late one did not arrive")
				}
				wantEnded(t, direct, id)
				if slices.Contains(handles(t, direct, jane), id.Handle) {
					t.Error("the session is in the list again")
				}
			})
		}
	}
}

// The first arrives while the second is under way. The login works all the same.
func TestALoginSentTwice(t *testing.T) {
	f := newFixture(t)
	between := newLossy(t, f.server.Addr())
	s, direct := f.store(func(c *sessionstore.Config) { c.Address = between.addr }), f.store()
	id := sessionstore.ID{Person: jane, Handle: "laptop"}
	release := make(chan struct{})
	var execs atomic.Int64
	hold := func(client net.Conn) {
		switch execs.Add(1) {
		case 1:
			_ = client.Close()
			<-release
		case 2:
			close(release)
			for range 200 {
				if _, err := direct.Ask(t.Context(), id); err == nil {
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
			t.Error("the first did not arrive")
		}
	}
	between.hold.Store(&hold)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	rec := f.record(time.Hour)
	if err := s.Record(ctx, id, rec); err != nil {
		t.Fatal(err)
	}
	wantOpen(t, direct, id, rec)
	if got := handles(t, direct, jane); len(got) != 1 {
		t.Errorf("the list has %q", got)
	}
}

// A new connection costs a handshake, far more than a question does. So as many as can ask at
// once keep theirs while they go on asking.
func TestACrowdKeepsItsConnections(t *testing.T) {
	const each = 50
	for name, kind := range map[string]struct {
		atOnce int
		call   string
	}{"questions": {sessionstore.Questions, "Ask"}, "the rest": {sessionstore.Writes, "End"}} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			between := newLossy(t, f.server.Addr())
			s := f.store(func(c *sessionstore.Config) { c.Address = between.addr })
			id, rec := sessionstore.ID{Person: jane, Handle: "laptop"}, f.record(time.Hour)
			f.mustRecord(s, id, rec)
			// Long enough for all of them to be under way together, on a busy machine too.
			f.server.Server().SetPreHook(func(*server.Peer, string, ...string) bool {
				time.Sleep(2 * time.Millisecond)
				return false
			})
			// Between the rounds nobody uses a connection.
			for range each {
				var wg sync.WaitGroup
				for range kind.atOnce {
					wg.Go(func() {
						if err := calls[kind.call](t.Context(), s, id, rec); err != nil && !errors.Is(err, sessionstore.ErrEnded) {
							t.Error(err)
						}
					})
				}
				wg.Wait()
			}
			if n := between.accepted.Load(); n > int64(kind.atOnce)+1 {
				t.Errorf("%d calls, %d at once, opened %d connections", each*kind.atOnce, kind.atOnce, n)
			}
		})
	}
}

// Two attempts take no longer than the caller gives, and their connections are counted: neither
// a crowd nor a server that hangs costs more than that.
func TestACrowdOpensFewConnections(t *testing.T) {
	// The pools hold 160 connections at most. One that they closed counts here until the other
	// side has seen it, so the limit is higher, and far below one for each attempt of the crowd.
	const crowd, wait, connections = 400, 600 * time.Millisecond, 224
	id := sessionstore.ID{Person: jane, Handle: "laptop"}
	for _, hangs := range []bool{false, true} {
		t.Run(fmt.Sprintf("hangs: %v", hangs), func(t *testing.T) {
			f := newFixture(t)
			between := newLossy(t, f.server.Addr())
			s := f.store(func(c *sessionstore.Config) { c.Address = between.addr })
			rec := f.record(time.Hour)
			f.mustRecord(s, id, rec)
			between.hangs.Store(hangs)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			if hangs {
				ctx, cancel = context.WithTimeout(t.Context(), wait)
				defer cancel()
			}
			start := time.Now()
			errs := make(chan error)
			for i := range crowd {
				go func() {
					var err error
					switch mine := (sessionstore.ID{Person: joe, Handle: strconv.Itoa(i)}); i % 8 {
					case 0:
						err = s.Record(ctx, mine, rec)
					case 1:
						err = s.End(ctx, mine)
					case 2:
						_, err = s.EndAll(ctx, mine.Person)
					case 3:
						_, _, err = s.List(ctx, jane, 10)
					case 4:
						err = s.Used(ctx, id, rec)
					default:
						_, err = s.Ask(ctx, id)
					}
					errs <- err
				}()
			}
			for range crowd {
				if err := <-errs; (err != nil) != hangs {
					t.Errorf("error = %v", err)
				}
			}
			if took := time.Since(start); hangs && took > wait+wait/2 {
				t.Errorf("it took %v, with %v to wait", took, wait)
			}
			if most := between.most.Load(); most > connections {
				t.Errorf("%d connections at once, want at most %d", most, connections)
			} else {
				t.Logf("%d connections at once", most)
			}
		})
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
		_, _, _ = s.List(t.Context(), jane, 10)
		_ = s.End(t.Context(), id)
		_, _ = s.EndAll(t.Context(), jane)
	})
	for command := range used {
		if !checked[command] {
			t.Errorf("Check does not use %s", command)
		}
		t.Run("without "+command, func(t *testing.T) {
			// As Valkey does it: a refusal within a transaction is answered at once, and its
			// EXEC then says no more than that something was refused.
			refusal := "NOPERM User krm-foyer has no permissions to run the '" + strings.ToLower(command) + "' command"
			refused := false
			f.server.Server().SetPreHook(func(c *server.Peer, got string, _ ...string) bool {
				switch {
				case got == command:
					refused = true
					c.WriteError(refusal)
				case got == "EXEC" && refused:
					c.WriteError("EXECABORT Transaction discarded because of previous errors.")
				default:
					return false
				}
				return true
			})
			defer f.server.Server().SetPreHook(nil)
			// A store of its own: miniredis keeps the connection in that transaction.
			if err := f.store().Check(t.Context()); err == nil || !strings.Contains(err.Error(), refusal) {
				t.Errorf("Check for a user who may not use %s: %v, want what the server said", command, err)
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
	f.server.RequireUserAuth("krm-foyer", "right-secret")
	with := func(username, password string) *sessionstore.Store {
		return f.store(func(c *sessionstore.Config) { c.Username, c.Password = username, password })
	}
	if err := with("krm-foyer", "right-secret").Check(t.Context()); err != nil {
		t.Error(err)
	}
	for _, s := range []*sessionstore.Store{with("krm-foyer", "wrong-secret"), with("", ""), with("somebody", "right-secret")} {
		err := s.Check(t.Context())
		if err == nil {
			t.Error("Check passes without the right user and password")
		} else if strings.Contains(err.Error(), "-secret") {
			t.Errorf("the error repeats the password: %v", err)
		}
	}
}
