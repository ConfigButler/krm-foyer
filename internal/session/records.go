package session

import (
	"context"
	"errors"
	"fmt"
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
	// patience is how long a request waits for an answer, also when others have to be asked about
	// first, or when the store went silent a moment ago. It is far longer than askTimeout: a
	// process that is short of CPU, with hundreds of sessions that come at once, needs seconds for
	// it, and its store is well.
	patience = 5 * time.Second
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
	// asking and writing hold one for every question and every write under way: the store has a
	// connection for each. So whoever waits for others to finish waits here, in the order they
	// came, and is not taken for a store that hangs.
	asking, writing chan struct{}
	// askingTokens is asking for questions of API servers about tokens: a crowd of one kind does
	// not keep the other waiting. lifetime is how long a token lasts at most, and zero if nobody
	// asks about tokens.
	askingTokens chan struct{}
	lifetime     time.Duration

	mu       sync.Mutex
	sessions map[string]*known
	swept    time.Time
	// answered is when the latest question was asked that the store answered. It is real time:
	// failed compares it with what was asked by the same clock.
	answered time.Time
	// everywhere is when this process last ended every session of a person, in real time as well.
	// What was asked before that says nothing any more.
	everywhere map[sessionstore.Person]time.Time
	// down is that the store does not answer questions. Requests then do not ask, so they do not
	// wait for an answer, but at most for the end of silence: run finds out when it is back. A
	// write that fails never sets it: a store that takes no writes can still say who is signed in.
	down bool
	// silence is set while down, if nothing but silence says so: no answer came in time. A process
	// that is short of CPU, or a store that is, looks the same for a moment.
	silence *silence
	// unwritable is that the store did not take a write, and has not taken all since.
	unwritable bool
	waiting    map[sessionstore.ID]removal
	tokens     map[tokenKey]*knownToken
}

// known is what is known about one session.
type known struct {
	person sessionstore.Person
	// expires is when nobody has to know anything about it any more.
	expires time.Time
	// ended is that it was ended in this process, or that the store once said so. It stays,
	// whatever the store says later, or said before and this process hears only now.
	ended bool
	// seen is when the latest question was asked that the store answered with "open".
	seen time.Time
	// used is when this process last wrote that it was used.
	used time.Time
	// What is asked and written for the session.
	question   line[*sessionstore.Record]
	end        line[struct{}]
	everywhere line[struct{}]
	list       line[listed]
	clients    line[[]sessionstore.Client]
}

// line is what one session wants of the store, of one kind: one call is under way at most, and
// whoever comes meanwhile waits for the next one, together. So a session takes one turn,
// however many requests it sends, and no request gets an answer from before it came.
type line[T any] struct {
	// last has begun, and may have its answer. next has not begun.
	last, next *call[T]
}

// call is one call of the store, for everybody who joined it before it began.
type call[T any] struct {
	began  time.Time
	done   chan struct{} // closed once answer and err are set
	answer T
	err    error
}

// join returns the next call in l, which does do once it has one of turns. rs.mu is held.
func join[T any](rs *records, l *line[T], turns chan struct{}, do func() (T, error)) *call[T] {
	if l.next != nil {
		return l.next
	}
	c, before := &call[T]{done: make(chan struct{})}, l.last
	l.next = c
	go func() {
		defer close(c.done)
		if before != nil {
			<-before.done
		}
		turns <- struct{}{}
		defer func() { <-turns }()
		rs.mu.Lock()
		c.began = rs.now()
		l.last, l.next = c, nil
		rs.mu.Unlock()
		c.answer, c.err = do()
	}()
	return c
}

// wait waits for the answer, for no longer than d, and reports whether there is one.
func (c *call[T]) wait(d time.Duration) bool {
	select {
	case <-c.done:
		return true
	default:
	}
	late := time.NewTimer(d)
	defer late.Stop()
	select {
	case <-c.done:
		return true
	case <-late.C:
		return false
	}
}

