// Package proxy is krm-foyer's API half: it sends a browser's Kubernetes API request to the
// API server with the user's own token, and lets the API server decide. It makes
// no access decision of its own. What it does refuse is listed as interruptions in
// docs/design.md.
package proxy

import (
	"crypto/x509"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"

	"github.com/ConfigButler/krm-foyer/internal/gate"
	"github.com/ConfigButler/krm-foyer/internal/interruption"
	"github.com/ConfigButler/krm-foyer/internal/kubeapi"
	"github.com/ConfigButler/krm-foyer/internal/metrics"
	"github.com/ConfigButler/krm-foyer/internal/recheck"
	"github.com/ConfigButler/krm-foyer/internal/upstream"
)

// Config is what the proxy needs to reach the API server, or each of several.
type Config struct {
	// API is the path the proxy serves, and the API server it leads to.
	API *kubeapi.API
	// RootCAs verifies the API server's certificate. Nil means the system roots.
	RootCAs *x509.CertPool
	// Gate lets requests through: the user's credential, and the bounds every
	// request and response is held to. The proxy logs and counts where it does.
	Gate *gate.Gate
	// Recheck asks the API server again about the user of every open response that
	// holds objects. Nil, or one whose interval is zero, asks nothing.
	Recheck *recheck.Checker
	// MaxResponseBytes is the most decoded bytes a response may have. Zero means
	// DefaultMaxResponseBytes.
	MaxResponseBytes int64
}

// DefaultMaxResponseBytes is the response-byte limit when none is configured.
const DefaultMaxResponseBytes = 32 << 20

// Proxy serves the Kubernetes API's path. Create it with New.
type Proxy struct {
	api       *kubeapi.API
	transport http.RoundTripper
	gate      *gate.Gate
	logger    *slog.Logger
	errorLog  *log.Logger
	metrics   *metrics.Metrics
	maxBytes  int64
	recheck   *recheck.Checker
}

// New returns a proxy to cfg.API.
func New(cfg Config) (*Proxy, error) {
	if cfg.API == nil {
		return nil, errors.New("no API server")
	}
	if cfg.Gate == nil {
		return nil, errors.New("no gate")
	}
	maxBytes := cfg.MaxResponseBytes
	if maxBytes == 0 {
		maxBytes = DefaultMaxResponseBytes
	}
	if maxBytes < 0 {
		return nil, fmt.Errorf("the response-byte limit must be positive, got %d", maxBytes)
	}
	cfg.Gate.Metrics().BoundLimit(metrics.BoundResponseBytes, float64(maxBytes))
	return &Proxy{
		api: cfg.API,
		// Compression is on in it: with the browser's Accept-Encoding dropped, the
		// transport asks for gzip and decodes it, so the browser gets plain bytes.
		transport: upstream.Transport(cfg.RootCAs),
		recheck:   cfg.Recheck,
		gate:      cfg.Gate,
		logger:    cfg.Gate.Logger(),
		errorLog:  slog.NewLogLogger(cfg.Gate.Logger().Handler(), slog.LevelWarn),
		metrics:   cfg.Gate.Metrics(),
		maxBytes:  maxBytes,
	}, nil
}

// requestHeaders are the only browser headers that go upstream. Everything else is
// dropped: Authorization, Impersonate-*, Cookie, forwarding headers and
// Accept-Encoding among them. checkAuditID has been at Audit-Id.
var requestHeaders = []string{"Accept", "Content-Type", "User-Agent", "Audit-Id"}

// responseHeaders are the only upstream headers that reach the browser.
var responseHeaders = []string{
	"Content-Type", "Content-Length", "Audit-Id", "Warning", "Retry-After",
	"X-Kubernetes-Pf-Flowschema-Uid", "X-Kubernetes-Pf-Prioritylevel-Uid",
}

