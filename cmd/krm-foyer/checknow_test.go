package main

import (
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
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/ConfigButler/krm-foyer/internal/session"
)

func TestParseConfigCalls(t *testing.T) {
	apiServers, operators := newCA(t), newCA(t)
	secret := files(map[string]string{"/secret": "s", "/keys": testSessionKeys, "/password": "right-secret",
		"/api-servers": apiServers.pem(), "/operators": operators.pem(), "/both": operators.pem() + apiServers.pem()})
	flags := []string{"-recheck-listen", ":8445", "-recheck-tls-cert-file", "/cert", "-recheck-tls-key-file", "/key", "-recheck-client-ca-file", "/operators"}
	webhook := slices.Concat(valkeyArgs, []string{"-valkey-tls=false", "-webhook-listen", ":8444", "-webhook-tls-cert-file", "/cert",
		"-webhook-tls-key-file", "/key", "-webhook-client-ca-file", "/api-servers"})
	parse := func(base []string, args ...string) (config, error) {
		return parseConfig(slices.Concat(base, args), secret, io.Discard)
	}
	if cfg, err := parse(loginArgs); err != nil || cfg.calls != nil {
		t.Fatalf("without the flags: %+v, %v", cfg.calls, err)
	}
	for name, base := range map[string][]string{"alone": loginArgs, "beside the webhook": webhook} {
		if cfg, err := parse(base, flags...); err != nil || cfg.calls == nil || *cfg.calls != (callsConfig{":8445", "/cert", "/key", "/operators"}) {
			t.Errorf("%s: %+v, %v", name, cfg.calls, err)
		}
	}
	refused := func(what, says string, base []string, args ...string) {
		t.Helper()
		if _, err := parse(base, args...); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: %v, want an error with %q", what, err, says)
		}
	}
	for i := 0; i < len(flags); i += 2 {
		refused("without "+flags[i], "go together", loginArgs, slices.Delete(slices.Clone(flags), i, i+2)...)
	}
	refused("the browsers' address", "of its own", loginArgs, append(slices.Clone(flags), "-listen", ":8445")...)
	refused("the metrics' address", "of its own", loginArgs, append(slices.Clone(flags), "-metrics-listen", ":8445")...)
	refused("the webhook's address", "of its own", webhook, append(slices.Clone(flags), "-recheck-listen", ":8444")...)
	refused("the webhook's CA", "in common", webhook, append(slices.Clone(flags), "-recheck-client-ca-file", "/api-servers")...)
	refused("the webhook's CA among others", "in common", webhook, append(slices.Clone(flags), "-recheck-client-ca-file", "/both")...)
	refused("no interval", "-recheck-interval", loginArgs, append(slices.Clone(flags), "-recheck-interval", "0")...)
	refused("no signing in", "sign-in flags", nil, flags...)
}

