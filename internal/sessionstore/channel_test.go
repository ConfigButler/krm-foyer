package sessionstore_test

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2/server"

	"github.com/ConfigButler/krm-foyer/internal/sessionstore"
)

// ear listens to a channel, and remembers what it heard and how often it began to listen.
type ear struct {
	mu       sync.Mutex
	messages []string
	began    int
	ended    chan error
}

func listen(ctx context.Context, c *sessionstore.Channel) *ear {
	e := &ear{ended: make(chan error, 1)}
	go func() {
		e.ended <- c.Listen(ctx, func() {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.began++
		}, func(m []byte) {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.messages = append(e.messages, string(m))
		})
	}()
	return e
}

func (e *ear) heard() ([]string, int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.messages), e.began
}

// until waits for what ok wants of what was heard.
func (e *ear) until(t *testing.T, what string, ok func(messages []string, began int) bool) {
	t.Helper()
	for start := time.Now(); !ok(e.heard()); time.Sleep(5 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			messages, began := e.heard()
			t.Fatalf("no %s: heard %q, began %d times", what, messages, began)
		}
	}
}

// What one pod publishes every pod hears that listens, itself included, and no krm-foyer with
// another prefix.
func TestAChannel(t *testing.T) {
	f := newFixture(t)
	here, there := f.store().Channel("recheck"), f.store().Channel("recheck")
	other := f.store(func(c *sessionstore.Config) { c.KeyPrefix = "other" }).Channel("recheck")
	if here.Name() != prefix+":recheck" || other.Name() == here.Name() {
		t.Errorf("the channels are %q and %q", here.Name(), other.Name())
	}
	ctx, stop := context.WithCancel(t.Context())
	ears := []*ear{listen(ctx, here), listen(ctx, there), listen(ctx, other)}
	for _, e := range ears {
		e.until(t, "beginning", func(_ []string, began int) bool { return began == 1 })
	}
	for _, m := range []string{"one", "\x00two\xff", strings.Repeat("x", 256<<10)} {
		if err := here.Publish(t.Context(), []byte(m)); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range ears[:2] {
		e.until(t, "messages", func(m []string, _ int) bool { return len(m) == 3 && m[1] == "\x00two\xff" })
	}
	if err := here.Publish(t.Context(), make([]byte, 256<<10+1)); err == nil {
		t.Error("a message that is too long is published")
	}
	// Somebody else may write a longer one.
	f.server.Publish(here.Name(), strings.Repeat("x", 256<<10+1))
	f.server.Publish(here.Name(), "last")
	ears[0].until(t, "last message", func(m []string, _ int) bool { return m[len(m)-1] == "last" })
	if m, _ := ears[0].heard(); len(m) != 4 {
		t.Errorf("%d messages, want 4 without the one that is too long", len(m))
	}
	if m, _ := ears[2].heard(); len(m) != 0 {
		t.Errorf("another krm-foyer heard %q", m)
	}
	// It leaves nothing behind.
	if keys := f.server.Keys(); len(keys) != 0 {
		t.Errorf("the store holds %q", keys)
	}
	stop()
	for _, e := range ears {
		if err := <-e.ended; !errors.Is(err, context.Canceled) {
			t.Errorf("it ended with %v", err)
		}
	}
}

// A connection that goes silent, with no error, counts as lost within Silence and a second. One
// on which nobody says anything does not.
func TestAChannelThatGoesSilent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	between := newLossy(t, f.server.Addr())
	c := f.store(func(c *sessionstore.Config) { c.Address = between.addr }).Channel("recheck")
	e := listen(t.Context(), c)
	e.until(t, "beginning", func(_ []string, began int) bool { return began == 1 })
	select {
	case err := <-e.ended:
		t.Fatalf("nobody said anything, and it ended: %v", err)
	case <-time.After(sessionstore.Silence + 2*time.Second):
	}
	between.gone.Add(1)
	start := time.Now()
	select {
	case err := <-e.ended:
		if err == nil || errors.Is(err, context.Canceled) {
			t.Errorf("it ended with %v", err)
		}
	case <-time.After(sessionstore.Silence + 1500*time.Millisecond):
		t.Fatalf("after %v nobody noticed", time.Since(start))
	}
	if _, began := e.heard(); began != 1 {
		t.Errorf("it began %d times", began)
	}
}