// contentTypes are the media types allowed back to the browser: what the API server
// serves, and text/plain for logs. Anything else, HTML above all, is held back.
var contentTypes = map[string]bool{
	"application/json":                    true,
	"application/yaml":                    true,
	"application/vnd.kubernetes.protobuf": true,
	"application/cbor":                    true,
	"application/cbor-seq":                true,
	"application/com.github.proto-openapi.spec.v2@v1.0+protobuf": true,
	"application/com.github.proto-openapi.spec.v3@v1.0+protobuf": true,
	"text/plain": true,
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// RequestURI is the request target as it arrived. r.URL.Path is a decoded copy
	// and is never consulted: one parse, of the bytes that are forwarded.
	raw, _, _ := strings.Cut(r.RequestURI, "?")
	cluster, path, refused := CheckPath(p.api, raw)
	if refused != nil {
		p.interrupt(w, r, refused)
		return
	}
	// Any Upgrade field counts, even after an empty one: Get reads only the first.
	if r.Method == http.MethodConnect || len(r.Header.Values("Upgrade")) > 0 {
		p.interrupt(w, r, &interruption.Interruption{
			Status: http.StatusNotImplemented, Reason: "NotImplemented",
			Message: "upgrade protocols (exec, attach, port-forward, WebSocket) are not supported by krm-foyer",
		})
		return
	}

	var tokenRefused atomic.Bool // set before Begin says no
	a := p.gate.AdmitRechecked(w, r, p.again(cluster, r.Method, path, r.URL.RawQuery, &tokenRefused))
	if a == nil {
		return
	}
	defer a.Close()
	r, cred := a.Request, a.Credential
	// Once the user is known, so that the refusal's log line names them.
	if refused := checkAuditID(r.Header); refused != nil {
		a.Interrupt(w, refused)
		return
	}

	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL = upstreamURL(cluster, path, pr.In.URL.RawQuery)
			pr.Out.Host = ""
			h := http.Header{}
			for _, k := range requestHeaders {
				if v, ok := pr.In.Header[k]; ok {
					h[k] = v
				}
			}
			h.Set("Authorization", "Bearer "+cred.Token)
			pr.Out.Header = h
		},
		Transport: p.transport,
		// What ReverseProxy logs itself (a body copy that failed partway, say) goes
		// to the structured log, not the standard logger.
		ErrorLog: p.errorLog,
		// Watches and logs stream: write every chunk as it arrives.
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			if !a.Begin() {
				return accessEnded(tokenRefused.Load())
			}
			if err := checkResponse(resp); err != nil {
				return err
			}
			if refusals[resp.StatusCode] {
				a.Refused(gate.ByKubernetes, "status", resp.StatusCode, "reason", http.StatusText(resp.StatusCode))
			}
			return p.limitBytes(a, resp)
		},
		// ReverseProxy hands its error handler the outgoing request, whose headers
		// are the allowlisted ones. How to answer depends on the browser's request.
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if !a.Begin() {
				err = accessEnded(tokenRefused.Load())
			}
			if refused := p.upstreamError(r, cluster, err); refused != nil {
				a.Interrupt(w, refused)
			}
		},
	}
	rp.ServeHTTP(&headWriter{ResponseWriter: w}, r)
}

// upstreamURL is where a request for path at cluster, as CheckPath returned them, goes.
func upstreamURL(cluster kubeapi.Cluster, path, query string) *url.URL {
	return &url.URL{
		Scheme: cluster.Server.Scheme, Host: cluster.Server.Host,
		// Opaque is written to the request line as is, so the path sent is the API
		// server's own and then byte-for-byte the path checked. kubeapi.New and CheckPath
		// refused "//", so Go cannot read it as an authority.
		Opaque:   cluster.Server.Path + path,
		RawQuery: query,
	}
}

// maxAuditIDBytes is the longest Audit-ID passed on. A UUID has 36, and
// gitops-reverser's longest, "chg-", a change key of 63 and a number, about 80.
const maxAuditIDBytes = 128

// checkAuditID refuses an Audit-ID that is not one plain value: the ID the API server
// records the request under, which a client may choose and which says nothing about
// who it is. Dropping a bad one instead would let a write succeed without the link to
// it that its sender relies on, and passing on a repeated one would let the API server
// choose.
func checkAuditID(h http.Header) *interruption.Interruption {
	ids, sent := h["Audit-Id"]
	if !sent {
		return nil
	}
	if len(ids) == 1 && ids[0] != "" && len(ids[0]) <= maxAuditIDBytes &&
		!strings.ContainsFunc(ids[0], func(c rune) bool { return c <= ' ' || c > '~' }) {
		return nil
	}
	return &interruption.Interruption{
		Status: http.StatusBadRequest, Reason: "BadRequest",
		Message: fmt.Sprintf("the Audit-ID header must be sent once, with 1 to %d printable ASCII characters and no spaces", maxAuditIDBytes),
	}
}

// refusals are the API server's answers that refuse the user, rather than fail:
// not signed in, not allowed, in conflict, or invalid. Each is logged, as
// krm-foyer's own refusals are.
var refusals = map[int]bool{
	http.StatusUnauthorized: true, http.StatusForbidden: true,
	http.StatusConflict: true, http.StatusUnprocessableEntity: true,
}

// checkResponse applies the upstream response rules (docs/design.md). An error it
// returns is an *interruption.Interruption, answered by upstreamError.
func checkResponse(resp *http.Response) error {
	if resp.StatusCode >= 300 && resp.StatusCode < 400 && resp.StatusCode != http.StatusNotModified {
		return &interruption.Interruption{
			Status: http.StatusBadGateway, Reason: "BadGateway",
			Message: "the API server answered with a redirect, which krm-foyer does not follow or pass on",
			Causes:  []interruption.Cause{{Reason: "Redirect", Field: "Location", Message: resp.Header.Get("Location")}},
		}
	}
	// Go's transport removes Content-Encoding when it decoded the body itself, so
	// one still here is an encoding the browser did not ask for and cannot be
	// bounded by its decoded size.
	if enc := resp.Header.Values("Content-Encoding"); len(enc) > 0 {
		return heldBack("Content-Encoding", strings.Join(enc, ", "))
	}
	// Repeated header fields are ambiguous: the browser takes the last usable value,
	// and Get would check the first. Content-Type has exactly one meaning or none.
	if cts := resp.Header.Values("Content-Type"); len(cts) > 1 {
		return heldBack("Content-Type", strings.Join(cts, ", "))
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" || !emptyBody(resp) {
		// A browser splits a Content-Type on commas and uses the last type it can
		// parse; Go's parser does not split. The API server never sends a comma, so
		// refusing one keeps the two from ever having to agree.
		media, _, err := mime.ParseMediaType(ct)
		if err != nil || !contentTypes[media] || strings.Contains(ct, ",") {
			return heldBack("Content-Type", ct)
		}
	}

	h := http.Header{}
	for _, k := range responseHeaders {
		if v, ok := resp.Header[k]; ok {
			h[k] = v
		}
	}
	interruption.SetHeaders(h)
	resp.Header = h
	// Trailers are headers too, and none is on the allowlist. The transport fills
	// this in again when the body ends; headWriter discards that copy.
	resp.Trailer = nil
	return nil
}

