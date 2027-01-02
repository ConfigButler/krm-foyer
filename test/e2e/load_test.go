//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// What the specs about a lost pod and a rollout share: a page's stream that reconnects, a
// connection that knows its port, and a look at the node for the pod behind that port.

// trail is the connections one request was given, by the client's port. The port finds the
// pod in the node's connection tracking, for a connection that was never answered too.
type trail struct {
	mu    sync.Mutex
	ports []int
	// reused is whether the first of them had carried a request before.
	reused bool
	given  int
}

type trailKey struct{}

// withTrail returns ctx with a trail that the connections of a request made with it are put on.
func withTrail(ctx context.Context) (context.Context, *trail) {
	t := &trail{}
	ctx = context.WithValue(ctx, trailKey{}, t)
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.given == 0 {
			t.reused = info.Reused
		}
		t.given++
		t.add(portOf(info.Conn.LocalAddr()))
	}}), t
}

func (t *trail) add(port int) {
	if port != 0 && !slices.Contains(t.ports, port) {
		t.ports = append(t.ports, port)
	}
}

// seen is the port of the last connection, whether the first was a used one, and how many
// the request was given: more than one is Go's client sending it again by itself.
func (t *trail) seen() (port int, reused bool, given int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.ports) > 0 {
		port = t.ports[len(t.ports)-1]
	}
	return port, t.reused, t.given
}

func portOf(a net.Addr) int {
	if tcp, ok := a.(*net.TCPAddr); ok {
		return tcp.Port
	}
	return 0
}

// trackedTransport is transportTo(addr), whose connections to krm-foyer's name leave their
// port on the request's trail, also when nobody answered. h2 has it offer HTTP/2, as
// browsers do.
func (f *fixture) trackedTransport(addr string, h2 bool) *http.Transport {
	GinkgoHelper()
	foyer, err := url.Parse(f.foyerURL)
	Expect(err).NotTo(HaveOccurred())
	t := f.transportTo(addr)
	t.ForceAttemptHTTP2 = h2
	elsewhere := t.DialContext
	t.DialContext = func(ctx context.Context, network, to string) (net.Conn, error) {
		if to != foyer.Host {
			return elsewhere(ctx, network, to)
		}
		// A second descriptor of the socket, as the dialer closes its own when it gives up.
		socket := -1
		d := net.Dialer{Timeout: 5 * time.Second, Control: func(_, _ string, c syscall.RawConn) error {
			return c.Control(func(fd uintptr) { socket, _ = syscall.Dup(int(fd)) })
		}}
		c, err := d.DialContext(ctx, network, addr)
		if socket >= 0 {
			if on, ok := ctx.Value(trailKey{}).(*trail); ok {
				if at, e := syscall.Getsockname(socket); e == nil {
					if v4, ok := at.(*syscall.SockaddrInet4); ok {
						on.mu.Lock()
						on.add(v4.Port)
						on.mu.Unlock()
					}
				}
			}
			_ = syscall.Close(socket)
		}
		return c, err
	}
	return t
}

// kindOf names what went wrong with a connection.
func kindOf(err error) string {
	var timeout net.Error
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		return "reset"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
		return "no answer"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), strings.Contains(err.Error(), "server closed"):
		return "closed"
	}
	return "failed"
}

// liveStream is a stream that is opened again when it ends, as krm-stream's own client does
// it (runConnection in examples/hello/web/krm-stream.js, with its defaults): after half to
// all of 500 ms, twice that the next time, at most 30 seconds or what Retry-After says if
// that is longer; given up after 8 in a row, or at a 4xx that is no 408 or 429, or an event
// that says it is terminal; and counted from nothing once it was live for 30 seconds.
//
// It differs from a page in two ways, neither in its favour. A browser has all its streams
// to one origin on one HTTP/2 connection, where this has a connection for each. And a browser
// that gets no answer to a connection tries a second one next to it, where this waits 5
// seconds and counts it as a failure.
type liveStream struct {
	who    user
	target string
	via    http.RoundTripper
	// text reads from an object what the spec changes in it.
	text func(krmEvent) any

	mu       sync.Mutex
	openings []opening
	// over is why it was given up.
	over string
	// heard is when each text first arrived.
	heard map[any]time.Time
}

// opening is one attempt to have the stream open.
type opening struct {
	Asked, Synced, Ended time.Time
	Port                 int
	Code                 int
	Marker               string
	// Why is how it ended, or that it never opened.
	Why string
}

const (
	retryAtFirst  = 500 * time.Millisecond
	retryAtMost   = 30 * time.Second
	retries       = 8
	healthyResets = 30 * time.Second
)