// silence is that the store does not answer, and has not refused either.
type silence struct {
	// until is for how long a request that needs an answer waits for the store to come back.
	until time.Time
	// over is closed once more is known: it is back, or it refuses.
	over chan struct{}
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
		wake: make(chan struct{}, 1), asking: make(chan struct{}, sessionstore.Questions), writing: make(chan struct{}, sessionstore.Writes),
		askingTokens: make(chan struct{}, sessionstore.Questions), lifetime: cfg.TokenLifetime, tokens: map[tokenKey]*knownToken{},
		sessions: map[string]*known{}, everywhere: map[sessionstore.Person]time.Time{}, waiting: map[sessionstore.ID]removal{}}
}

func recordID(s Session) sessionstore.ID {
	return sessionstore.ID{Person: sessionstore.PersonOf(s.Issuer, s.Subject), Handle: s.Handle()}
}

// request decides whether a request may use s: nil, ErrNoSession or ErrUnavailable. Its
// question begins after the request came: the answer to one that is under way could be from
// before a logout that is complete by now.
//
// An answer can get lost, or come too late, while the store answers others: then it is not down,
// and the request asks again. If nobody gets an answer it waits for the store to come back, and
// asks then, but only in the first moments of that (silence). Both are for a session this process
// never saw. One that it saw goes on without the answer (withoutStore).
func (rs *records) request(ctx context.Context, s Session) error {
	until := time.Now().Add(patience)
	for range patience / askTimeout {
		if decided, err := rs.withoutAskingYet(ctx, s, until); decided {
			return err
		}
		if err := rs.requestOnce(ctx, s, time.Until(until)); !errors.Is(err, errLost) {
			return err
		}
		if ctx.Err() != nil {
			break // nobody waits for it any more
		}
	}
	return ErrUnavailable
}

// errLost is ErrUnavailable because a question got no answer.
var errLost = fmt.Errorf("%w: no answer", ErrUnavailable)

// requestOnce asks, and waits for no longer than patience.
func (rs *records) requestOnce(ctx context.Context, s Session, patience time.Duration) error {
	rs.mu.Lock()
	q := rs.ask(s)
	rs.mu.Unlock()
	if !q.wait(patience) {
		// The store is well, and too many want to know at once, or its answers about this
		// session keep coming too late. Not even a session that was open
		// a moment ago gets a request through: a crowd would otherwise keep one open that ended
		// elsewhere.
		rs.metrics.StoreQuestion(metrics.StoreBusy, 0)
		return ErrUnavailable
	}
	if errors.Is(q.err, ErrUnavailable) {
		return errLost
	}
	if q.err == nil && q.answer != nil {
		rs.used(ctx, s, *q.answer)
	}
	return q.err
}

// stream decides whether an open response of s may go on, as request does. An answer that is a
// moment old will do. If none comes in time it is the same as with a store that cannot be
// asked: the response goes on for as long after the last answer as that lets it, and is asked
// about again.
func (rs *records) stream(ctx context.Context, s Session) error {
	if decided, err := rs.withoutAsking(s); decided {
		return err
	}
	// The caller cuts the response if ctx ends without an answer.
	wait, fresh := patience, shareFor
	if deadline, ok := ctx.Deadline(); ok {
		left := time.Until(deadline)
		wait, fresh = min(wait, left/2), min(fresh, left/3)
	}
	rs.mu.Lock()
	q := rs.known(s).question.last
	if q == nil || rs.now().Sub(q.began) >= fresh {
		q = rs.ask(s)
	}
	rs.mu.Unlock()
	if q.wait(wait) {
		if q.err == nil && q.answer != nil {
			// Who follows something uses the session, as who asks does. The check does not wait for it.
			go rs.used(ctx, s, *q.answer)
		}
		return q.err
	}
	rs.metrics.StoreQuestion(metrics.StoreBusy, 0)
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.withoutStore(rs.known(s))
}