// Who changes access calls on a listener of its own, with a certificate of its own CA. Nobody gets
// in with none, or with one that opens the token webhook, and the origin does not know the path. The
// other way round, a caller cannot ask about tokens.
func TestRunTakesCalls(t *testing.T) {
	valkey, serving, operators, apiServers := miniredis.RunT(t), newCA(t), newCA(t), newCA(t)
	dir, origin, calls, webhook := t.TempDir(), freeAddress(t), freeAddress(t), freeAddress(t)
	file := func(name, content string) string {
		name = filepath.Join(dir, name)
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return name
	}
	cert, key := serving.issue(t, x509.ExtKeyUsageServerAuth)
	certFile, keyFile := file("tls.crt", cert), file("tls.key", key)
	cfg, err := parseConfig(slices.Concat(loginArgs, []string{"-oidc-issuer", "https://" + freeAddress(t), "-listen", origin, "-metrics-listen", "",
		"-valkey-address", valkey.Addr(), "-valkey-password-file", file("password", "right-secret"), "-valkey-tls=false",
		"-oidc-client-secret-file", file("secret", "s"), "-session-keys-file", file("keys", testSessionKeys),
		"-recheck-listen", calls, "-recheck-tls-cert-file", certFile, "-recheck-tls-key-file", keyFile, "-recheck-client-ca-file", file("operators", operators.pem()),
		"-webhook-listen", webhook, "-webhook-tls-cert-file", certFile, "-webhook-tls-key-file", keyFile, "-webhook-client-ca-file", file("api-servers", apiServers.pem()),
	}), os.ReadFile, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	valkey.RequireAuth("right-secret")
	logs, stopped := &logBuffer{}, make(chan error, 1)
	go func() { stopped <- run(cfg, slog.New(slog.NewTextHandler(logs, nil))) }()

	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(serving.pem()))
	post := func(url string, from *ca) (int, string) {
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: "foyer.test"}
		if from != nil {
			cert, key := from.issue(t, x509.ExtKeyUsageClientAuth)
			pair, err := tls.X509KeyPair([]byte(cert), []byte(key))
			if err != nil {
				t.Fatal(err)
			}
			tlsConfig.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &pair, nil }
		}
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(`{"user":"alice"}`))
		if err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: tlsConfig}}
		resp, err := client.Do(r)
		if err != nil {
			return 0, err.Error()
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, strings.TrimSpace(string(b))
	}
	const told = `{"thisPod":"checking","otherPods":"told"}`
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		code, said := post("https://"+calls+"/check", operators)
		if code == http.StatusOK && said == told {
			break
		}
		if time.Since(start) > 10*time.Second {
			t.Fatalf("a call = %d %s\n%s", code, said, logs)
		}
	}
	// It tells the other pods, in what only they can read, and listens to them.
	other := valkey.NewSubscriber()
	defer other.Close()
	other.Subscribe("krm-foyer:recheck")
	heard := make(chan string, 1)
	go func() { // all of them: miniredis waits until each message is read
		for m := range other.Messages() {
			select {
			case heard <- m.Message:
			default:
			}
		}
	}()
	if code, said := post("https://"+calls+"/check", operators); code != http.StatusOK {
		t.Errorf("a call = %d %s", code, said)
	}
	select {
	case sealed := <-heard:
		ours, err := session.ParseKeys([]byte(testSessionKeys))
		if err != nil {
			t.Fatal(err)
		}
		if plain, err := ours.For(session.RecheckMessage).Open([]byte(sealed), "krm-foyer:recheck"); err != nil || !strings.Contains(string(plain), `"alice"`) {
			t.Errorf("the others hear %q, %v", plain, err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the others hear nothing")
	}
	for start := time.Now(); valkey.PubSubNumSub("krm-foyer:recheck")["krm-foyer:recheck"] != 2; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("it does not listen to the others")
		}
	}
	for name, tc := range map[string]struct {
		url  string
		from *ca
	}{
		"without a certificate":                  {"https://" + calls + "/check", nil},
		"with one of the API servers":            {"https://" + calls + "/check", apiServers},
		"with one of the CA that it serves with": {"https://" + calls + "/check", serving},
		"without TLS":                            {"http://" + calls + "/check", nil},
		"at the webhook, as a caller":            {"https://" + webhook + "/authorize", operators},
	} {
		if code, said := post(tc.url, tc.from); code == http.StatusOK {
			t.Errorf("%s: %d %s", name, code, said)
		}
	}
	if code, _ := post("http://"+origin+"/check", nil); code != http.StatusNotFound && code != http.StatusMethodNotAllowed {
		t.Errorf("the origin answers a call with %d", code)
	}
	if code, said := post("https://"+webhook+"/authorize", apiServers); code != http.StatusOK {
		t.Errorf("an API server gets %d %s from the webhook", code, said)
	}
	// A pod that stops sends callers to another one at once, also while it still serves a browser.
	slow, err := (&net.Dialer{Timeout: time.Second}).DialContext(t.Context(), "tcp", origin)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = slow.Close() }()
	if _, err := io.WriteString(slow, "GET / HTTP/1.1\r\nHost: foyer"); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil { // run catches it
		t.Fatal(err)
	}
	for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		if code, _ := post("https://"+calls+"/check", operators); code == 0 {
			break
		}
		if time.Since(start) > 3*time.Second {
			t.Fatal("it still takes calls")
		}
	}
	select {
	case err := <-stopped:
		t.Fatalf("krm-foyer stopped with it, so this shows nothing: %v", err)
	default:
	}
	_ = slow.Close()
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
}

// A pod that cannot take calls stops: it would say that it is well, and the caller would hear
// nothing that helps.
func TestRunFailsWhenItCannotTakeCalls(t *testing.T) {
	taken, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()
	cfg := webhookConfigOf(t, "127.0.0.1:0", "127.0.0.1:0")
	cfg.calls = &callsConfig{listen: taken.Addr().String(), tlsCert: cfg.webhook.tlsCert, tlsKey: cfg.webhook.tlsKey, clientCA: cfg.webhook.clientCA}
	done := make(chan error, 1)
	go func() { done <- run(cfg, slog.New(slog.DiscardHandler)) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "calls to check now") {
			t.Fatalf("run = %v, want an error that names the calls", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("krm-foyer goes on without taking calls")
	}
}

// ca is a CA for certificates of a test.
type ca struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newCA(t *testing.T) *ca {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "a CA"}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageCertSign}
	raw, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(raw)
	if err != nil {
		t.Fatal(err)
	}
	return &ca{cert, key}
}

func (c *ca) pem() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.cert.Raw}))
}

// issue returns a certificate for usage and its key, as PEM.
func (c *ca) issue(t *testing.T, usage x509.ExtKeyUsage) (cert, key string) {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "one"}, DNSNames: []string{"foyer.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{usage}}
	raw, err := x509.CreateCertificate(rand.Reader, template, c.cert, private.Public(), c.key)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: raw})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: secret}))
}