// limitBytes holds resp to the response-byte limit: refused with a 502 when its
// length is known to be past it, and otherwise cut short when byte limit+1 arrives.
// The bytes counted are decoded ones, since the transport decodes gzip.
func (p *Proxy) limitBytes(a *gate.Admission, resp *http.Response) error {
	if resp.ContentLength > p.maxBytes && !emptyBody(resp) {
		p.metrics.BoundReached(metrics.BoundResponseBytes)
		return tooLarge(p.maxBytes)
	}
	resp.Body = &limitedBody{body: resp.Body, limit: p.maxBytes, metrics: p.metrics, over: func() {
		p.metrics.BoundReached(metrics.BoundResponseBytes)
		// The copy is not blocked: it ends with this read, and ReverseProxy aborts
		// the response once the bytes within the limit are written.
		a.Cut(gate.CauseResponseBytes)
	}}
	return nil
}

// emptyBody reports whether resp has no body for the browser to interpret. A HEAD
// response never has one; its Content-Length describes the GET.
func emptyBody(resp *http.Response) bool {
	return resp.Request != nil && resp.Request.Method == http.MethodHead ||
		resp.ContentLength == 0 || resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified
}

// heldBack names the field in its message, which is logged, and its value only in a
// cause, which is not: the value is the API server's text (see package upstream).
func heldBack(field, value string) *interruption.Interruption {
	return &interruption.Interruption{
		Status: http.StatusBadGateway, Reason: "BadGateway",
		Message: "the API server answered with content krm-foyer does not pass on, by its " + field,
		Causes:  []interruption.Cause{{Reason: "HeldBack", Field: field, Message: value}},
	}
}

// accessEnded is for a read that the API server let in, and said no to before any of its answer
// was passed on. Asking again gets the API server's own refusal.
func accessEnded(tokenRefused bool) *interruption.Interruption {
	if tokenRefused {
		// As for any request without a session: signing in again gives a token that it takes.
		return &interruption.Interruption{
			Status: http.StatusUnauthorized, Reason: "Unauthorized",
			Message: "the API server does not accept this session's token any more",
		}
	}
	return &interruption.Interruption{
		Status: http.StatusForbidden, Reason: "AccessEnded",
		Message: "the API server says that you may not read this any more",
	}
}

// upstreamError is the interruption to answer r with for err, or nil when nobody
// is left to answer. It panics with http.ErrAbortHandler when the gate cut r short.
func (p *Proxy) upstreamError(r *http.Request, cluster kubeapi.Cluster, err error) *interruption.Interruption {
	var refused *interruption.Interruption
	if errors.As(err, &refused) {
		return refused
	}
	if gate.CutShort(r.Context()) {
		// The request may have reached Kubernetes, so no interruption may say it
		// did not, and an empty answer would pass for a complete one.
		panic(http.ErrAbortHandler)
	}
	if r.Context().Err() != nil {
		return nil // the browser went away; nobody is left to answer
	}
	p.logger.Warn("API server unreachable", cluster.Log("cause", upstream.Class(err))...)
	return &interruption.Interruption{
		Status: http.StatusBadGateway, Reason: "BadGateway",
		Message: "the API server could not be reached",
	}
}

func (p *Proxy) interrupt(w http.ResponseWriter, r *http.Request, i *interruption.Interruption) {
	p.gate.Interrupt(w, r, i)
}

// headWriter lets through only the response head that checkResponse approved.
// ReverseProxy writes upstream headers at two other moments, both past the
// allowlist: an informational (1xx) response's headers before the final response,
// and trailers after the body. The first are dropped with the 1xx status; header
// writes after the head is sent go to a map nobody reads.
type headWriter struct {
	http.ResponseWriter
	sent    bool
	discard http.Header
}

func (w *headWriter) Header() http.Header {
	if w.sent {
		if w.discard == nil {
			w.discard = http.Header{}
		}
		return w.discard
	}
	return w.ResponseWriter.Header()
}

func (w *headWriter) WriteHeader(code int) {
	if code >= 100 && code < 200 {
		return
	}
	w.sent = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *headWriter) Write(b []byte) (int, error) {
	w.sent = true
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach Flush on the real writer.
func (w *headWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