// run keeps the stream open until ctx ends.
func (s *liveStream) run(ctx context.Context) {
	for tried := 0; ; tried++ {
		hint, terminal := s.once(ctx)
		if ctx.Err() != nil {
			return
		}
		last := s.last()
		if !last.Synced.IsZero() && last.Ended.Sub(last.Synced) >= healthyResets {
			tried = 0
		}
		if terminal || tried >= retries {
			s.mu.Lock()
			s.over = fmt.Sprintf("given up after %d retries: %s", tried, last.Why)
			s.mu.Unlock()
			return
		}
		ceiling := min(retryAtMost, retryAtFirst<<tried)
		wait := min(retryAtMost, max(ceiling/2+rand.N(ceiling/2), hint))
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return
		}
	}
}

// once opens the stream and reads it until it ends.
func (s *liveStream) once(ctx context.Context) (hint time.Duration, terminal bool) {
	ctx, on := withTrail(ctx)
	marker := "krm-foyer-e2e/" + randomID()
	s.mu.Lock()
	s.openings = append(s.openings, opening{Asked: time.Now(), Marker: marker})
	s.mu.Unlock()
	note := func(change func(*opening)) {
		s.mu.Lock()
		defer s.mu.Unlock()
		change(&s.openings[len(s.openings)-1])
	}
	ended := func(why string) {
		port, _, _ := on.seen()
		note(func(o *opening) { o.Ended, o.Why, o.Port = time.Now(), why, port })
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.target, nil)
	if err != nil {
		ended(err.Error())
		return 0, true
	}
	req.Header.Set("User-Agent", marker)
	for _, c := range s.who.b.jar.Cookies(req.URL) {
		req.AddCookie(c)
	}
	resp, err := s.via.RoundTrip(req)
	if err != nil {
		ended(kindOf(err) + ": " + err.Error())
		return 0, false
	}
	defer func() { _ = resp.Body.Close() }()
	port, _, _ := on.seen()
	note(func(o *opening) { o.Code, o.Port = resp.StatusCode, port })
	var read bytes.Buffer
	defer func() {
		fx.seenMu.Lock()
		defer fx.seenMu.Unlock()
		fx.seen = append(fx.seen, seenResponse{target: s.target, header: resp.Header.Clone(), body: read.Bytes()})
	}()
	if code := resp.StatusCode; code != http.StatusOK {
		_, _ = io.Copy(&read, io.LimitReader(resp.Body, 16<<10))
		ended(fmt.Sprintf("answered %d: %.200s", code, read.Bytes()))
		if after, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
			hint = time.Duration(after) * time.Second
		}
		return hint, code >= 400 && code < 500 && code != http.StatusRequestTimeout && code != http.StatusTooManyRequests
	}
	lines := bufio.NewReader(resp.Body)
	said := ""
	for {
		line, err := lines.ReadString('\n')
		read.WriteString(line)
		if err != nil {
			ended(said + "the stream ended, " + kindOf(err))
			return hint, terminal
		}
		data, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "data: ")
		if !ok {
			continue
		}
		var e krmEvent
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			ended("not an event: " + data)
			return hint, true
		}
		switch {
		case e.Type == "synced":
			note(func(o *opening) { o.Synced = time.Now() })
		case e.Type == "error":
			said = e.Code + " " + e.Message + "; "
			if terminal = e.Terminal; terminal {
				ended(said)
				return hint, true
			}
		case s.text != nil && (e.Type == "added" || e.Type == "modified"):
			s.mu.Lock()
			if s.heard == nil {
				s.heard = map[any]time.Time{}
			}
			if text := s.text(e); s.heard[text].IsZero() {
				s.heard[text] = time.Now()
			}
			s.mu.Unlock()
		}
	}
}

func (s *liveStream) last() opening {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.openings) == 0 {
		return opening{}
	}
	return s.openings[len(s.openings)-1]
}

// live is whether the stream is open and has its snapshot.
func (s *liveStream) live() bool {
	last := s.last()
	return !last.Synced.IsZero() && last.Ended.IsZero()
}

func (s *liveStream) history() ([]opening, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.openings), s.over
}

func (s *liveStream) heardAt(text any) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.heard[text]
}

// notLive are those of streams that are not live now, in words, a few of them.
func notLive(streams []*liveStream) error {
	var n int
	var few []string
	for _, s := range streams {
		if s.live() {
			continue
		}
		if n++; len(few) < 5 {
			_, over := s.history()
			few = append(few, fmt.Sprintf("%s, %+v %s", s.who.name, s.last(), over))
		}
	}
	if n == 0 {
		return nil
	}
	return fmt.Errorf("%d of %d streams are not live:\n%s", n, len(streams), strings.Join(few, "\n"))
}

