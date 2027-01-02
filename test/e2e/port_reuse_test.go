//go:build e2e

package e2e

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/url"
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

// Who opens many connections from one address, as a load balancer in front of the NodePort
// does, soon uses a port again. kube-proxy's NAT still remembers the connection that had it,
// and the pod it went to. Linux lets a new connection replace that memory if the old one
// ended with a FIN. If the pod ended it with a reset and nothing before it, the new
// connection follows the old one for the 10 seconds the memory lasts: after a rollout, to a
// pod that is gone, where nobody answers.
//
// A process that closes a connection with bytes on it that it has not read sends just that
// reset. Under load that is chance: a request arrives as its connection is closed. Here each
// connection has such bytes on purpose, and each port is used again as soon as the pod is gone.
var _ = Describe("krm-foyer's rollout, for a client that uses its ports again", Label("foyer"), func() {
	It("leaves no port that leads to a pod that is gone", func(ctx SpecContext) {
		const conns = 24
		r := rehearsals["with a watch of each user's own"]
		ns := r.stage(4)
		users := signInRehearsal(ctx, 4, fx.browser)
		origin, err := url.Parse(fx.foyerURL)
		Expect(err).NotTo(HaveOccurred())

		// dial is a connection from port, or from any if that is 0.
		dial := func(port int) (net.Conn, error) {
			d := net.Dialer{Timeout: 5 * time.Second, LocalAddr: &net.TCPAddr{Port: port},
				Control: func(_, _ string, c syscall.RawConn) (err error) {
					if e := c.Control(func(fd uintptr) {
						err = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
					}); e != nil {
						return e
					}
					return err
				}}
			return d.DialContext(ctx, "tcp", fx.foyerAddr)
		}

		ports := make([]int, conns)
		ended := make([]chan struct{}, conns)
		inParallel(conns, conns, func(i int) {
			raw, err := dial(0)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = raw.Close() })
			ports[i], ended[i] = raw.LocalAddr().(*net.TCPAddr).Port, make(chan struct{})
			conn := tls.Client(raw, &tls.Config{ServerName: origin.Hostname(), InsecureSkipVerify: true}) //nolint:gosec // Which pod answers is all this asks.
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, fx.foyerURL+"/k8s/api/v1/namespaces/"+ns+"/configmaps?watch=1&timeoutSeconds=600", nil)
			Expect(err).NotTo(HaveOccurred())
			for _, c := range users[i%len(users)].b.jar.Cookies(req.URL) {
				req.AddCookie(c)
			}
			Expect(req.Write(conn)).To(Succeed())
			resp, err := http.ReadResponse(bufio.NewReader(conn), req)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			// The server reads ahead by one record at most. The others stay where they are.
			for range 3 {
				_, err = conn.Write([]byte("GET /healthz HTTP/1.1\r\nHost: " + origin.Host + "\r\n\r\n"))
				Expect(err).NotTo(HaveOccurred())
				time.Sleep(50 * time.Millisecond)
			}
			go func() {
				defer close(ended[i])
				buf := make([]byte, 4096)
				for err == nil {
					_, err = raw.Read(buf)
				}
				_ = raw.Close()
			}()
		})
		podOf := fx.podIPs()

		_, before := fx.podsOf("krm-foyer")
		fx.kubectl("-n", fx.foyerNamespace, "rollout", "restart", "deployment/krm-foyer")
		var mu sync.Mutex
		var unanswered []string
		used := 0
		inParallel(len(before), len(before), func(p int) {
			eventually(ctx, func() error {
				if _, now := fx.podsOf("krm-foyer"); slices.ContainsFunc(now, func(n foyerPod) bool { return n.uid == before[p].uid }) {
					return fmt.Errorf("%s is still there", before[p].name)
				}
				return nil
			}).WithTimeout(90 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())
			was := fx.trackedEntries()
			inParallel(conns, conns, func(i int) {
				if podOf[ports[i]] != before[p].ip {
					return
				}
				Eventually(ctx, ended[i]).Should(BeClosed())
				at := time.Now()
				conn, err := dial(ports[i])
				mu.Lock()
				defer mu.Unlock()
				used++
				if err == nil {
					_ = conn.Close()
					GinkgoWriter.Printf("port %d answered after %s; it was tracked as %q\n", ports[i], time.Since(at).Round(time.Millisecond), was[ports[i]])
					return
				}
				unanswered = append(unanswered, fmt.Sprintf("port %d: %v\n    tracked before: %s\n    and after:      %s",
					ports[i], err, was[ports[i]], fx.trackedEntries()[ports[i]]))
			})
		})
		fx.settled(ctx, "krm-foyer", before...)
		Expect(used).To(Equal(conns), "every port had a pod that the rollout replaced: %v of %v, %v", ports, podOf, before)
		Expect(unanswered).To(BeEmpty(), "%d of %d: %s", len(unanswered), used, strings.Join(unanswered, "\n"))
	}, SpecTimeout(3*time.Minute))
})

var trackedPort = regexp.MustCompile(`sport=(\d+)`)

// trackedEntries is what the node remembers of each connection to krm-foyer's NodePort, by
// the client's port.
func (f *fixture) trackedEntries() map[int]string {
	GinkgoHelper()
	_, port, err := net.SplitHostPort(f.foyerAddr)
	Expect(err).NotTo(HaveOccurred())
	entries := map[int]string{}
	for line := range strings.Lines(f.onNode("conntrack", "-L", "-p", "tcp", "--orig-port-dst", port)) {
		if m := trackedPort.FindStringSubmatch(line); m != nil {
			p, _ := strconv.Atoi(m[1])
			entries[p] = strings.TrimSpace(line)
		}
	}
	return entries
}
