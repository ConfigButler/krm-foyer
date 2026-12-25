package recheck

import (
	"context"
	"sync"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/metrics"
)

// Answers reuses the API server's answers. The streams and watches a page has open, in
// several tabs perhaps, ask the same question at about the same time; with this, one
// answer serves them all for its lifetime. A question asked by many at once is asked
// once, and all of them wait for that.
//
// Only an answer is kept, a yes or a no. A failure is not: whoever waited for it gets it
// too, and the next to ask asks the API server again.
type Answers struct {
	ttl time.Duration
	now func() time.Time
	// isNo tells the API server's no from its giving no answer.
	isNo func(error) bool
	// identity is whose identity the reviews are sent with, for the metrics.
	identity string
	metrics  *metrics.Metrics

	mu      sync.Mutex
	entries map[string]*answer
	swept   time.Time
}

type answer struct {
	done chan struct{} // closed once err is set
	err  error
	// at is when it was asked for. The API server decided no earlier.
	at time.Time
}

// NewAnswers returns answers that are reused for ttl. isNo tells an error that is the API
// server's no from one that is no answer; identity is whose identity asks, as the metrics
// name it. Nil now means time.Now.
func NewAnswers(ttl time.Duration, now func() time.Time, isNo func(error) bool, identity string, m *metrics.Metrics) *Answers {
	if now == nil {
		now = time.Now
	}
	return &Answers{ttl: ttl, now: now, isNo: isNo, identity: identity, metrics: m, entries: map[string]*answer{}}
}

// Ask answers question: with a recent answer to it, or with what ask, given timeout,
// returns: nil for yes, or why not. Question must hold everything the answer depends on,
// the API server and the user among it. It returns when ctx ends, whether or not there is
// an answer; asking goes on for the others who wait for it.
func (a *Answers) Ask(ctx context.Context, question string, timeout time.Duration, ask func(context.Context) error) error {
	a.mu.Lock()
	now := a.now()
	if now.Sub(a.swept) > a.ttl {
		for k, e := range a.entries {
			if e.isDone() && now.Sub(e.at) >= a.ttl {
				delete(a.entries, k)
			}
		}
		a.swept = now
	}
	e, reused := a.entries[question]
	if reused && e.isDone() && now.Sub(e.at) >= a.ttl {
		reused = false
	}
	if !reused {
		e = &answer{done: make(chan struct{}), at: now}
		a.entries[question] = e
		// Not the caller's context: others may come to wait for this answer, and the
		// caller leaving must not fail them.
		go a.ask(context.WithoutCancel(ctx), question, e, timeout, ask)
	}
	a.mu.Unlock()

	select {
	case <-e.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	if reused && (e.err == nil || a.isNo(e.err)) {
		a.metrics.AccessCheck(a.identity, metrics.SourceCache, a.result(e.err), 0)
	}
	return e.err
}

func (a *Answers) ask(ctx context.Context, question string, e *answer, timeout time.Duration, ask func(context.Context) error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	err := ask(ctx)
	a.metrics.AccessCheck(a.identity, metrics.SourceAPIServer, a.result(err), time.Since(start).Seconds())

	a.mu.Lock()
	defer a.mu.Unlock()
	e.err = err
	if err != nil && !a.isNo(err) && a.entries[question] == e {
		delete(a.entries, question)
	}
	close(e.done)
}

func (e *answer) isDone() bool {
	select {
	case <-e.done:
		return true
	default:
		return false
	}
}

func (a *Answers) result(err error) string {
	switch {
	case err == nil:
		return metrics.ResultAllowed
	case a.isNo(err):
		return metrics.ResultDenied
	default:
		return metrics.ResultError
	}
}
