package tokenwebhook

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"
)

// ServerConfig is how API servers reach a Handler.
type ServerConfig struct {
	// Address is what to listen on. It is not the address browsers use.
	Address string
	Handler http.Handler
	// Certificate gives the certificate to serve with.
	Certificate func(*tls.ClientHelloInfo) (*tls.Certificate, error)
	// ClientCAFile holds the CA certificates (PEM) of those who may ask: every certificate for
	// clients that they signed may. So it is a CA for this, and not one the cluster has already.
	// It is read again for each connection, so a renewed one needs no restart.
	ClientCAFile string
	// Logger hears of failed handshakes. Nil discards them.
	Logger *slog.Logger
}

// NewServer returns the server for cfg, to be started with ListenAndServeTLS("", ""). Nobody
// gets a request in without a certificate of the client CA, whatever the path.
func NewServer(cfg ServerConfig) (*http.Server, error) {
	if cfg.Certificate == nil {
		return nil, errors.New("no certificate to serve with")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	clients, err := clientCAs(cfg.ClientCAFile)
	if err != nil {
		return nil, err
	}
	// A server with a certificate to ask for, and CAs to check it with. Nothing ever makes one
	// without the other.
	config := func(clients *x509.CertPool) *tls.Config {
		return &tls.Config{
			MinVersion: tls.VersionTLS12, GetCertificate: cfg.Certificate,
			ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clients,
			NextProtos: []string{"h2", "http/1.1"},
		}
	}
	base := config(clients)
	base.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
		now, err := clientCAs(cfg.ClientCAFile)
		if err != nil {
			// The file is being replaced, or is broken. What was read at the start holds on.
			cfg.Logger.Error("the client CA of the token webhook cannot be read; keeping the one from the start", "err", err)
			return nil, nil //nolint:nilnil // it means: go on with the configuration there is
		}
		return config(now), nil
	}
	return &http.Server{
		Addr: cfg.Address, Handler: cfg.Handler, TLSConfig: base,
		ReadHeaderTimeout: 5 * time.Second,
		// Longer than an API server keeps a connection that it does not use.
		IdleTimeout: 2 * time.Minute,
		// An API server sends everything over one connection. What goes over the limit waits there.
		HTTP2:    &http.HTTP2Config{MaxConcurrentStreams: 1000},
		ErrorLog: slog.NewLogLogger(cfg.Logger.Handler(), slog.LevelWarn),
	}, nil
}

func clientCAs(file string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(file) //nolint:gosec // the file is the operator's choice
	if err != nil {
		return nil, fmt.Errorf("the client CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("the client CA: no PEM certificates in %s", file)
	}
	return pool, nil
}
