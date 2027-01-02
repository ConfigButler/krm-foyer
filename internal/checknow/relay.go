package checknow

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/metrics"
)

const (
	// publishWithin is how long the Valkey has to take a message.
	publishWithin = time.Second
	// perMessage is how many targets go in one message.
	perMessage = 32
	// fresh is how old a message may be, or how far the clocks of two pods may be apart.
	fresh = time.Minute
	// againAfter is how long a pod waits that could not listen, before it tries again.
	againAfter = time.Second
	// complainEvery is how often the log says that messages were refused.
	complainEvery = time.Minute
)

// Channel passes messages on between pods. sessionstore.Channel is one.
type Channel interface {
	Name() string
	Publish(ctx context.Context, message []byte) error
	Listen(ctx context.Context, listening func(), heard func(message []byte)) error
}

// Sealer seals the messages, which name people, and opens them. session.Keys gives one.
type Sealer interface {
	Seal(plain []byte, context string) []byte
	Open(sealed []byte, context string) ([]byte, error)
}

// message is what one pod tells the others. It is sealed for the name of the channel, with a key
// that only the pods of this deployment have: so nobody else can write one, or take one from
// another deployment in the same Valkey. And each is taken once: a pod remembers the last number
// of every other one, for as long as a message is fresh.
type message struct {
	// From is the pod that sends it, by a name it has until it stops, and Number counts its
	// messages.
	From   string `json:"from"`
	Number uint64 `json:"n"`
	// At is when it was sent, in Unix seconds.
	At int64 `json:"at"`
	// Check is what to check.
	Check []target `json:"check"`
}

// relay tells the other pods about calls, and hears about theirs.
type relay struct {
	cfg Config
	// me is this pod, as it is called in From.
	me string

	mu sync.Mutex
	// next is what will be told once the message that is under way is, or nil.
	next    *batch
	telling bool
	// number is the last message's. Only the one that tells uses it.
	number uint64

	// What follows is for listen alone.
	heard      map[string]sender
	complained time.Time
}

// batch is calls that are told together. Err is there once done is closed.
type batch struct {
	targets map[target]struct{}
	done    chan struct{}
	err     error
}

// sender is another pod that was heard: the number of its last message, and when that came.
type sender struct {
	number uint64
	at     time.Time
}

func newRelay(cfg Config) *relay {
	return &relay{cfg: cfg, me: rand.Text(), heard: map[string]sender{}}
}

// tell tells the other pods, and returns once the channel has taken it. One message is under way
// at a time, and has every call in it that came during the one before: so a crowd of calls is a
// few messages, and the messages of a pod arrive in their order.
func (r *relay) tell(ctx context.Context, t target) error {
	r.mu.Lock()
	b := r.next
	if b == nil {
		b = &batch{targets: map[target]struct{}{}, done: make(chan struct{})}
		r.next = b
	}
	b.targets[t] = struct{}{}
	if !r.telling {
		r.telling = true
		go r.work()
	}
	r.mu.Unlock()
	select {
	case <-b.done:
		return b.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *relay) work() {
	for {
		r.mu.Lock()
		b := r.next
		r.next, r.telling = nil, b != nil
		r.mu.Unlock()
		if b == nil {
			return
		}
		b.err = r.publish(b.targets)
		close(b.done)
	}
}

func (r *relay) publish(targets map[target]struct{}) error {
	ctx, cancel := context.WithTimeout(context.Background(), publishWithin)
	defer cancel()
	some := make([]target, 0, perMessage)
	send := func() error {
		r.number++
		plain, err := json.Marshal(message{From: r.me, Number: r.number, At: r.cfg.Now().Unix(), Check: some})
		if err != nil {
			return err
		}
		some = some[:0]
		return r.cfg.Channel.Publish(ctx, r.cfg.Sealer.Seal(plain, r.cfg.Channel.Name()))
	}
	for t := range targets {
		if some = append(some, t); len(some) == perMessage {
			if err := send(); err != nil {
				return err
			}
		}
	}
	if len(some) == 0 {
		return nil
	}
	return send()
}

// listen hears the other pods until ctx ends. Each time it begins to, it checks everything this
// pod has open: nobody knows what was said before.
func (r *relay) listen(ctx context.Context) {
	listening, first := false, true
	for ctx.Err() == nil {
		err := r.cfg.Channel.Listen(ctx, func() {
			if !listening && !first {
				r.cfg.Logger.Info("this pod hears of calls to other pods again, and checks everything it has open")
			}
			listening, first = true, false
			r.cfg.Metrics.RecheckListening(true)
			r.cfg.Checks.CheckAll()
		}, r.hear)
		if ctx.Err() != nil {
			return
		}
		if listening || first {
			r.cfg.Logger.Warn("this pod does not hear of calls to other pods to check what is open. "+
				"Until it does, those open answers are checked when their interval is over", "err", err)
		}
		listening, first = false, false
		r.cfg.Metrics.RecheckListening(false)
		select {
		case <-ctx.Done():
		case <-time.After(againAfter):
		}
	}
}

// hear takes a message from the channel.
func (r *relay) hear(sealed []byte) {
	m, err := r.open(sealed)
	if errors.Is(err, errOwn) {
		return
	}
	if err != nil {
		r.cfg.Metrics.RecheckMessage(metrics.MessageRefused)
		// The store may publish a message twice, so that one is no news.
		if now := time.Now(); !errors.Is(err, errAgain) && now.Sub(r.complained) >= complainEvery {
			r.complained = now
			r.cfg.Logger.Warn("a message about what to check was refused", "why", err)
		}
		return
	}
	r.cfg.Metrics.RecheckMessage(metrics.MessageTaken)
	for _, t := range m.Check {
		r.cfg.Checks.CheckNow(t.Cluster, t.User)
	}
}

var (
	// errOwn is that this pod sent it, and did it already.
	errOwn = errors.New("its own")
	// errAgain is that it was heard before: it was published twice, or somebody sent it again.
	errAgain = errors.New("it was heard before")
)

// open returns a message that another pod sent just now, and that was not heard before.
func (r *relay) open(sealed []byte) (message, error) {
	plain, err := r.cfg.Sealer.Open(sealed, r.cfg.Channel.Name())
	if err != nil {
		return message{}, errors.New("no pod of this deployment sent it, or one with other session keys")
	}
	var m message
	if json.Unmarshal(plain, &m) != nil || m.From == "" {
		return message{}, errors.New("it cannot be read")
	}
	if m.From == r.me {
		return message{}, errOwn
	}
	now := r.cfg.Now()
	if age := now.Sub(time.Unix(m.At, 0)); age > fresh || age < -fresh {
		return message{}, errors.New("it is old, or the clocks of two pods are more than a minute apart")
	}
	for from, s := range r.heard {
		// Whatever it sent until then is old by now, also if its clock is ahead.
		if now.Sub(s.at) > 2*fresh+time.Second {
			delete(r.heard, from)
		}
	}
	if m.Number <= r.heard[m.From].number {
		return message{}, errAgain
	}
	r.heard[m.From] = sender{m.Number, now}
	return m, nil
}