// A connection that breaks is noticed at once. Whoever listens hears that it began again, if the
// library connected by itself, or that it ended.
func TestAChannelThatBreaks(t *testing.T) {
	f := newFixture(t)
	c := f.store().Channel("recheck")
	e := listen(t.Context(), c)
	e.until(t, "beginning", func(_ []string, began int) bool { return began == 1 })
	addr := f.server.Addr()
	f.server.Close()
	if err := f.server.StartAddr(addr); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-e.ended:
		if err == nil {
			t.Error("it ended, and did not say why")
		}
	case <-time.After(2 * time.Second):
		e.until(t, "new beginning", func(_ []string, began int) bool { return began == 2 })
	}
}

// The library can connect again by itself, and then Valkey confirms the subscription once more.
// Whoever listens hears of that: something may have been said in between.
func TestAChannelThatTheLibraryConnectsAgain(t *testing.T) {
	f := newFixture(t)
	c := f.store().Channel("recheck")
	f.server.Server().SetPreHook(func(p *server.Peer, command string, _ ...string) bool {
		if command != "PING" {
			return false
		}
		p.Block(func(w *server.Writer) { // in place of the answer, which a new connection would not have
			w.WritePushLen(3)
			w.WriteBulk("subscribe")
			w.WriteBulk(c.Name())
			w.WriteInt(1)
		})
		return true
	})
	e := listen(t.Context(), c)
	e.until(t, "new beginning", func(_ []string, began int) bool { return began == 2 })
}

// Without the right to it, that is said at once: when listening, and when publishing.
func TestAChannelWithoutTheRight(t *testing.T) {
	f := newFixture(t)
	f.server.Server().SetPreHook(func(c *server.Peer, cmd string, _ ...string) bool {
		if cmd == "SUBSCRIBE" || cmd == "PUBLISH" {
			c.WriteError("NOPERM No permissions to access a channel")
			return true
		}
		return false
	})
	c := f.store().Channel("recheck")
	e := listen(t.Context(), c)
	select {
	case err := <-e.ended:
		if err == nil || !strings.Contains(err.Error(), "NOPERM") {
			t.Errorf("it ended with %v", err)
		}
	case <-time.After(time.Second):
		t.Error("nobody hears that it may not listen")
	}
	if err := c.Publish(t.Context(), []byte("x")); err == nil || !strings.Contains(err.Error(), "NOPERM") {
		t.Errorf("publishing: %v", err)
	}
	if _, began := e.heard(); began != 0 {
		t.Error("it says that it listens")
	}
}

// Every connection that listens comes from a port at random, like all others (dialer).
func TestAChannelComesFromARandomPort(t *testing.T) {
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
			from <- c.RemoteAddr().(*net.TCPAddr).Port
			_ = c.Close()
		}
	}()
	f := newFixture(t)
	c := f.store(func(c *sessionstore.Config) { c.Address = ln.Addr().String() }).Channel("recheck")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			_ = c.Listen(ctx, func() {}, func([]byte) {})
		}
	}()
	const connections = 30
	last, neighbours := 0, 0
	for range connections {
		port := <-from
		if apart := port - last; -200 < apart && apart < 200 {
			neighbours++
		}
		last = port
	}
	cancel()
	go func() {
		for range from { //nolint:revive // whoever still connects must not wait
		}
	}()
	<-done
	// By chance it is one in a hundred.
	if neighbours > connections/4 {
		t.Errorf("%d of %d connections came from a port next to the last one's", neighbours, connections)
	}
}
