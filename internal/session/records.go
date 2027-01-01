package session

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/metrics"
	"github.com/ConfigButler/krm-foyer/internal/sessionstore"
)

// ErrUnavailable means that the session store could not be asked, and that this process
// does not know the session well enough to go on without it. It says nothing about the
// session: the cookie stays, and works again once the store can be asked.
var ErrUnavailable = errors.New("the session store cannot be reached")

const (
	// storeGrace is how long a session goes on after the store last said that it is
	// open, while the store cannot be asked. Shorter turns a restart of the store into an
	// outage; longer leaves a session usable for longer that was ended at another
	// process just before.
	storeGrace = 10 * time.Minute
	// askTimeout bounds one question, and with it what a store that hangs costs a
	// request. writeTimeout bounds one attempt to write, a login's or a logout's.
	askTimeout   = time.Second
	writeTimeout = 2 * time.Second
	// shareFor is how old an answer may be that one open response takes from another of
	// the same session.
	shareFor = time.Second
	// usedEvery is how far a session's record may be behind on when it was last used.
	usedEvery = 5 * time.Minute
	// tryEvery is how often the store is tried again while it cannot be reached, or while
	// a logout still waits to be written. lookEvery is how often it is tried otherwise,
	// so that the metric is true while nobody asks.
	tryEvery  = time.Second
	lookEvery = 5 * time.Second
	// firstContactMax is the longest wait between two tries to reach it for the first time.
	firstContactMax = 5 * time.Second
	// maxListed is how many sessions of a person Sessions returns.
	maxListed = 100
)

// records is what one process knows about the sessions in the store: what the store said
// last, which sessions ended here, and whose end it still has to write.
type records struct {
	store   *sessionstore.Store
	now     func() time.Time
	logger  *slog.Logger
	metrics *metrics.Metrics
	// reached is set at the first contact, and never turns back.
	reached atomic.Bool
	// wake tells run that a question or a write failed.
	wake chan struct{}
	// asking holds one for every question under way: the store has a connection for each. So
	// whoever waits for others to finish waits here, and is not taken for a store that hangs.
	asking chan struct{}

	mu       sync.Mutex
	sessions map[string]*known
	swept    time.Time
	// down is that the store did not answer a question. Requests then do not ask, so they do
	// not wait for it either: run finds out when it is back. A write that fails never sets it:
	// a store that takes no writes can still say who is signed in.
	down bool
	// unwritable is that the store did not take a write, and has not taken all since.
	unwritable bool
	waiting    map[sessionstore.ID]removal
}

// known is what is known about one session.
type known struct {
	// expires is when nobody has to know anything about it any more.
	expires time.Time
	// ended is that it was ended in this process, or that the store once said so. It stays,
	// whatever the store says later, or said before and this process hears only now.
	ended bool
	// seen is when the latest question was asked that the store answered with "open".
	seen time.Time
	// used is when this process last wrote that it was used.
	used time.Time
	// shared is the latest question an open response asked.
	shared *shared
}

// shared is a question that several open responses wait for.
type shared struct {
	asked time.Time
	done  chan struct{} // closed once err is set
	err   error
}

// removal is a record that is still to be removed.
type removal struct {
	expires time.Time
	// logout is false for a login that failed: nobody has a cookie for that session.
	logout bool
}

func newRecords(cfg Config, now func() time.Time) *records {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &records{store: cfg.Store, now: now, logger: logger, metrics: cfg.Metrics,
		wake: make(chan struct{}, 1), asking: make(chan struct{}, sessionstore.Questions),
		sessions: map[string]*known{}, waiting: map[sessionstore.ID]removal{}}
}

func recordID(s Session) sessionstore.ID {
	return sessionstore.ID{Person: sessionstore.PersonOf(s.Issuer, s.Subject), Handle: s.Handle()}
}

// request decides whether a request may use s: nil, ErrNoSession or ErrUnavailable. It
// asks a question of its own. It never waits for one that is under way: that answer could
// be from before a logout that is complete by now.
func (rs *records) request(ctx context.Context, s Session) error {
	if decided, err := rs.withoutAsking(s); decided {
		return err
	}
	rec, err := rs.ask(ctx, s, askTimeout)
	if err == nil && rec != nil {
		rs.used(ctx, s, *rec)
	}
	return err
}

