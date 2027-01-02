package peers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/metrics"
	"github.com/ConfigButler/krm-foyer/internal/session"
)

// When notices are sent, and how long each step may take.
const (
	// secondAfter is when every pod is told again, with a new lookup: for one that DNS did
	// not list yet, or that did not answer.
	secondAfter = 30 * time.Second
	// minGap is how long after one round for a session the next may start, however often its
	// logout is repeated.
	minGap = time.Second
	// lookupTimeout bounds a DNS lookup, and sendTimeout telling one pod, connecting included.
	lookupTimeout = 2 * time.Second
	sendTimeout   = 3 * time.Second
	// idleConnection is how long a connection to another pod is kept for the next notice.
	idleConnection = 10 * time.Second
)

// What notices may cost this pod. Whoever can sign in can sign out as often as they like, and
// a logout takes only a cookie that has not expired.
//
//   - A session has one goroutine while it is told about, and one more for each pod for the
//     few seconds of a round. Repeats join it: one round a second, one second notice waiting.
//   - maxTelling sessions are told about at once. A logout past that is not sent at all, so
//     somebody who keeps signing out of that many sessions of their own keeps others' from
//     being sent. A handle does not say whose it is, so nothing here can be fair about that.
//   - maxWaiting of them may wait for their second notice. Past that a logout still gets its
//     first, and no second.
//   - maxPeers addresses are told, and maxConnections is how many connections each gets. One
//     that does not answer fills its own, and no other's.
//
// What is left out is counted as failed, and logged. Its streams on other pods end at
// -max-response-duration at the latest.
const (
	maxTelling     = 1000
	maxWaiting     = 500
	maxPeers       = 15
	maxConnections = 16
)

// SenderConfig is what a Sender needs.
type SenderConfig struct {
	// Sealer seals notices: the one for session.PodNotice.
	Sealer  *session.Sealer
	Service Service
	// Lookup lists the pods, this one included. Nil means DNS.
	Lookup func(ctx context.Context, host string) ([]netip.Addr, error)
	// Self is this pod's own addresses, which are not told. Nil means its interfaces'.
	Self    func() ([]netip.Addr, error)
	Logger  *slog.Logger
	Metrics *metrics.Metrics
}

// Sender tells the other pods.
type Sender struct {
	cfg    SenderConfig
	client *http.Client
	// ctx ends what is being sent when Close runs out of time.
	ctx    context.Context
	cancel context.CancelFunc
	// hurry is closed when the pod stops.
	hurry     chan struct{}
	hurryOnce sync.Once
	// closing is closed when no more logouts come.
	closing   chan struct{}
	closeOnce sync.Once
	running   sync.WaitGroup
	// What is logged about each, seldom.
	leftOut, notFound, notTold quiet

	mu sync.Mutex
	// telling has every session being told about, by handle, and a channel that says it
	// was ended again.
	telling map[string]chan struct{}
	waiting int
	closed  bool
}

// NewSender returns a Sender for cfg.
func NewSender(cfg SenderConfig) *Sender {
	if cfg.Lookup == nil {
		cfg.Lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	if cfg.Self == nil {
		cfg.Self = interfaceAddrs
	}
	s := &Sender{cfg: cfg, hurry: make(chan struct{}), closing: make(chan struct{}), telling: map[string]chan struct{}{}}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.client = &http.Client{
		// No Proxy: a pod is reached directly, whatever the environment says.
		Transport: &http.Transport{
			DialContext:            (&net.Dialer{Timeout: sendTimeout}).DialContext,
			MaxConnsPerHost:        maxConnections,
			MaxIdleConnsPerHost:    maxConnections,
			IdleConnTimeout:        idleConnection,
			MaxResponseHeaderBytes: 4 << 10,
			DisableCompression:     true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return s
}

// Tell tells every other pod that the responses of the session handle names end: now, and
// again after secondAfter. It returns at once, whatever the network does.
func (s *Sender) Tell(handle string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if again, ok := s.telling[handle]; ok {
		select {
		case again <- struct{}{}:
		default: // a round for it is due already
		}
		return
	}
	if s.closed || len(s.telling) >= maxTelling {
		s.leaveOut("a logout was not sent to the other pods: too many at once, or krm-foyer is stopping")
		return
	}
	again := make(chan struct{}, 1)
	s.telling[handle] = again
	s.running.Add(1)
	go s.tell(handle, again)
}

// tell runs the rounds for one session: one at once, one secondAfter later, and the same
// again when the session is ended again meanwhile.
func (s *Sender) tell(handle string, again chan struct{}) {
	defer s.running.Done()
	second := false
	for {
		select {
		case <-again: // the round that starts here is for that one too
		default:
		}
		// A round that starts when krm-foyer is stopping is the last one.
		last := second || s.hurrying()
		start := time.Now()
		s.round(handle)
		second = false
		repeated := false
		if !last && s.startWaiting() {
			select {
			case <-time.After(secondAfter - time.Since(start)):
				second = true
			case <-s.hurry:
				second = true
			case <-again:
				repeated = true
			}
			s.stopWaiting()
		}
		if second {
			continue
		}
		// The session is remembered until minGap is over, whatever happened above: a repeat
		// that found it forgotten would start a round of its own.
		select {
		case <-time.After(minGap - time.Since(start)):
		case <-s.closing:
		}
		if !repeated && s.done(handle, again) {
			return
		}
	}
}

// done forgets the session, unless it was ended again since its last round began.
func (s *Sender) done(handle string, again chan struct{}) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(again) > 0 && s.ctx.Err() == nil {
		return false
	}
	delete(s.telling, handle)
	return true
}

func (s *Sender) startWaiting() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waiting >= maxWaiting {
		s.leaveOut("a logout's second notice to the other pods was left out: too many are waiting")
		return false
	}
	s.waiting++
	return true
}

func (s *Sender) stopWaiting() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waiting--
}