// withoutAsking decides about s when there is nothing to ask, or nobody.
func (rs *records) withoutAsking(s Session) (decided bool, err error) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.withoutQuestion(rs.known(s))
}

// withoutQuestion is withoutAsking for what is known. rs.mu is held.
func (rs *records) withoutQuestion(k *known) (decided bool, err error) {
	if k.ended {
		return true, ErrNoSession
	}
	if rs.down {
		return true, rs.withoutStore(k)
	}
	return false, nil
}

// withoutAskingYet is withoutAsking for a request that can wait until then: it does not take the
// store's first silence for an answer.
func (rs *records) withoutAskingYet(ctx context.Context, s Session, until time.Time) (decided bool, err error) {
	for {
		// In one look: the store can be back at any moment, and then the silence is over too.
		rs.mu.Lock()
		decided, err = rs.withoutQuestion(rs.known(s))
		quiet := rs.silence
		rs.mu.Unlock()
		if !errors.Is(err, ErrUnavailable) || quiet == nil || !quiet.ends(ctx, until) {
			return decided, err
		}
	}
}

// ends waits for the end of q, and reports whether it came in time.
func (q *silence) ends(ctx context.Context, until time.Time) bool {
	if q.until.Before(until) {
		until = q.until
	}
	late := time.NewTimer(time.Until(until))
	defer late.Stop()
	select {
	case <-q.over:
		return true
	case <-late.C:
	case <-ctx.Done(): // nobody waits for it any more
	}
	return false
}

// withoutStore decides about a session while the store cannot be asked. rs.mu is held.
func (rs *records) withoutStore(k *known) error {
	if !k.seen.IsZero() && rs.now().Sub(k.seen) < storeGrace {
		return nil
	}
	return ErrUnavailable
}

