package recheck

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/gate"
	"github.com/ConfigButler/krm-foyer/internal/kubeapi"
)

// Who changes access can say so, and then what is open is asked about at once, and not only when
// its interval is over (docs/live-access.md, "A call to check now"). A call decides nothing: it
// only has the same question asked sooner, with the same token.
//
// Each answer that a call is about is asked about twice: at once, and again a moment later. The
// first is for the usual case. The second is for an API server that hears of the change later
// than the caller did: it decides from a cache of its own, and there can be several of them.
const (
	checksPerCall = 2
	// pause is how long after one of these checks the next one of the same answer comes, however
	// often somebody calls.
	pause = time.Second
	// perRound answers are asked about every round: PerSecond in all. A review is cheap, but
	// one that the API server is too busy for ends the answer it is about.
	perRound = 10
	round    = time.Second * perRound / PerSecond
	// PerSecond is how many open answers a pod asks about in a second because of calls.
	PerSecond = 500
	// learnAfter is how long an answer is open before krm-foyer finds out whose it is. Most are
	// over by then.
	learnAfter = time.Second
)

// Open is an answer that is open. Create it with Checker.Opened before anything is asked of the
// API server for it, and Close it when it has ended.
type Open struct {
	c       *Checker
	cluster kubeapi.Cluster
	cred    gate.Credential
	opts    OpenOptions
	stop    context.CancelFunc
	// asked is that the next check is there because of a call, for the count of those.
	asked atomic.Bool

	// What follows is guarded by calls.mu.

	// user is who Kubernetes takes its user to be, or "" as long as that is not known.
	user string
	// called is when the last call about it came, and since is what an answer to its question
	// must be newer than.
	called, since time.Time
	// left is how many checks are still to come, the next of them at due. It is queued until
	// pause after the last one.
	queued bool
	named  bool
	left   int
	due    time.Time
}

// OpenOptions is how an Open is asked about because of a call.
type OpenOptions struct {
	// Wake has the open answer ask about itself now: also if it is doing so already, since that
	// question can be older than the call. It must not wait. Since is what the answer to its
	// question must be newer than, for a question that Open.Ask does not ask.
	Wake func(since time.Time)
	// May says whether there is room for the check now. Nil means always.
	May func() bool
}

// calls are the open answers, and which of them are to be asked about because of a call.
type calls struct {
	mu      sync.Mutex
	open    map[*Open]struct{}
	queue   map[*Open]struct{}
	running bool
	// forget has what is not asked with Open.Ask forget its reused answers (AlsoForget).
	forget func(since time.Time)
}

// WhoIs asks the API server at cluster who the user with this credential is to it.
type WhoIs func(ctx context.Context, cluster kubeapi.Cluster, cred gate.Credential) (string, error)

// TakesCalls reports whether somebody can have open answers checked now.
func (c *Checker) TakesCalls() bool { return c != nil && c.whoIs != nil && c.interval > 0 }

// AlsoForget has f forget whatever was asked before a time, for answers that are reused anywhere
// else than here. It is for building krm-foyer, before the first call.
func (c *Checker) AlsoForget(f func(since time.Time)) { c.calls.forget = f }

// Opened says that an answer to the user of cred is being opened.
func (c *Checker) Opened(cluster kubeapi.Cluster, cred gate.Credential, opts OpenOptions) *Open {
	o := &Open{c: c, cluster: cluster, cred: cred, opts: opts, stop: func() {}}
	if !c.TakesCalls() {
		return o
	}
	ctx, cancel := context.WithCancel(context.Background())
	learn := time.AfterFunc(learnAfter, func() { o.learn(ctx) })
	o.stop = func() { learn.Stop(); cancel() }
	c.calls.mu.Lock()
	defer c.calls.mu.Unlock()
	c.calls.open[o] = struct{}{}
	return o
}

// Close says that the answer has ended.
func (o *Open) Close() {
	o.stop()
	if !o.c.TakesCalls() {
		return
	}
	o.c.calls.mu.Lock()
	defer o.c.calls.mu.Unlock()
	delete(o.c.calls.open, o)
	delete(o.c.calls.queue, o)
}