// leaveOut counts and logs what a bound kept from being sent.
func (s *Sender) leaveOut(why string) {
	s.cfg.Metrics.LogoutNotice(metrics.NoticeFailed)
	s.leftOut.warn(s.cfg.Logger, why)
}

// round tells every other pod once, all at the same time, and returns when each has answered
// or had its time. So a pod that does not answer holds up none of the others, and only the
// next round for this same session, by sendTimeout at most.
func (s *Sender) round(handle string) {
	pods, err := s.others()
	if err != nil {
		s.cfg.Metrics.LogoutNotice(metrics.NoticeFailed)
		s.notFound.warn(s.cfg.Logger, "no other pod was told of a logout: looking them up failed", "service", s.cfg.Service.Host, "err", err)
		return
	}
	for len(pods) > maxPeers {
		pods = pods[:len(pods)-1]
		s.leaveOut("a pod was not told of a logout: DNS lists too many")
	}
	plain, err := json.Marshal(notice{Version: noticeVersion, Handle: handle, Sent: time.Now().UnixMilli()})
	if err != nil {
		panic(err) // two numbers and a string
	}
	sealed := s.cfg.Sealer.Seal(plain, noticeContext)
	var all sync.WaitGroup
	var mu sync.Mutex
	failed := map[string]string{}
	for _, pod := range pods {
		all.Go(func() {
			if err := s.send(pod, sealed); err != nil {
				s.cfg.Metrics.LogoutNotice(metrics.NoticeFailed)
				mu.Lock()
				defer mu.Unlock()
				failed[pod.String()] = err.Error()
				return
			}
			s.cfg.Metrics.LogoutNotice(metrics.NoticeDelivered)
		})
	}
	all.Wait()
	if len(failed) > 0 {
		s.notTold.warn(s.cfg.Logger, "pods were not told of a logout", "pods", failed)
	}
}

// others looks up the pods, without this one.
func (s *Sender) others() ([]netip.Addr, error) {
	ctx, cancel := context.WithTimeout(s.ctx, lookupTimeout)
	defer cancel()
	pods, err := s.cfg.Lookup(ctx, s.cfg.Service.Host)
	if err != nil {
		return nil, err
	}
	if len(pods) == 0 {
		return nil, errors.New("it lists no pod, not even this one")
	}
	// Without its own addresses this pod tells itself too, which ends nothing more.
	self, _ := s.cfg.Self()
	var others []netip.Addr
	for _, pod := range pods {
		if pod = pod.Unmap(); !slices.Contains(self, pod) {
			others = append(others, pod)
		}
	}
	return others, nil
}

// send tells one pod.
func (s *Sender) send(pod netip.Addr, sealed []byte) error {
	ctx, cancel := context.WithTimeout(s.ctx, sendTimeout)
	defer cancel()
	url := "http://" + netip.AddrPortFrom(pod, s.cfg.Service.Port).String() + Path
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(sealed))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/octet-stream")
	resp, err := s.client.Do(r)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.CopyN(io.Discard, resp.Body, maxNotice) // so that the connection is used again
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("it answered %d", resp.StatusCode)
	}
	return nil
}

// Hurry says that the pod is stopping. The second notices that wait are sent now rather than
// dropped, since a pod that starts while this one stops, as in a rollout, is one they are
// for. A logout from here on is sent once.
func (s *Sender) Hurry() { s.hurryOnce.Do(func() { close(s.hurry) }) }

func (s *Sender) hurrying() bool {
	select {
	case <-s.hurry:
		return true
	default:
		return false
	}
}

// Close is Hurry, and waits until everything is sent or has failed, but never past ctx. A
// round takes lookupTimeout and sendTimeout at most, and two may be left: the one under way
// and the last. Call it when no more logouts can come.
func (s *Sender) Close(ctx context.Context) {
	s.Hurry()
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.closeOnce.Do(func() { close(s.closing) })
	sent := make(chan struct{})
	go func() { s.running.Wait(); close(sent) }()
	select {
	case <-sent:
	case <-ctx.Done():
		telling, _ := s.count()
		s.cfg.Logger.Warn("krm-foyer stopped before the other pods were told of every logout", "sessions", telling)
	}
	s.cancel()
	s.client.CloseIdleConnections()
}

// count is how many sessions are being told about, and how many of those wait for their
// second notice.
func (s *Sender) count() (telling, waiting int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.telling), s.waiting
}

// interfaceAddrs are the addresses of this pod's network interfaces.
func interfaceAddrs() ([]netip.Addr, error) {
	found, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var addrs []netip.Addr
	for _, a := range found {
		if n, ok := a.(*net.IPNet); ok {
			if addr, ok := netip.AddrFromSlice(n.IP); ok {
				addrs = append(addrs, addr.Unmap())
			}
		}
	}
	return addrs, nil
}