// ask joins the next question about s. Its answer is the decision, and the record if the store
// was asked for it. rs.mu is held.
func (rs *records) ask(s Session) *call[*sessionstore.Record] {
	return join(rs, &rs.known(s).question, rs.asking, func() (*sessionstore.Record, error) {
		// Somebody else may have found out meanwhile.
		if decided, err := rs.withoutAsking(s); decided {
			return nil, err
		}
		asked := rs.now()
		ctx, cancel := context.WithTimeout(context.Background(), askTimeout)
		defer cancel()
		start := time.Now()
		rec, err := rs.store.Ask(ctx, recordID(s))
		ended := errors.Is(err, sessionstore.ErrEnded)
		rs.metrics.StoreQuestion(questionResult(err, ended), time.Since(start).Seconds())

		rs.mu.Lock()
		defer rs.mu.Unlock()
		k := rs.known(s)
		if err == nil || ended {
			rs.answers(start)
		}
		switch {
		case k.ended: // perhaps while the store was asked
			return nil, ErrNoSession
		case ended:
			k.ended = true
			return nil, ErrNoSession
		case err != nil:
			rs.failed(err, start)
			return nil, rs.withoutStore(k)
		}
		rs.saw(k, start, asked)
		return &rec, nil
	})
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
	k := rs.known(s)
	due := now.Sub(k.used) >= usedEvery
	if due {
		select {
		case rs.writing <- struct{}{}:
			defer func() { <-rs.writing }()
			k.used = now
		default:
			due = false // no turn is free, and this is not worth waiting for one
		}
	}
	rs.mu.Unlock()
	if !due {
		return // another request of this session writes it, now or later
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
	id, now := rs.withToken(s), rs.now()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	defer cancel()
	select {
	case rs.writing <- struct{}{}:
		defer func() { <-rs.writing }()
	case <-time.After(writeTimeout / 2): // the rest is for the write itself
		return ErrUnavailable
	}
	start := time.Now()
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
	rs.saw(rs.known(s), start, now)
	rs.openToken(id)
	return nil
}

// saw notes that the store said that k's session is open, when it was asked at start by real time,
// and at asked by rs.now. An answer that an end everywhere has overtaken does not count: nobody
// knows which sessions that ended, and it may have been this one. rs.mu is held.
func (rs *records) saw(k *known, start, asked time.Time) {
	if start.After(rs.everywhere[k.person]) {
		k.seen = asked
	}
}

// end ends sessions: here at once, and in the store if it can be reached. It reports
// whether the store has it too. What it does not have, run and finish go on trying to
// write. Their tokens end with them, but for the token of kept, which a session has that goes on.
func (rs *records) end(sessions []Session, kept Session) (confirmed bool) {
	until := time.Now().Add(writeTimeout)
	var ends []*call[struct{}]
	goesOn := rs.withToken(kept).Token
	rs.mu.Lock()
	for _, s := range sessions {
		k, id := rs.known(s), rs.withToken(s)
		k.ended = true
		if id.Token == goesOn {
			id.Token = sessionstore.Token{}
		}
		rs.endToken(id)
		rs.wait(id, removal{expires: rs.lasts(s, id), logout: true})
		ends = append(ends, join(rs, &k.end, rs.writing, func() (struct{}, error) {
			ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
			defer cancel()
			return struct{}{}, rs.remove(ctx, id)
		}))
	}
	rs.mu.Unlock()
	for _, e := range ends {
		if !e.wait(time.Until(until)) || e.err != nil {
			return false
		}
	}
	return true
}

// endAll ends every session of s's person, in the store and then here. An error means that
// it may or may not have happened.
func (rs *records) endAll(s Session) error {
	rs.mu.Lock()
	e := join(rs, &rs.known(s).everywhere, rs.writing, func() (struct{}, error) {
		ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
		defer cancel()
		person := recordID(s).Person
		handles, err := rs.store.EndAll(ctx, person)
		rs.mu.Lock()
		defer rs.mu.Unlock()
		if err != nil {
			rs.unwritten(err)
			return struct{}{}, err
		}
		// Here too, so that they stay ended if the store goes down now. It does not always say
		// which it ended, so none of this person's counts as seen any more, and nor does what
		// was asked about them before now.
		rs.everywhere[person] = time.Now()
		for _, h := range append(handles, s.Handle()) {
			if k := rs.sessions[h]; k != nil {
				k.ended = true
			}
		}
		for _, k := range rs.sessions {
			if k.person == person {
				k.seen = time.Time{}
			}
		}
		for key, t := range rs.tokens {
			if key.person == person {
				t.seen = time.Time{}
			}
		}
		return struct{}{}, nil
	})
	rs.mu.Unlock()
	if !e.wait(writeTimeout) || e.err != nil {
		return ErrUnavailable
	}
	return nil
}

// listed is what the store lists of a person's open sessions, and how many there are.
type listed struct {
	open  []sessionstore.Open
	total int
}

// list returns the open sessions of s's person, at most maxListed, and how many there are.
// s is always among them.
func (rs *records) list(s Session) (open []sessionstore.Open, total int, err error) {
	until := time.Now().Add(patience)
	id := recordID(s)
	rs.mu.Lock()
	l := join(rs, &rs.known(s).list, rs.writing, func() (listed, error) { return rs.readList(id.Person) })
	rs.mu.Unlock()
	if !l.wait(patience) || l.err != nil {
		return nil, 0, ErrUnavailable
	}
	// Others can have the same answer: nobody may change it.
	all, total := l.answer.open, l.answer.total
	if total > len(all) && !slices.ContainsFunc(all, func(o sessionstore.Open) bool { return o.Handle == id.Handle }) {
		// The list gave its turn back: a login must not wait for this question. It begins after
		// the list, so it knows of every logout that the list knows of.
		rs.mu.Lock()
		own := rs.ask(s)
		rs.mu.Unlock()
		switch {
		case !own.wait(time.Until(until)):
			return nil, 0, ErrUnavailable
		case own.answer != nil:
			all = append(slices.Clone(all[:min(len(all), maxListed-1)]), sessionstore.Open{Handle: id.Handle, Record: *own.answer})
		case !errors.Is(own.err, ErrNoSession):
			return nil, 0, ErrUnavailable
		}
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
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

func (rs *records) readList(person sessionstore.Person) (listed, error) {
	ctx, cancel := context.WithTimeout(context.Background(), askTimeout)
	defer cancel()
	all, total, err := rs.store.List(ctx, person, maxListed)
	if err != nil {
		rs.look()
	}
	return listed{open: all, total: total}, err
}

// known is what is known about s. rs.mu is held.
func (rs *records) known(s Session) *known {
	rs.sweep()
	id := recordID(s)
	k := rs.sessions[id.Handle]
	if k == nil {
		k = &known{person: id.Person, expires: s.Expires}
		rs.sessions[id.Handle] = k
	}
	return k
}

// sweep forgets what has expired, once a minute. rs.mu is held.
func (rs *records) sweep() {
	now := rs.now()
	if now.Sub(rs.swept) < time.Minute {
		return
	}
	rs.swept = now
	maps.DeleteFunc(rs.sessions, func(_ string, k *known) bool { return !now.Before(k.expires) })
	maps.DeleteFunc(rs.tokens, func(_ tokenKey, k *knownToken) bool { return !now.Before(k.expires) })
	// No answer takes that long.
	maps.DeleteFunc(rs.everywhere, func(_ sessionstore.Person, at time.Time) bool { return time.Since(at) > time.Minute })
}

// answers notes that the store answered a question that was asked then. rs.mu is held.
func (rs *records) answers(asked time.Time) {
	if asked.After(rs.answered) {
		rs.answered = asked
	}
}

// failed notes that the store did not answer a question that was asked then. If it has answered
// somebody who asked later, one answer is lost, and the store is not down. When each question
// was asked decides, and not when its answer came: a store that stops answering for good has
// answered nobody who asked after that, however late an answer from before comes in. rs.mu is
// held.
func (rs *records) failed(err error, asked time.Time) {
	if rs.answered.After(asked) {
		return
	}
	rs.metrics.StoreReachable(false)
	if !rs.down {
		rs.down = true
		rs.logger.Warn("the session store cannot be reached", "err", err)
		if silent(err) {
			rs.silence = &silence{until: time.Now().Add(patience), over: make(chan struct{})}
		}
	} else if !silent(err) {
		rs.endSilence()
	}
	rs.look()
}

// silent is that no answer came in time. Anything else, such as a connection that is refused, says
// how the store is.
func silent(err error) bool {
	var timed interface{ Timeout() bool }
	return errors.As(err, &timed) && timed.Timeout()
}

// endSilence lets those go on who wait for the store to come back. rs.mu is held.
func (rs *records) endSilence() {
	if rs.silence != nil {
		close(rs.silence.over)
		rs.silence = nil
	}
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
	select {
	case rs.asking <- struct{}{}:
		defer func() { <-rs.asking }()
	case <-time.After(patience):
		rs.mu.Lock()
		defer rs.mu.Unlock()
		return !rs.down // those who kept it waiting find out themselves
	case <-ctx.Done():
		return false
	}
	asking, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	asked := time.Now()
	// Nobody has this session: that it is not there is an answer.
	_, err := rs.store.Ask(asking, sessionstore.ID{Person: sessionstore.PersonOf("", "probe"), Handle: "probe"})
	if ctx.Err() != nil {
		return false
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if err != nil && !errors.Is(err, sessionstore.ErrEnded) {
		rs.failed(err, asked)
		return false
	}
	rs.answers(asked)
	if rs.down {
		rs.down = false
		rs.endSilence()
		rs.logger.Info("the session store can be reached again")
	}
	rs.metrics.StoreReachable(true)
	if rs.lifetime > 0 {
		// The store may have lost its data since. Until this is there again, it accounts for no
		// token of before.
		go func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
			defer cancel()
			if err := rs.store.BeginTokens(ctx); err != nil {
				rs.mu.Lock()
				defer rs.mu.Unlock()
				rs.unwritten(err)
			}
		}()
	}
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
