package servingcert

import (
	"bufio"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/metrics"
)

// pair is a certificate and its key, in PEM.
type pair struct{ cert, key []byte }

var serial int64

// newPair makes a self-signed certificate for localhost that ends at notAfter.
func newPair(t *testing.T, notAfter time.Time) pair {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial++
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "localhost"}, DNSNames: []string{"localhost"},
		NotBefore: time.Unix(0, 0), NotAfter: notAfter, IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pair{
		cert: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		key:  pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
	}
}

// secretVolume is a directory as the kubelet mounts a Secret in it: tls.crt is a link to
// ..data/tls.crt, and ..data a link to a directory that is never written to again. A new
// Secret is a new directory, and one rename of ..data.
type secretVolume struct {
	t       *testing.T
	dir     string
	version int
}

func newVolume(t *testing.T, p pair) *secretVolume {
	t.Helper()
	v := &secretVolume{t: t, dir: t.TempDir()}
	v.replace(p)
	for _, name := range []string{"tls.crt", "tls.key"} {
		if err := os.Symlink(filepath.Join("..data", name), filepath.Join(v.dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	return v
}

// replace swaps in a new version of the Secret. A nil half is left out of it.
func (v *secretVolume) replace(p pair) {
	v.t.Helper()
	v.version++
	name := "..version-" + strconv.Itoa(v.version)
	if err := os.Mkdir(filepath.Join(v.dir, name), 0o700); err != nil {
		v.t.Fatal(err)
	}
	for file, content := range map[string][]byte{"tls.crt": p.cert, "tls.key": p.key} {
		if content == nil {
			continue
		}
		if err := os.WriteFile(filepath.Join(v.dir, name, file), content, 0o600); err != nil {
			v.t.Fatal(err)
		}
	}
	if err := os.Symlink(name, filepath.Join(v.dir, "..data_tmp")); err != nil {
		v.t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(v.dir, "..data_tmp"), filepath.Join(v.dir, "..data")); err != nil {
		v.t.Fatal(err)
	}
	if v.version > 1 {
		if err := os.RemoveAll(filepath.Join(v.dir, "..version-"+strconv.Itoa(v.version-1))); err != nil {
			v.t.Fatal(err)
		}
	}
}

func (v *secretVolume) config(logs io.Writer, m *metrics.Metrics) Config {
	return Config{
		CertFile: filepath.Join(v.dir, "tls.crt"), KeyFile: filepath.Join(v.dir, "tls.key"),
		Logger: slog.New(slog.NewTextHandler(logs, nil)), Expires: m.TLSCertificateExpiry,
	}
}

// logBuffer is a strings.Builder that several goroutines may write to.
type logBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// served is the serial number of the certificate c gives a new connection.
func served(t *testing.T, c *Certificate) string {
	t.Helper()
	got, err := c.GetCertificate(&tls.ClientHelloInfo{ServerName: "localhost"})
	if err != nil {
		t.Fatal(err)
	}
	// What goes over the wire, and that krm-foyer can prove it is its own.
	if len(got.Certificate) == 0 {
		t.Fatal("no certificate is served")
	}
	leaf, err := x509.ParseCertificate(got.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if key, ok := got.PrivateKey.(crypto.Signer); !ok || !leaf.PublicKey.(*ecdsa.PublicKey).Equal(key.Public()) {
		t.Fatal("the certificate is served with another key")
	}
	return leaf.SerialNumber.String()
}

func serialOf(t *testing.T, p pair) string {
	t.Helper()
	block, _ := pem.Decode(p.cert)
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return leaf.SerialNumber.String()
}

// expiry is krm_foyer_tls_certificate_expiry_timestamp_seconds as scraped, or "" without it.
func expiry(t *testing.T, m *metrics.Metrics) string {
	t.Helper()
	w := httptest.NewRecorder()
	m.Handler().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	for line := range strings.Lines(w.Body.String()) {
		if v, ok := strings.CutPrefix(line, "krm_foyer_tls_certificate_expiry_timestamp_seconds "); ok {
			f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			if err != nil {
				t.Fatal(err)
			}
			return strconv.FormatInt(int64(f), 10)
		}
	}
	return ""
}

func unix(at time.Time) string { return strconv.FormatInt(at.Unix(), 10) }

// A renewed Secret reaches new connections, and a response already being sent goes on, over
// HTTP/1.1 and HTTP/2, through the server and the TLS configuration krm-foyer runs with.
func TestARenewedCertificateIsForNewConnections(t *testing.T) {
	for _, proto := range []string{"HTTP/1.1", "HTTP/2.0"} {
		t.Run(proto, func(t *testing.T) {
			first, second := newPair(t, time.Now().Add(time.Hour)), newPair(t, time.Now().Add(48*time.Hour))
			volume := newVolume(t, first)
			cert, err := New(volume.config(io.Discard, nil))
			if err != nil {
				t.Fatal(err)
			}
			more := make(chan string)
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/stream" {
					return
				}
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				for line := range more {
					_, _ = io.WriteString(w, line+"\n")
					w.(http.Flusher).Flush()
				}
			}))
			srv.EnableHTTP2 = proto == "HTTP/2.0"
			srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: cert.GetCertificate}
			// httptest puts a certificate of its own in Certificates, which is only used without
			// GetCertificate, as in run.
			srv.StartTLS()
			defer srv.Close()
			defer close(more)

			roots := x509.NewCertPool()
			roots.AppendCertsFromPEM(first.cert)
			roots.AppendCertsFromPEM(second.cert)
			client := func() *http.Client {
				tr := &http.Transport{ForceAttemptHTTP2: srv.EnableHTTP2, TLSClientConfig: &tls.Config{
					RootCAs: roots, ServerName: "localhost", MinVersion: tls.VersionTLS12,
				}}
				t.Cleanup(tr.CloseIdleConnections)
				return &http.Client{Transport: tr}
			}
			get := func(c *http.Client, path string) *http.Response {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+path, nil)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := c.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				if resp.Proto != proto {
					t.Fatalf("served over %s", resp.Proto)
				}
				return resp
			}
			open := get(client(), "/stream")
			defer func() { _ = open.Body.Close() }()
			lines := bufio.NewReader(open.Body)
			read := func(want string) {
				t.Helper()
				more <- want
				if got, err := lines.ReadString('\n'); err != nil || got != want+"\n" {
					t.Fatalf("the open stream gave %q, %v", got, err)
				}
			}
			read("before")

			volume.replace(second)
			cert.reload()

			resp := get(client(), "/")
			_ = resp.Body.Close()
			if got := resp.TLS.PeerCertificates[0].SerialNumber.String(); got != serialOf(t, second) {
				t.Errorf("a new connection got certificate %s, want the renewed %s", got, serialOf(t, second))
			}
			read("after")
		})
	}
}