// keepOpen runs streams until the spec ends, and returns once all of them are live.
func keepOpen(ctx SpecContext, within time.Duration, streams []*liveStream) {
	GinkgoHelper()
	running, stop := context.WithCancel(context.WithoutCancel(ctx))
	var wg sync.WaitGroup
	DeferCleanup(func() {
		stop()
		wg.Wait()
	})
	for _, s := range streams {
		wg.Go(func() { s.run(running) })
	}
	Eventually(func() error { return notLive(streams) }).WithContext(ctx).
		WithTimeout(within).WithPolling(50 * time.Millisecond).Should(Succeed())
}

// onNode runs a command on the fixture's node.
func (f *fixture) onNode(args ...string) string {
	GinkgoHelper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", append([]string{"exec", f.serverContainer}, args...)...).Output()
	Expect(err).NotTo(HaveOccurred(), "%v: %s", args, out)
	return strings.TrimSpace(string(out))
}

var trackedLine = regexp.MustCompile(`sport=(\d+) .*src=(10\.42\.\d+\.\d+) `)

// podIPs is which pod the node sends each connection to krm-foyer's NodePort to, now, by the
// client's port. Only the suite makes any.
func (f *fixture) podIPs() map[int]string {
	GinkgoHelper()
	_, port, err := net.SplitHostPort(f.foyerAddr)
	Expect(err).NotTo(HaveOccurred())
	to := map[int]string{}
	for line := range strings.Lines(f.onNode("conntrack", "-L", "-p", "tcp", "--orig-port-dst", port)) {
		if m := trackedLine.FindStringSubmatch(line); m != nil {
			p, _ := strconv.Atoi(m[1])
			to[p] = m[2]
		}
	}
	return to
}

// sent is one new connection, as the node's connection tracking saw it begin.
type sent struct {
	at time.Time
	ip string
}

// tracker follows the new connections to krm-foyer's NodePort on the node.
type tracker struct {
	mu     sync.Mutex
	byPort map[int][]sent
}

// trackConnections follows them until the spec ends.
func (f *fixture) trackConnections() *tracker {
	GinkgoHelper()
	_, port, err := net.SplitHostPort(f.foyerAddr)
	Expect(err).NotTo(HaveOccurred())
	t := &tracker{byPort: map[int][]sent{}}
	ctx, cancel := context.WithCancel(context.Background())
	// Its own pid first: ending docker exec does not end what it runs.
	cmd := exec.CommandContext(ctx, "docker", "exec", f.serverContainer, "sh", "-c",
		"echo $$; exec conntrack -E -e NEW -p tcp --orig-port-dst "+port+" -o timestamp")
	out, err := cmd.StdoutPipe()
	Expect(err).NotTo(HaveOccurred())
	Expect(cmd.Start()).To(Succeed())
	lines := bufio.NewScanner(out)
	Expect(lines.Scan()).To(BeTrue())
	pid := lines.Text()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for lines.Scan() {
			m := trackedLine.FindStringSubmatch(lines.Text())
			if m == nil {
				continue
			}
			p, _ := strconv.Atoi(m[1])
			t.mu.Lock()
			t.byPort[p] = append(t.byPort[p], sent{time.Now(), m[2]})
			t.mu.Unlock()
		}
	}()
	DeferCleanup(func() {
		_ = exec.Command("docker", "exec", f.serverContainer, "kill", pid).Run() //nolint:noctx // ends at once
		cancel()
		<-done
		_ = cmd.Wait()
	})
	return t
}

// podIP is where the last connection from port that began before at was sent, or "".
func (t *tracker) podIP(port int, at time.Time) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	ip := ""
	for _, s := range t.byPort[port] {
		if s.at.Before(at.Add(50 * time.Millisecond)) {
			ip = s.ip
		}
	}
	return ip
}

// container is the one container of a krm-foyer pod, as the node has it.
type container struct{ pid, cgroup string }

func (f *fixture) containerOf(pod string) container {
	GinkgoHelper()
	id := f.onNode("crictl", "ps", "-q", "--label", "io.kubernetes.pod.name="+pod, "--label", "io.kubernetes.container.name=krm-foyer")
	Expect(id).To(MatchRegexp(`^[0-9a-f]+$`), "the running container of %s", pod)
	c := container{pid: f.onNode("crictl", "inspect", "--output", "go-template", "--template", "{{.info.pid}}", id)}
	Expect(c.pid).To(MatchRegexp(`^[1-9][0-9]*$`))
	_, path, found := strings.Cut(f.onNode("cat", "/proc/"+c.pid+"/cgroup"), "0::")
	Expect(found).To(BeTrue(), "not cgroup v2")
	c.cgroup = "/sys/fs/cgroup" + path
	return c
}

