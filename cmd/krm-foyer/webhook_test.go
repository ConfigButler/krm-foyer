package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
)

// webhookConfigOf is krm-foyer with a token webhook at webhook, and its site at site.
func webhookConfigOf(t *testing.T, site, webhook string) config {
	t.Helper()
	valkey := miniredis.RunT(t)
	valkey.RequireAuth("right-secret")
	cfg, err := parseConfig(append(slices.Clone(loginArgs), "-oidc-issuer", "https://"+freeAddress(t), "-listen", site, "-metrics-listen", "",
		"-valkey-address", valkey.Addr(), "-valkey-password-file", "/password", "-valkey-tls=false"),
		files(map[string]string{"/secret": "s", "/keys": testSessionKeys, "/password": "right-secret"}), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	cert, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(name, kind string, der []byte) string {
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	// For this, one certificate will do as the server's and as the CA of the API servers.
	crt := write("tls.crt", "CERTIFICATE", cert)
	cfg.webhook = &webhookConfig{listen: webhook, tlsCert: crt, tlsKey: write("tls.key", "PRIVATE KEY", private), clientCA: crt}
	cfg.login.sessions.TokenLifetime, cfg.login.store.TokenLifetime = time.Hour, time.Hour
	return cfg
}

// A webhook that cannot listen stops krm-foyer: a pod without it would say that it is well, and no
// API server would hear that a token has ended.
func TestRunFailsWhenTheWebhookCannotListen(t *testing.T) {
	taken, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()
	done := make(chan error, 1)
	cfg := webhookConfigOf(t, "127.0.0.1:0", taken.Addr().String())
	go func() { done <- run(cfg, slog.New(slog.DiscardHandler)) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "token webhook") {
			t.Fatalf("run = %v, want an error that names the token webhook", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("krm-foyer goes on without its token webhook")
	}
}

// A pod that stops sends API servers to another one at once, also while it still serves others.
func TestTheWebhookStopsFirst(t *testing.T) {
	site, webhook := freeAddress(t), freeAddress(t)
	cfg := webhookConfigOf(t, site, webhook)
	logs := &logBuffer{}
	stopped := make(chan error, 1)
	go func() { stopped <- run(cfg, slog.New(slog.NewTextHandler(logs, nil))) }()
	connect := func(address string) (net.Conn, error) {
		return (&net.Dialer{Timeout: time.Second}).DialContext(t.Context(), "tcp", address)
	}
	within := func(what string, ok func() bool) {
		t.Helper()
		for start := time.Now(); !ok(); time.Sleep(10 * time.Millisecond) {
			if time.Since(start) > 3*time.Second {
				t.Fatalf("no %s:\n%s", what, logs)
			}
		}
	}
	for _, address := range []string{site, webhook} {
		within("answer at "+address, func() bool {
			c, err := connect(address)
			if err != nil {
				return false
			}
			return c.Close() == nil
		})
	}
	// A request that has not come in yet: krm-foyer waits for it, for a while.
	slow, err := connect(site)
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
	within("end of the webhook", func() bool {
		c, err := connect(webhook)
		if err == nil {
			_ = c.Close()
		}
		return err != nil
	})
	select {
	case err := <-stopped:
		t.Fatalf("krm-foyer stopped with the webhook, so this shows nothing: %v", err)
	default:
	}
	_ = slow.Close()
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
}
