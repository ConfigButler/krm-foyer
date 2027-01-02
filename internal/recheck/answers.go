package recheck

import (
	"context"
	"sync"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/metrics"
)

// answers reuses the API server's answers. The streams and watches a page has open, in
// several tabs perhaps, ask the same question at about the same time; with this, one
// answer serves them all for its lifetime. A question asked by many at once is asked
// once, and all of them wait for that.
//
// Only an answer is kept, a yes or a no. A failure is not: whoever waited for it gets it
// too, and the next to ask asks the API server again.
type answers struct {
	ttl     time.Duration
	now     func() time.Time
	metrics *metrics.Metrics
	// identity is whose token asks, for the metrics: the user's, or the shared watches'.
	identity string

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

// newAnswers returns answers that identity asks for, and that are reused for ttl.
func newAnswers(ttl time.Duration, now func() time.Time, m *metrics.Metrics, identity string) *answers {
	return &answers{ttl: ttl, now: now, metrics: m, identity: identity, entries: map[string]*answer{}}
}

// has reports whether get would give an answer without asking.
func (a *answers) has(question string, since time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.find(question, since) != nil
}

// find returns the answer to question that stands in for asking, or nil. a.mu is held.
func (a *answers) find(question string, since time.Time) *answer {
	e := a.entries[question]
	if e == nil || e.isDone() && a.now().Sub(e.at) >= a.ttl || !e.at.After(since) {
		return nil
	}
	return e
}

// get answers question: with a recent answer to it, or with what ask, given timeout,
// returns: nil for yes, or why not. Question must hold everything the answer depends on,
// the API server and the user among it. It returns when ctx ends, whether or not there is
// an answer; asking goes on for the others who wait for it. An answer that was asked for at since
// or before is not used, also if it is still being waited for.
func (a *answers) get(ctx context.Context, question string, since time.Time, timeout time.Duration, ask func(context.Context) error) error {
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
	e := a.find(question, since)
	reused := e != nil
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
	if reused && (e.err == nil || IsNo(e.err)) {
		a.metrics.AccessCheck(a.identity, metrics.SourceCache, result(e.err), 0)
	}
	return e.err
}

func (a *answers) ask(ctx context.Context, question string, e *answer, timeout time.Duration, ask func(context.Context) error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	err := ask(ctx)
	a.metrics.AccessCheck(a.identity, metrics.SourceAPIServer, result(err), time.Since(start).Seconds())

	a.mu.Lock()
	defer a.mu.Unlock()
	e.err = err
	if err != nil && !IsNo(err) && a.entries[question] == e {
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

func result(err error) string {
	switch {
	case err == nil:
		return metrics.ResultAllowed
	case IsNo(err):
		return metrics.ResultDenied
	default:
		return metrics.ResultError
	}
}