// stream decides whether an open response of s may go on, as request does. The responses
// of one session share a question, and its answer for a moment.
func (rs *records) stream(ctx context.Context, s Session) error {
	if decided, err := rs.withoutAsking(s); decided {
		return err
	}
	// The caller cuts the response if ctx ends without an answer. A store that hangs must
	// not do that to a session that may go on without it: a question waits, and then asks.
	timeout, fresh := askTimeout, shareFor
	if deadline, ok := ctx.Deadline(); ok {
		left := time.Until(deadline)
		timeout, fresh = min(timeout, left/3), min(fresh, left/3)
	}
	rs.mu.Lock()
	k := rs.known(s.Handle(), s.Expires)
	q := k.shared
	if q == nil || (q.isDone() && rs.now().Sub(q.asked) >= fresh) {
		q = &shared{asked: rs.now(), done: make(chan struct{})}
		k.shared = q
		go func() {
			_, q.err = rs.ask(ctx, s, timeout)
			close(q.done)
		}()
	}
	rs.mu.Unlock()
	select {
	case <-q.done:
		return q.err
	case <-ctx.Done():
		return ErrUnavailable
	}
}

func (q *shared) isDone() bool {
	select {
	case <-q.done:
		return true
	default:
		return false
	}
}

// withoutAsking decides about s when there is nothing to ask, or nobody.
func (rs *records) withoutAsking(s Session) (decided bool, err error) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	k := rs.known(s.Handle(), s.Expires)
	if k.ended {
		return true, ErrNoSession
	}
	if rs.down {
		return true, rs.withoutStore(k)
	}
	return false, nil
}

// withoutStore decides about a session while the store cannot be asked. rs.mu is held.
func (rs *records) withoutStore(k *known) error {
	if !k.seen.IsZero() && rs.now().Sub(k.seen) < storeGrace {
		return nil
	}
	return ErrUnavailable
}

// turn waits until one more question can be under way, for longer than a question lasts: who
// waits for a store that hangs then hears that it is down. done is nil if nobody made room.
func (rs *records) turn(ctx context.Context, timeout time.Duration) (done func()) {
	room := time.NewTimer(timeout + timeout/2)
	defer room.Stop()
	select {
	case rs.asking <- struct{}{}:
		return func() { <-rs.asking }
	case <-room.C:
	case <-ctx.Done():
	}
	return nil
}

// ask asks the store about s, and decides. The record is nil if it decided without one.
func (rs *records) ask(ctx context.Context, s Session, timeout time.Duration) (*sessionstore.Record, error) {
	ctx = context.WithoutCancel(ctx) // a browser that leaves must not look like a store that fails
	done := rs.turn(ctx, timeout)
	if done != nil {
		defer done()
	}
	// Somebody else may have found out meanwhile.
	if decided, err := rs.withoutAsking(s); decided {
		return nil, err
	}
	if done == nil {
		// The store is well, and too many want to know at once. Not even a session that was open
		// a moment ago goes on: a crowd would otherwise keep one open that ended elsewhere.
		rs.metrics.StoreQuestion(metrics.StoreBusy, 0)
		return nil, ErrUnavailable
	}
	asked := rs.now()

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	rec, err := rs.store.Ask(ctx, recordID(s))
	ended := errors.Is(err, sessionstore.ErrEnded)
	rs.metrics.StoreQuestion(questionResult(err, ended), time.Since(start).Seconds())

	rs.mu.Lock()
	defer rs.mu.Unlock()
	k := rs.known(s.Handle(), s.Expires)
	switch {
	case k.ended: // perhaps while the store was asked
		return nil, ErrNoSession
	case ended:
		k.ended = true
		return nil, ErrNoSession
	case err != nil:
		rs.unreachable(err)
		return nil, rs.withoutStore(k)
	}
	if asked.After(k.seen) {
		k.seen = asked
	}
	return &rec, nil
}

func questionResult(err error, ended bool) string {
	switch {
	case err == nil:
		return metrics.StoreOpen
	case ended:
		return metrics.StoreEnded
	default:
		return metrics.StoreFailed
	}
}

// used writes that s was used now, if its record is far enough behind. It does not matter to
// the session if that fails: it is open, and a later request writes it.
func (rs *records) used(ctx context.Context, s Session, rec sessionstore.Record) {
	now := rs.now()
	if now.Sub(rec.Used) < usedEvery {
		return
	}
	rs.mu.Lock()
	k := rs.known(s.Handle(), s.Expires)
	due := now.Sub(k.used) >= usedEvery
	if due {
		k.used = now
	}
	rs.mu.Unlock()
	if !due {
		return // another request of this session is writing it
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), askTimeout)
	defer cancel()
	rec.Used = now
	if err := rs.store.Used(ctx, recordID(s), rec); err != nil && !errors.Is(err, sessionstore.ErrEnded) {
		rs.mu.Lock()
		defer rs.mu.Unlock()
		rs.unwritten(err)
	}
}

