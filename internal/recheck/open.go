package recheck

import (
	"cmp"
	"context"
	"maps"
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
	// maxRecent is how many names of recent calls are remembered.
	maxRecent = 1000
)

// Open is an answer that is open. Create it with Checker.Opened before anything is asked of the
// API server for it, and Close it when it has ended.
type Open struct {
	c       *Checker
	cluster kubeapi.Cluster
	cred    gate.Credential
	opts    OpenOptions
	opened  time.Time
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
	// pause after the last one. First is how many of them go before those of who was not named.
	queued      bool
	left, first int
	due         time.Time
	// question is the last one of AskShared, and owed is since for the next one, if a call had it
	// asked.
	question string
	owed     time.Time
}

// OpenOptions is how an Open is asked about because of a call.
type OpenOptions struct {
	// Wake has the open answer ask about itself now: also if it is doing so already, since that
	// question can be older than the call. It must not wait.
	Wake func()
	// May is for an answer that is asked about with AskShared, and says whether there is room for
	// one more such question.
	May func() bool
}

// calls are the open answers, and which of them are to be asked about because of a call.
type calls struct {
	mu      sync.Mutex
	open    map[*Open]struct{}
	queue   map[*Open]struct{}
	running bool
	// recent is what was called about lately, and when last (Checker.remembered).
	recent map[about]time.Time
}

// about is what a call is about: everything, or a user at a cluster, or everybody there if user is
// empty.
type about struct {
	everything    bool
	cluster, user string
}

func (a about) matches(o *Open) bool {
	return a.everything || o.cluster.Name == a.cluster && (a.user == "" || o.user == "" || o.user == a.user)
}

// WhoIs asks the API server at cluster who the user with this credential is to it.
type WhoIs func(ctx context.Context, cluster kubeapi.Cluster, cred gate.Credential) (string, error)

// TakesCalls reports whether somebody can have open answers checked now.
func (c *Checker) TakesCalls() bool { return c != nil && c.whoIs != nil && c.interval > 0 }

// Opened says that an answer to the user of cred is being opened.
func (c *Checker) Opened(cluster kubeapi.Cluster, cred gate.Credential, opts OpenOptions) *Open {
	o := &Open{c: c, cluster: cluster, cred: cred, opts: opts, stop: func() {}}
	if !c.TakesCalls() {
		return o
	}
	o.opened = c.now()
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
	o.c.calls.mu.Lock()
	known := o.user != ""
	o.c.calls.mu.Unlock()
	if known {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, o.c.timeout)
	defer cancel()
	user, err := o.c.whoIs(ctx, o.cluster, o.cred)
	if err != nil {
		user = ""
	}
	o.IsOf(user)
}

// IsOf says who Kubernetes takes the user of this answer to be. It is for who knows that before
// the Checker asks by itself. A call about them from just before it was opened is about it too: what
// let it be opened can be an answer from before that call, or from an API server that had not heard of
// the change yet.
func (o *Open) IsOf(user string) {
	if !o.c.TakesCalls() {
		return
	}
	s, now := &o.c.calls, o.c.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	o.user = user
	if _, open := s.open[o]; !open {
		return
	}
	called := false
	for a, at := range s.recent {
		if now.Sub(at) > o.c.remembered() || !a.matches(o) {
			continue
		}
		called = true
		if o.opts.May == nil && o.opened.After(at.Add(pause)) {
			continue // it was opened with the user's own token, so the API server has decided since
		}
		o.want(at, now, a.user != "")
	}
	if !called && now.Sub(o.called) <= o.c.remembered() {
		// Every name was about it until now, and none of them was this one.
		o.queued, o.owed = false, time.Time{}
		delete(s.queue, o)
	}
	o.c.start()
}

// remembered is how long a call is about what is opened after it: until no answer is reused that
// was asked for before its second check.
func (c *Checker) remembered() time.Duration { return max(c.ttl, c.timeout) + pause }

// want queues o for the checks that a call at a time leads to. calls.mu is held.
func (o *Open) want(at, now time.Time, named bool) {
	if at.After(o.called) {
		o.called, o.since, o.left = at, at, checksPerCall
		if !now.Before(at.Add(pause)) {
			o.left = 1 // the second one is enough by now
		}
		if !o.queued {
			o.queued, o.due = true, now
			o.c.calls.queue[o] = struct{}{}
		}
	}
	// As long as nobody knows whose an answer is, every name is about it. Those do not go before
	// the one who was meant.
	if named && o.queued && o.user != "" {
		o.first = checksPerCall
	}
}