// memory is what the kernel holds against a container's limit, now and at most since it
// started, and that limit: the sockets and files it has open are in it, unlike in the
// process's resident memory.
func (f *fixture) memory(c container) (now, peak, limit float64) {
	GinkgoHelper()
	var read [3]float64
	fields := strings.Fields(f.onNode("cat", c.cgroup+"/memory.current", c.cgroup+"/memory.peak", c.cgroup+"/memory.max"))
	Expect(fields).To(HaveLen(3))
	for i, field := range fields {
		v, err := strconv.ParseFloat(field, 64)
		Expect(err).NotTo(HaveOccurred(), "%v: krm-foyer runs without a memory limit", fields)
		read[i] = v
	}
	return read[0], read[1], read[2]
}

// podChange is something that happened to a pod.
type podChange struct {
	At        time.Time
	Pod, What string
}

// podWatch notes what happens to the pods of a release.
type podWatch struct {
	mu      sync.Mutex
	changes []podChange
	names   map[string]string
}

// watchPods looks four times a second until the spec ends.
func (f *fixture) watchPods(release string) *podWatch {
	w := &podWatch{names: map[string]string{}}
	ctx, stop := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	DeferCleanup(func() {
		stop()
		wg.Wait()
	})
	wg.Go(func() {
		defer GinkgoRecover()
		was := map[string]string{}
		for ctx.Err() == nil {
			_, pods := f.podsOf(release)
			now := map[string]string{}
			for _, p := range pods {
				now[p.name] = map[bool]string{true: "ready", false: "not ready"}[p.ready]
				if p.stopping {
					now[p.name] = "stopping"
				}
			}
			w.mu.Lock()
			for _, p := range pods {
				if p.ip != "" {
					w.names[p.ip] = p.name
				}
				if was[p.name] != now[p.name] {
					w.changes = append(w.changes, podChange{time.Now(), p.name, now[p.name]})
				}
			}
			for name := range was {
				if now[name] == "" {
					w.changes = append(w.changes, podChange{time.Now(), name, "gone"})
				}
			}
			w.mu.Unlock()
			was = now
			select {
			case <-time.After(250 * time.Millisecond):
			case <-ctx.Done():
			}
		}
	})
	return w
}

// name is the pod that had ip, and how it was at.
func (w *podWatch) name(ip string, at time.Time) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	name := w.names[ip]
	if name == "" {
		return ip
	}
	state := ""
	for _, c := range w.changes {
		if c.Pod == name && !c.At.After(at) {
			state = fmt.Sprintf(" (%s for %.1fs)", c.What, at.Sub(c.At).Seconds())
		}
	}
	return name + state
}

func (w *podWatch) since(from time.Time) []podChange {
	w.mu.Lock()
	defer w.mu.Unlock()
	var changes []podChange
	for _, c := range w.changes {
		if !c.At.Before(from) {
			changes = append(changes, c)
		}
	}
	return changes
}

// serving is the fewest pods that were ready, and not stopping, at any time after from.
func (w *podWatch) serving(from time.Time) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := map[string]string{}
	count := func() (n int) {
		for _, what := range now {
			if what == "ready" {
				n++
			}
		}
		return n
	}
	fewest := -1
	for i, c := range w.changes {
		now[c.Pod] = c.What
		// What one look at the pods saw belongs together.
		if last := i == len(w.changes)-1; !last && w.changes[i+1].At.Sub(c.At) < 100*time.Millisecond {
			continue
		}
		if n := count(); c.At.Before(from) || fewest < 0 || n < fewest {
			fewest = n
		}
	}
	return fewest
}

// keepRaw adds a line of JSON to name in E2E_MEASUREMENTS, a directory, when that is set: what
// a measurement saw, beside what its spec concludes.
func keepRaw(name string, v any) {
	GinkgoHelper()
	dir := os.Getenv("E2E_MEASUREMENTS")
	if dir == "" {
		return
	}
	line, err := json.Marshal(v)
	Expect(err).NotTo(HaveOccurred())
	file, err := os.OpenFile(filepath.Join(dir, name+".jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	Expect(err).NotTo(HaveOccurred())
	_, err = file.Write(append(line, '\n'))
	Expect(errors.Join(err, file.Close())).To(Succeed())
}