// began records s, which begins now, on device.
func (rs *records) began(ctx context.Context, s Session, device string) error {
	id, now := recordID(s), rs.now()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	defer cancel()
	err := rs.store.Record(ctx, id, sessionstore.Record{Began: s.Issued, Ends: s.Expires, Used: now, Device: device})
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if err != nil {
		rs.unwritten(err)
		// It may have been written all the same. Nobody gets a cookie for it, and the list
		// of sessions should not show it.
		rs.wait(id, removal{expires: s.Expires})
		return ErrUnavailable
	}
	rs.known(id.Handle, s.Expires).seen = now
	return nil
}

// end ends sessions: here at once, and in the store if it can be reached. It reports
// whether the store has it too. What it does not have, run and finish go on trying to
// write.
func (rs *records) end(ctx context.Context, sessions []Session) (confirmed bool) {
	rs.mu.Lock()
	for _, s := range sessions {
		rs.known(s.Handle(), s.Expires).ended = true
		rs.wait(recordID(s), removal{expires: s.Expires, logout: true})
	}
	rs.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	defer cancel()
	for _, s := range sessions {
		if rs.remove(ctx, recordID(s)) != nil {
			return false
		}
	}
	return true
}

// endAll ends every session of s's person, in the store and then here. An error means that
// it may or may not have happened.
func (rs *records) endAll(ctx context.Context, s Session) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	defer cancel()
	handles, err := rs.store.EndAll(ctx, recordID(s).Person)
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if err != nil {
		rs.unwritten(err)
		return ErrUnavailable
	}
	// Here too, so that they stay ended if the store goes down now.
	for _, h := range append(handles, s.Handle()) {
		if k := rs.sessions[h]; k != nil {
			k.ended = true
		}
	}
	return nil
}

// list returns the open sessions of s's person, at most maxListed, and how many there are.
// s is always among them.
func (rs *records) list(ctx context.Context, s Session) (open []sessionstore.Open, total int, err error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), askTimeout)
	defer cancel()
	id := recordID(s)
	all, total, err := rs.store.List(ctx, id.Person, maxListed)
	if err == nil && total > len(all) && !slices.ContainsFunc(all, func(o sessionstore.Open) bool { return o.Handle == id.Handle }) {
		own, decided := rs.ask(ctx, s, askTimeout)
		switch {
		case own != nil:
			all = append(all[:min(len(all), maxListed-1)], sessionstore.Open{Handle: id.Handle, Record: *own})
		case !errors.Is(decided, ErrNoSession):
			err = ErrUnavailable
		}
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if err != nil {
		rs.look()
		return nil, 0, ErrUnavailable
	}
	for _, o := range all {
		// Left out: what ended here, and waits to be written.
		if k := rs.sessions[o.Handle]; k != nil && k.ended {
			total--
			continue
		}
		open = append(open, o)
	}
	return open, total, nil
}

// known is what is known about the session that handle names. rs.mu is held.
func (rs *records) known(handle string, expires time.Time) *known {
	now := rs.now()
	if now.Sub(rs.swept) >= time.Minute {
		rs.swept = now
		maps.DeleteFunc(rs.sessions, func(_ string, k *known) bool { return !now.Before(k.expires) })
	}
	k := rs.sessions[handle]
	if k == nil {
		k = &known{expires: expires}
		rs.sessions[handle] = k
	}
	return k
}

// unreachable notes that the store failed to answer a question. rs.mu is held.
func (rs *records) unreachable(err error) {
	rs.metrics.StoreReachable(false)
	if !rs.down {
		rs.down = true
		rs.logger.Warn("the session store cannot be reached", "err", err)
	}
	rs.look()
}

// unwritten notes that the store did not take a write. Nothing follows from it for a
// question, which the store may answer all the same. rs.mu is held.
func (rs *records) unwritten(err error) {
	rs.metrics.StoreWritable(false)
	if !rs.unwritable {
		rs.unwritable = true
		rs.logger.Warn("the session store did not take a write: until it does, nobody signs in, and logouts wait", "err", err)
	}
	rs.look()
}

// look has run find out at once how the store is.
func (rs *records) look() {
	select {
	case rs.wake <- struct{}{}:
	default: // told already
	}
}

// wait notes a record that is to be removed. rs.mu is held.
func (rs *records) wait(id sessionstore.ID, what removal) {
	rs.waiting[id] = what
	rs.countWaiting()
}

