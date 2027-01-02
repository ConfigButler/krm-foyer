package tokenwebhook

import (
	"bytes"
	"context"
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
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/session"
)

// authority is a CA.
type authority struct {
	t    *testing.T
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newAuthority(t *testing.T, name string) authority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageCertSign}
	raw, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(raw)
	if err != nil {
		t.Fatal(err)
	}
	return authority{t, cert, key}
}

func (a authority) pem() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: a.cert.Raw})
}

func (a authority) pool() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(a.cert)
	return pool
}

// issue makes a certificate for usage, valid for lasts.
func (a authority) issue(usage x509.ExtKeyUsage, lasts time.Duration) *tls.Certificate {
	a.t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		a.t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "one"}, DNSNames: []string{"webhook.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(lasts), ExtKeyUsage: []x509.ExtKeyUsage{usage}}
	raw, err := x509.CreateCertificate(rand.Reader, template, a.cert, key.Public(), a.key)
	if err != nil {
		a.t.Fatal(err)
	}
	return &tls.Certificate{Certificate: [][]byte{raw}, PrivateKey: key}
}

// Only who has a certificate of the client CA gets a request in. K8: another pod asks the
// webhook, with what a pod can get.
func TestOnlyAPIServersAsk(t *testing.T) {
	serving, clients, other := newAuthority(t, "serving"), newAuthority(t, "clients"), newAuthority(t, "clients")
	file := filepath.Join(t.TempDir(), "ca.crt")
	write := func(content []byte) {
		t.Helper()
		if err := os.WriteFile(file, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(clients.pem())
	cert := serving.issue(x509.ExtKeyUsageServerAuth, time.Hour)
	var logs bytes.Buffer
	asked := 0
	srv, err := NewServer(ServerConfig{
		Certificate:  func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return cert, nil },
		ClientCAFile: file, Logger: slog.New(slog.NewTextHandler(&logs, nil)),
		Handler: New(Config{Tokens: tokensFunc(func(context.Context, session.Token) session.Standing { asked++; return session.TokenOpen })}),
	})
	if err != nil {
		t.Fatal(err)
	}
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.ServeTLS(l, "", "") }()
	defer func() { _ = srv.Close() }()

	ask := func(scheme string, versions uint16, cert *tls.Certificate) (*http.Response, error) {
		client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{ //nolint:gosec // an old version, to see that it is refused
			RootCAs: serving.pool(), ServerName: "webhook.test", MaxVersion: versions, MinVersion: tls.VersionTLS10,
			GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
				if cert == nil {
					return &tls.Certificate{}, nil
				}
				return cert, nil // also if the server did not name its CA
			}}}}
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, scheme+"://"+l.Addr().String()+Path, strings.NewReader(question(t, v1, about())))
		if err != nil {
			t.Fatal(err)
		}
		return client.Do(r)
	}
	self := newAuthority(t, "clients")
	for name, c := range map[string]struct {
		scheme  string
		version uint16
		cert    *tls.Certificate
	}{
		"no certificate":               {"https", 0, nil},
		"no certificate, TLS 1.2":      {"https", tls.VersionTLS12, nil},
		"one of another CA, same name": {"https", 0, other.issue(x509.ExtKeyUsageClientAuth, time.Hour)},
		"one it signed itself":         {"https", 0, &tls.Certificate{Certificate: [][]byte{self.cert.Raw}, PrivateKey: self.key}},
		"the webhook's own":            {"https", 0, cert},
		"one for servers":              {"https", 0, clients.issue(x509.ExtKeyUsageServerAuth, time.Hour)},
		"one that expired":             {"https", 0, clients.issue(x509.ExtKeyUsageClientAuth, -time.Minute)},
		"TLS 1.1":                      {"https", tls.VersionTLS11, clients.issue(x509.ExtKeyUsageClientAuth, time.Hour)},
		"no TLS":                       {"http", 0, nil},
	} {
		resp, err := ask(c.scheme, c.version, c.cert)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				t.Errorf("%s gets an answer", name)
			}
		}
	}
	if asked != 0 {
		t.Errorf("%d of them had the store asked", asked)
	}

	good := clients.issue(x509.ExtKeyUsageClientAuth, time.Hour)
	mustAnswer := func(what string, cert *tls.Certificate) {
		t.Helper()
		resp, err := ask("https", 0, cert)
		if err != nil {
			t.Errorf("%s: %v", what, err)
			return
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 2 {
			t.Errorf("%s: %s %s", what, resp.Proto, resp.Status)
		}
	}
	mustAnswer("an API server", good)
	// A CA that is replaced needs no restart, and one that cannot be read changes nothing.
	write(other.pem())
	mustAnswer("with a renewed CA", other.issue(x509.ExtKeyUsageClientAuth, time.Hour))
	if resp, err := ask("https", 0, good); err == nil {
		_ = resp.Body.Close()
		t.Error("a certificate of the CA that was replaced still gets an answer")
	}
	write([]byte("nonsense"))
	mustAnswer("with a CA file that is broken", good)
	if resp, err := ask("https", 0, nil); err == nil {
		_ = resp.Body.Close()
		t.Error("with a CA file that is broken, anybody gets an answer")
	}

	for name, content := range map[string][]byte{"an empty client CA": nil, "a client CA that is none": []byte("nonsense")} {
		write(content)
		if _, err := NewServer(ServerConfig{ClientCAFile: file, Certificate: srv.TLSConfig.GetCertificate}); err == nil {
			t.Errorf("it starts with %s", name)
		}
	}
	if _, err := NewServer(ServerConfig{ClientCAFile: file + ".none", Certificate: srv.TLSConfig.GetCertificate}); err == nil {
		t.Error("it starts without a client CA")
	}
}