// Ask is Checker.Ask for this answer. After a call, no answer stands in that was asked for
// before it.
func (o *Open) Ask(ctx context.Context, q Question) error {
	o.c.calls.mu.Lock()
	since := o.since
	o.c.calls.mu.Unlock()
	called := o.asked.Swap(false)
	err := o.c.ask(ctx, o.cluster, o.cred, q, since)
	o.checked(ctx, called, err)
	return err
}

// AskShared is for an answer that an identity of krm-foyer's own asks about, with ask. Question
// holds everything the answer depends on, and a recent answer to it stands in for asking. What ask
// returns is an error for which IsNo is true, if the answer is no.
//
// That one identity asks for everybody, at a limited rate, and who waits too long for an answer loses
// what they have open. So a call alone makes no answer too old here: only the check does that the call
// led to, which May let through.
func (o *Open) AskShared(ctx context.Context, question string, ask func(context.Context) error) error {
	s := &o.c.calls
	s.mu.Lock()
	since := o.owed
	o.question, o.owed = question, time.Time{}
	s.mu.Unlock()
	called := o.asked.Swap(false)
	err := o.c.shared.get(ctx, question, since, o.c.timeout, ask)
	o.checked(ctx, called, err)
	return err
}

// checked counts a check that was there because of a call. Whether it was has to be known when it
// begins: a call can come while the timer's is under way.
func (o *Open) checked(ctx context.Context, called bool, err error) {
	if ctx.Err() == nil && called {
		o.c.metrics.CalledCheck(result(err))
	}
}

// CheckNow has every open answer of a user at a cluster asked about, or of everybody there if
// user is empty. The names are the user's in Kubernetes, and the cluster's in the path, which is
// empty where there is only one. It does not wait, and is about what was being opened too.
func (c *Checker) CheckNow(cluster, user string) { c.call(about{cluster: cluster, user: user}) }

// CheckAll is CheckNow for everybody, at every cluster.
func (c *Checker) CheckAll() { c.call(about{everything: true}) }

func (c *Checker) call(a about) {
	if !c.TakesCalls() {
		return
	}
	s, now := &c.calls, c.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.DeleteFunc(s.recent, func(_ about, at time.Time) bool { return now.Sub(at) > c.remembered() })
	if s.recent[a] = now; len(s.recent) > maxRecent {
		s.recent = map[about]time.Time{{everything: true}: now} // one check too many ends nothing
	}
	for o := range s.open {
		if a.matches(o) {
			o.want(now, now, a.user != "")
		}
	}
	c.start()
}

// start has the queue worked on. calls.mu is held.
func (c *Checker) start() {
	if len(c.calls.queue) > 0 && !c.calls.running {
		c.calls.running = true
		go c.work()
	}
}

// work asks about what is queued, a round at a time, until nothing is.
func (c *Checker) work() {
	for {
		batch, more := c.next(c.now())
		if !more {
			return
		}
		for _, o := range batch {
			o.asked.Store(true)
			o.opts.Wake()
		}
		time.Sleep(round)
	}
}

// next takes the answers to ask about now, and says whether there is anything left to do after. Who
// was named goes first, then who was not asked about yet, then who waits longest: a call about a
// whole cluster does not keep one about a person waiting.
func (c *Checker) next(now time.Time) (batch []*Open, more bool) {
	s := &c.calls
	s.mu.Lock()
	defer s.mu.Unlock()
	var waiting []*Open
	for o := range s.queue {
		switch {
		case o.due.After(now):
		case o.left == 0:
			o.queued, o.first = false, 0
			delete(s.queue, o)
		default:
			waiting = append(waiting, o)
		}
	}
	slices.SortFunc(waiting, func(a, b *Open) int {
		return cmp.Or(cmp.Compare(min(b.first, 1), min(a.first, 1)), cmp.Compare(b.left, a.left), a.due.Compare(b.due))
	})
	for _, o := range waiting {
		if len(batch) == perRound {
			break
		}
		since := o.called
		if o.left < checksPerCall {
			since = since.Add(pause)
		}
		if o.opts.May != nil && !c.shared.has(o.question, since) && !o.opts.May() {
			continue
		}
		o.since, o.owed = since, since
		o.left--
		o.first = max(0, o.first-1)
		o.due = now.Add(pause)
		batch = append(batch, o)
	}
	s.running = len(s.queue) > 0
	return batch, s.running
}