// countWaiting is how many logouts are still to be written. rs.mu is held.
func (rs *records) countWaiting() int {
	n := 0
	for _, r := range rs.waiting {
		if r.logout {
			n++
		}
	}
	rs.metrics.LogoutsWaiting(n)
	return n
}

// remove removes a record, and no longer waits to do so.
func (rs *records) remove(ctx context.Context, id sessionstore.ID) error {
	err := rs.store.End(ctx, id)
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if err != nil {
		rs.unwritten(err)
		return err
	}
	delete(rs.waiting, id)
	rs.countWaiting()
	return nil
}

// removeWaiting tries to remove every record that waits, and reports whether none is left.
func (rs *records) removeWaiting(ctx context.Context) bool {
	rs.mu.Lock()
	now := rs.now()
	maps.DeleteFunc(rs.waiting, func(_ sessionstore.ID, r removal) bool { return !now.Before(r.expires) })
	rs.countWaiting()
	waiting := maps.Clone(rs.waiting)
	rs.mu.Unlock()
	for id := range waiting {
		one, cancel := context.WithTimeout(ctx, writeTimeout)
		err := rs.remove(one, id)
		cancel()
		if err != nil {
			return false
		}
	}
	return true
}

// settled reports whether the store answers, as far as is known, and has every logout of
// this process.
func (rs *records) settled() bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return !rs.down && rs.countWaiting() == 0
}

// writable finds out whether the store takes writes again, if it did not take one. It tries
// all there are: a store that is full removes records, and adds none.
func (rs *records) writable(ctx context.Context) bool {
	rs.mu.Lock()
	refused := rs.unwritable
	rs.mu.Unlock()
	if !refused {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	if rs.store.Check(ctx) != nil {
		return false
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.unwritable = false
	rs.metrics.StoreWritable(true)
	rs.logger.Info("the session store takes writes again")
	return true
}

// run reaches the store for the first time, and then keeps track of whether it can be
// reached and writes what waits, until ctx ends.
func (rs *records) run(ctx context.Context) {
	for wait := tryEvery; ; wait = min(2*wait, firstContactMax) {
		check, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := rs.store.Check(check)
		cancel()
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return
		}
		rs.metrics.StoreReachable(false)
		rs.logger.Warn("the session store is not usable yet", "err", err, "retry_in", wait)
		if !sleep(ctx, wait) {
			return
		}
	}
	rs.metrics.StoreWritable(true)
	rs.reached.Store(true)
	rs.logger.Info("the session store is usable")

	for {
		up := rs.probe(ctx)
		if ctx.Err() != nil {
			return
		}
		if up && rs.removeWaiting(ctx) && rs.writable(ctx) {
			// Sooner if a request finds that it fails.
			select {
			case <-ctx.Done():
				return
			case <-rs.wake:
			case <-time.After(lookEvery):
			}
			continue
		}
		if !sleep(ctx, tryEvery) {
			return
		}
	}
}

// probe finds out whether the store can be reached.
func (rs *records) probe(ctx context.Context) bool {
	// What failed before this is answered by it.
	select {
	case <-rs.wake:
	default:
	}
	done := rs.turn(ctx, askTimeout)
	if done == nil {
		rs.mu.Lock()
		defer rs.mu.Unlock()
		return !rs.down // those who kept it waiting find out themselves
	}
	defer done()
	asking, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	// Nobody has this session: that it is not there is an answer.
	_, err := rs.store.Ask(asking, sessionstore.ID{Person: sessionstore.PersonOf("", "probe"), Handle: "probe"})
	if ctx.Err() != nil {
		return false
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if err != nil && !errors.Is(err, sessionstore.ErrEnded) {
		rs.unreachable(err)
		return false
	}
	if rs.down {
		rs.down = false
		rs.logger.Info("the session store can be reached again")
	}
	rs.metrics.StoreReachable(true)
	return true
}

// finish goes on trying to write what waits until nothing does, or ctx ends. What is left
// then is lost: those records stay until the sessions expire.
func (rs *records) finish(ctx context.Context) {
	for !rs.removeWaiting(ctx) && sleep(ctx, tryEvery) {
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if lost := rs.countWaiting(); lost > 0 {
		rs.metrics.LogoutsLost(lost)
		rs.logger.Error("stopped before the session store could be told of every logout: "+
			"a copy of those cookies works again until its session expires", "logouts", lost)
	}
}

// sleep waits for d, and reports whether ctx goes on.
func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
