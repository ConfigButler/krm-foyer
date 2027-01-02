// Package servingcert serves krm-foyer's TLS certificate from two mounted files, and a
// renewed one without a restart. See docs/ingress.md, "both TLS models".
package servingcert

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"
)

// Interval is how often the files are read again. The kubelet takes up to a minute or so
// to put a changed Secret in a volume, so a shorter one would gain nothing.
//
// Reading them, rather than waiting for the file system to say they changed: a Secret is
// replaced by renaming a link the files are reached through, which a watch on the files
// does not see, and a watch that was lost would look like a certificate that never changes.
const Interval = 10 * time.Second

// Config names the files, and who hears about them.
type Config struct {
	// CertFile and KeyFile are PEM: the certificate with its chain, and its private key.
	CertFile, KeyFile string
	Logger            *slog.Logger
	// Expires hears when the certificate being served expires, at first and at each renewal.
	// Nil tells nobody.
	Expires func(time.Time)
}

// Certificate is the pair being served: always one that was read whole and fits together.
type Certificate struct {
	cfg     Config
	current atomic.Pointer[tls.Certificate]
	// failure is what was wrong the last time the files were read, already logged. Only
	// Run's goroutine uses it.
	failure string
}

// New reads the pair, and fails when it cannot be served.
func New(cfg Config) (*Certificate, error) {
	c := &Certificate{cfg: cfg}
	pair, err := c.read()
	if err != nil {
		return nil, err
	}
	c.use(pair)
	return c, nil
}

// GetCertificate is for tls.Config: each new connection gets the pair of that moment.
func (c *Certificate) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return c.current.Load(), nil
}

// Run reads the files again every Interval, until ctx ends.
func (c *Certificate) Run(ctx context.Context) {
	tick := time.NewTicker(Interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			c.reload()
		}
	}
}

// reload serves the pair in the files from now on, if it is another one than now and can
// be served. If not, the one being served stays, and the reason is logged once. The two
// files may be read on either side of a swap; such a pair does not fit, and the next read
// is of the new one.
func (c *Certificate) reload() {
	pair, err := c.read()
	if err != nil {
		// Neither error can hold the key: one names the file, the other says what kind of
		// PEM block is missing or that the two do not fit.
		if err.Error() != c.failure {
			c.failure = err.Error()
			c.cfg.Logger.Error("the TLS certificate in the files cannot be served; keeping the old one",
				"err", err, "expires", c.current.Load().Leaf.NotAfter)
		}
		return
	}
	c.failure = ""
	// The key is no news without the certificate: it must fit the public key in it.
	if slices.EqualFunc(pair.Certificate, c.current.Load().Certificate, bytes.Equal) {
		return
	}
	c.use(pair)
	c.cfg.Logger.Info("serving a renewed TLS certificate", "expires", pair.Leaf.NotAfter)
}

func (c *Certificate) read() (*tls.Certificate, error) {
	pair, err := tls.LoadX509KeyPair(c.cfg.CertFile, c.cfg.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("the TLS certificate %s and its key %s: %w", c.cfg.CertFile, c.cfg.KeyFile, err)
	}
	return &pair, nil
}

func (c *Certificate) use(pair *tls.Certificate) {
	c.current.Store(pair)
	if c.cfg.Expires != nil {
		c.cfg.Expires(pair.Leaf.NotAfter)
	}
}