// Whatever is wrong with a new pair, the old one goes on being served, the metric goes on
// saying when that one ends, and the log says what is wrong, once, and never holds the key.
func TestABadPairKeepsTheOldCertificate(t *testing.T) {
	end := time.Now().Add(time.Hour)
	good, other := newPair(t, end), newPair(t, end.Add(time.Hour))
	garbled := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("not a key at all")})
	for name, bad := range map[string]pair{
		"no certificate":             {nil, other.key},
		"no key":                     {other.cert, nil},
		"nothing":                    {nil, nil},
		"empty files":                {[]byte{}, []byte{}},
		"another pair's key":         {other.cert, good.key},
		"another pair's certificate": {good.cert, other.key},
		"no PEM in the certificate":  {[]byte("renewing"), other.key},
		"a cut-off certificate":      {other.cert[:len(other.cert)/2], other.key},
		"a cut-off key":              {other.cert, other.key[:len(other.key)/2]},
		"a garbled key":              {other.cert, garbled},
		"the two swapped":            {other.key, other.cert},
		"the key in both":            {other.key, other.key},
	} {
		t.Run(name, func(t *testing.T) {
			var logs logBuffer
			m := metrics.New()
			volume := newVolume(t, good)
			cert, err := New(volume.config(&logs, m))
			if err != nil {
				t.Fatal(err)
			}
			if got := expiry(t, m); got != unix(end) {
				t.Fatalf("the metric says %q at the start, want %s", got, unix(end))
			}

			volume.replace(bad)
			cert.reload()
			cert.reload()
			if got := served(t, cert); got != serialOf(t, good) {
				t.Errorf("serves %s, want the old certificate", got)
			}
			if got := expiry(t, m); got != unix(end) {
				t.Errorf("the metric says %s, want the old certificate's %s", got, unix(end))
			}
			if n := strings.Count(logs.String(), "level=ERROR"); n != 1 {
				t.Errorf("logged %d errors for one bad pair, want 1:\n%s", n, logs.String())
			}
			for _, p := range []pair{good, other} {
				for line := range strings.Lines(string(p.key)) {
					if line = strings.TrimSpace(line); !strings.HasPrefix(line, "-----") && strings.Contains(logs.String(), line) {
						t.Errorf("the log holds the key:\n%s", logs.String())
					}
				}
			}

			// It recovers by itself, and a later failure is a new one.
			volume.replace(other)
			cert.reload()
			if got := served(t, cert); got != serialOf(t, other) {
				t.Errorf("serves %s after a good pair, want that one", got)
			}
			if got := expiry(t, m); got != unix(end.Add(time.Hour)) {
				t.Errorf("the metric says %s after a good pair", got)
			}
			volume.replace(pair{})
			cert.reload()
			if n := strings.Count(logs.String(), "level=ERROR"); n != 2 {
				t.Errorf("logged %d errors for two failures, want 2:\n%s", n, logs.String())
			}
		})
	}
}

// With no old certificate to keep, a bad pair is an error, which stops krm-foyer.
func TestABadPairAtTheStartIsAnError(t *testing.T) {
	a, b := newPair(t, time.Now().Add(time.Hour)), newPair(t, time.Now().Add(time.Hour))
	for name, bad := range map[string]pair{
		"missing": {}, "broken": {[]byte("x"), []byte("y")}, "mismatched": {a.cert, b.key},
	} {
		m := metrics.New()
		if _, err := New(newVolume(t, bad).config(io.Discard, m)); err == nil {
			t.Errorf("%s: no error", name)
		}
		if got := expiry(t, m); got != "" {
			t.Errorf("%s: the metric says %s of a certificate that is not served", name, got)
		}
	}
}

// Run looks for itself, at its interval, until its context ends. An unchanged pair is not
// news: nothing is logged for it.
func TestRunLooksAtItsInterval(t *testing.T) {
	first, second := newPair(t, time.Now().Add(time.Hour)), newPair(t, time.Now().Add(time.Hour))
	volume := newVolume(t, first)
	synctest.Test(t, func(t *testing.T) {
		var logs logBuffer
		cert, err := New(volume.config(&logs, nil))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		go cert.Run(ctx)
		time.Sleep(10*Interval + time.Second)
		if logs.String() != "" {
			t.Errorf("an unchanged pair was logged:\n%s", logs.String())
		}
		volume.replace(second)
		time.Sleep(Interval)
		if got := served(t, cert); got != serialOf(t, second) {
			t.Errorf("serves %s an interval after the change, want the renewed one", got)
		}
		cancel()
		synctest.Wait()
	})
}