// learn finds out whose the answer is: the name that a call gives is Kubernetes', and nothing in
// the token says for sure what that is. If nobody can say, every call about the cluster is about
// this answer too.
func (o *Open) learn(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, o.c.timeout)
	defer cancel()
	user, err := o.c.whoIs(ctx, o.cluster, o.cred)
	if err != nil {
		return
	}
	o.c.calls.mu.Lock()
	defer o.c.calls.mu.Unlock()
	o.user = user
}

// Ask is Checker.Ask for this answer. After a call, no answer stands in that was asked for
// before it.
func (o *Open) Ask(ctx context.Context, q Question) error {
	o.c.calls.mu.Lock()
	since := o.since
	o.c.calls.mu.Unlock()
	err := o.c.ask(ctx, o.cluster, o.cred, q, since)
	if ctx.Err() == nil {
		o.Checked(result(err))
	}
	return err
}

// Checked says what a check came to, as AccessCheck's results name it. Ask does it by itself.
func (o *Open) Checked(result string) {
	if o.asked.Swap(false) {
		o.c.metrics.CalledCheck(result)
	}
}

// CheckNow has every open answer of a user at a cluster asked about, or of everybody there if
// user is empty. The names are the user's in Kubernetes, and the cluster's in the path, which is
// empty where there is only one. It does not wait, and is about what was being opened too.
func (c *Checker) CheckNow(cluster, user string) {
	c.call(user != "", func(o *Open) bool {
		return o.cluster.Name == cluster && (user == "" || o.user == "" || o.user == user)
	})
}

// CheckAll is CheckNow for everybody, at every cluster.
func (c *Checker) CheckAll() { c.call(false, func(*Open) bool { return true }) }

func (c *Checker) call(named bool, about func(*Open) bool) {
	if !c.TakesCalls() {
		return
	}
	now := c.now()
	// First, and then what is open: an answer that is opened in between is new already.
	if c.calls.forget != nil {
		c.calls.forget(now)
	}
	s := &c.calls
	s.mu.Lock()
	defer s.mu.Unlock()
	for o := range s.open {
		if !about(o) {
			continue
		}
		o.called, o.since, o.left = now, now, checksPerCall
		o.named = o.named || named
		if !o.queued {
			o.queued, o.due = true, now
			s.queue[o] = struct{}{}
		}
	}
	if len(s.queue) > 0 && !s.running {
		s.running = true
		go c.work()
	}
}

// work asks about what is queued, a round at a time, until nothing is.
func (c *Checker) work() {
	for {
		batch, wait := c.calls.next(c.now())
		if wait == 0 {
			return
		}
		for _, w := range batch {
			w.asked.Store(true)
			w.opts.Wake(w.since)
		}
		time.Sleep(wait)
	}
}

// due is an answer to ask about now, with something newer than since.
type due struct {
	*Open
	since time.Time
}

// next takes the answers to ask about now, and says how long to wait before the next ones: 0 if
// there are none. Who was named goes first, then who was not asked about yet, then who waits
// longest: a call about a whole cluster does not keep one about a person waiting.
func (s *calls) next(now time.Time) (batch []due, wait time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var waiting []*Open
	soon := pause
	for o := range s.queue {
		switch rest := o.due.Sub(now); {
		case rest > 0:
			soon = min(soon, rest)
		case o.left == 0:
			o.queued, o.named = false, false
			delete(s.queue, o)
		default:
			waiting = append(waiting, o)
		}
	}
	slices.SortFunc(waiting, func(a, b *Open) int {
		return cmp.Or(first(a.named, b.named), cmp.Compare(b.left, a.left), a.due.Compare(b.due))
	})
	for _, o := range waiting {
		if len(batch) == perRound {
			break
		}
		if o.opts.May != nil && !o.opts.May() {
			continue
		}
		if o.left < checksPerCall {
			o.since = o.called.Add(pause)
		}
		o.left--
		o.due = now.Add(pause)
		batch = append(batch, due{o, o.since})
	}
	switch {
	case len(s.queue) == 0:
		s.running = false
		return nil, 0
	case len(waiting) > 0:
		return batch, round
	default:
		return nil, max(soon, round)
	}
}

// first orders what is true before what is not.
func first(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return -1
	default:
		return 1
	}
}
