// Package stream is krm-foyer's /stream: live Kubernetes resources for the browser,
// served by krm-stream's gateway (github.com/ConfigButler/krm-stream). A watch is
// opened as the signed-in user, so Kubernetes decides what a user may watch, as it
// does for /k8s; krm-foyer keeps no list of resources of its own. Resources
// configured for it share one watch per scope instead (see shared.go), and the API
// server still decides, by a SubjectAccessReview for each user.
package stream

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/ConfigButler/krm-stream/gateway"
	"github.com/ConfigButler/krm-stream/gateway/kube"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/rest"

	"github.com/ConfigButler/krm-foyer/internal/gate"
	"github.com/ConfigButler/krm-foyer/internal/interruption"
	"github.com/ConfigButler/krm-foyer/internal/kubeapi"
	"github.com/ConfigButler/krm-foyer/internal/metrics"
	"github.com/ConfigButler/krm-foyer/internal/recheck"
	upstreamerr "github.com/ConfigButler/krm-foyer/internal/upstream"
)

// Config is what streams need to reach the API server, or each of several.
type Config struct {
	// API is the API server, or the several a stream's target names one of.
	API *kubeapi.API
	// RootCAs verifies the API server's certificate. Nil means the system roots.
	RootCAs *x509.CertPool
	// Gate lets requests through: the user's credential, and the bounds every
	// request and response is held to. A stream is cut short by it like any other
	// response.
	Gate *gate.Gate
	// Recheck asks the API server again about the user of every open stream. Nil, or one
	// whose interval is zero, asks nothing. Shared watches need one.
	Recheck *recheck.Checker
	// Shared turns shared watches on for some resources. Nil streams every
	// resource with the user's own token.
	Shared *SharedConfig
	// WriteTimeout bounds each write to the browser. A browser that stops reading
	// ends its stream within it, instead of holding the stream, and its rechecks,
	// until the response duration is up. Zero means DefaultWriteTimeout.
	WriteTimeout time.Duration
}

// DefaultWriteTimeout is the WriteTimeout when none is configured.
const DefaultWriteTimeout = 10 * time.Second

// Streams serves /stream/v1. Create it with New.
type Streams struct {
	api       *kubeapi.API
	transport http.RoundTripper
	gate      *gate.Gate
	logger    *slog.Logger
	writes    time.Duration
	recheck   *recheck.Checker
	// shared is nil without shared watches.
	shared *shared
	// identities are /auth/check's reused answers to who a token belongs to.
	identities *identities
}

// New returns streams from cfg.API.
func New(cfg Config) (*Streams, error) {
	if cfg.API == nil {
		return nil, errors.New("no API server")
	}
	if cfg.Gate == nil {
		return nil, errors.New("no gate")
	}
	s := &Streams{
		identities: newIdentities(nil),
		api:        cfg.API,
		// The user's token is added per request by client-go, from the rest.Config built
		// for that user alone.
		transport: upstreamerr.Transport(cfg.RootCAs),
		recheck:   cfg.Recheck,
		gate:      cfg.Gate,
		logger:    cfg.Gate.Logger(),
		writes:    cfg.WriteTimeout,
	}
	if s.writes == 0 {
		s.writes = DefaultWriteTimeout
	}
	if s.writes < 0 {
		return nil, fmt.Errorf("the write timeout must be positive, got %v", s.writes)
	}
	if cfg.Shared != nil {
		sh, err := newShared(*cfg.Shared, s)
		if err != nil {
			return nil, err
		}
		s.shared = sh
	}
	return s, nil
}

func (s *Streams) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.gate.Interrupt(w, r, &interruption.Interruption{
			Status: http.StatusMethodNotAllowed, Reason: "MethodNotAllowed",
			Message: "a stream is opened with GET",
		})
		return
	}
	a := s.gate.AdmitStream(w, r)
	if a == nil {
		return
	}
	defer a.Close()
	r = a.Request

	// The target names the cluster, and this is where it is resolved. The gateway holds
	// the scope to the same rule for a name; targets has the one that was resolved, or
	// none, so that a target that is missing or not served is refused there.
	scope, scopeErr := gateway.ScopeFromQuery(r.URL.Query())
	var targets []string
	cluster, served := s.api.Named(scope.Target)
	if served {
		targets = []string{scope.Target}
	}
	// The stream's own, so that what stands for it in open is asked about, and nothing else. A call
	// that comes before the gateway knows of the stream needs no check of it: the watch, or the
	// question about a shared one, is still to come.
	rechecks, sharing := new(gateway.Rechecks), scopeErr == nil && s.shared.serves(scope)
	calls := recheck.OpenOptions{Wake: func(time.Time) { rechecks.Request(nil) }}
	if sharing {
		calls = s.shared.calls(rechecks)
	}
	open := s.recheck.Opened(cluster, a.Credential, calls)
	defer open.Close()
	u := &upstream{streams: s, cluster: cluster, userAgent: r.UserAgent(), open: open}
	opts := gateway.Options{
		// The gate has found the user; the gateway only carries the credential back
		// to Clients.
		Principal: func(*http.Request) (gateway.Principal, error) { return a.Credential, nil },
		// krm-foyer keeps no list of resources (docs/design.md, "Access"): what the
		// user may watch is what the API server lets them, since every watch is
		// theirs. The gateway still parses the scope itself and refuses one it will
		// not serve, an API-server address or a credential among them.
		Scopes: gateway.ScopePolicy{Targets: targets, AnyResource: true, AllowLabelSelector: true},
		StreamConfig: gateway.StreamConfig{
			// Kubernetes decides: every watch is opened with the user's own token, and
			// the API server refuses what RBAC does not allow. While the watch is open, the
			// API server is asked again whether that still holds (WhileOpen, below).
			Authorizer:  gateway.AllowAll{},
			Clients:     u.backend,
			Projections: gateway.ProjectionPolicyFunc(project),
			Diagnostics: func(d gateway.Diagnostic) { s.diagnose(a, cluster, d) },
			// Every write to the browser is bounded, so one that stopped reading ends its
			// stream rather than holding it, and a shared stream's rechecks, which wait
			// for the write in progress.
			WriteTimeout:            s.writes,
			ReauthorizationInterval: s.recheck.Interval(), ReauthorizationTimeout: recheck.Timeout,
		},
	}
	if s.recheck.Interval() > 0 { // the gateway panics on a WhileOpen that never runs
		opts.WhileOpen = u
	}
	if s.recheck.TakesCalls() {
		opts.Rechecks = rechecks
	}
	// A scope the gateway refuses goes the user's way, and is refused there.
	if sharing {
		sh := s.shared
		// The user is found again, as Kubernetes knows them, for the reviews.
		opts.Principal = func(r *http.Request) (gateway.Principal, error) { return u.principal(r.Context(), a.Credential) }
		// The shared watch is opened with krm-foyer's own identity, so the API server
		// is asked whether this user may list and watch the scope: before the stream
		// is served from it, at each new snapshot, and every recheck interval. That is all
		// of it: WhileOpen asks with a credential, which this principal is not.
		opts.Authorizer, opts.WhileOpen = gateway.AuthorizerFunc(func(ctx context.Context, p gateway.Principal, scope gateway.Scope) error {
			err := sh.authorize.Authorize(ctx, p, scope)
			if ctx.Err() == nil {
				open.Checked(resultOf(err))
			}
			return signedOut(ctx, a.Credential, err)
		}), nil
		opts.Clients = func(context.Context, string, gateway.Principal) (gateway.Backend, error) { return sh.backend, nil }
		// Only the shared resources, never any resource: the shared identity may watch
		// those alone.
		opts.Scopes = gateway.ScopePolicy{Targets: targets, Resources: sh.resources, AllowLabelSelector: true}
	}
	gateway.Handler(opts).ServeHTTP(w, r)

	if gate.CutShort(r.Context()) {
		// The gateway returns quietly when its context ends. A stream the gate cut
		// short must not end cleanly: abort it, as every response cut short is.
		panic(http.ErrAbortHandler)
	}
}

// project grants any built-in projection: none hides anything from a user who may
// read the whole object through /k8s (docs/design.md, "Streams and editing").
func project(_ context.Context, _ gateway.Principal, _ gateway.Scope, requested gateway.Projection) (gateway.Projection, error) {
	switch requested {
	case "":
		return gateway.ProjectionFull, nil
	case gateway.ProjectionRaw, gateway.ProjectionFull, gateway.ProjectionSpec:
		return requested, nil
	default:
		return "", gateway.ScopeInvalid("no such projection: " + string(requested))
	}
}

// diagnose logs what went wrong behind an error the browser was sent: its code and
// the kind of failure, never its text, which the API server or whatever answered
// instead wrote (see package upstream). A refusal is logged as every refusal is: by
// Kubernetes when it did not let the user list and watch, or did not accept their
// token; by krm-foyer when the scope is not one it serves. A recovered resync is
// routine.
func (s *Streams) diagnose(a *gate.Admission, cluster kubeapi.Cluster, d gateway.Diagnostic) {
	switch d.Code {
	case gateway.CodeResyncRequired:
		s.logger.Debug("stream resynchronised", "cause", upstreamerr.Class(d.Err))
		return
	case gateway.CodeForbidden, gateway.CodeUnauthenticated, gateway.CodeScopeInvalid:
		// FORBIDDEN and UNAUTHENTICATED are Kubernetes' answers: a 403 or 401, or a
		// SubjectAccessReview's denial. SCOPE_INVALID is the API server's only when it
		// does not serve the resource; otherwise the gateway refused the scope.
		var status apierrors.APIStatus
		by := gate.ByFoyer
		if d.Code != gateway.CodeScopeInvalid || errors.As(d.Err, &status) {
			by = gate.ByKubernetes
		}
		a.Refused(by, cluster.Log("code", string(d.Code), "group", d.Scope.Group, "resource", d.Scope.Resource,
			"namespace", d.Scope.Namespace, "name", d.Scope.Name)...)
		return
	}
	s.logger.Warn("API server could not serve a stream", cluster.Log("code", string(d.Code), "terminal", d.Terminal,
		"cause", upstreamerr.Class(d.Err))...)
}

// upstream reaches the API server for one stream, as its user.
type upstream struct {
	streams *Streams
	// cluster is where the API server is.
	cluster   kubeapi.Cluster
	userAgent string
	// open is the stream, for the questions about it while it is open.
	open *recheck.Open
}

// Authorize asks the API server whether the user behind p may still list or watch scope.
// It is krm-stream's WhileOpen, asked every recheck interval. Not when a stream opens or at
// a new snapshot: those open a watch as the user, which the API server decides itself.
func (u *upstream) Authorize(ctx context.Context, p gateway.Principal, scope gateway.Scope) error {
	if _, ok := p.(gate.Credential); !ok {
		return gateway.Unauthenticated("not signed in")
	}
	err := u.open.Ask(ctx, questionOf(scope))
	switch {
	case err == nil:
		return nil
	case errors.Is(err, recheck.ErrDenied):
		return &gateway.StreamError{Code: gateway.CodeForbidden, Terminal: true, Cause: err,
			Message: "Kubernetes no longer lets you list or watch " + scope.Resource}
	case errors.Is(err, recheck.ErrTokenRefused):
		return gateway.Unauthenticated("the API server does not accept this session's token")
	case errors.Is(err, context.Canceled):
		return err // the stream is ending for a reason of its own
	default:
		return couldNotCheck(err)
	}
}

// questionOf is what a stream of scope is asked about: what its watch asked the API server
// for. The same list or watch through /k8s asks the same, and shares its answer.
func questionOf(scope gateway.Scope) recheck.Question {
	a := authorizationv1.ResourceAttributes{
		Group: scope.Group, Version: scope.Version, Resource: scope.Resource, Namespace: scope.Namespace, Name: scope.Name,
	}
	if scope.Name != "" { // how krm-stream watches one object
		a.FieldSelector = &authorizationv1.FieldSelectorAttributes{RawSelector: "metadata.name=" + scope.Name}
	}
	if scope.LabelSelector != "" {
		a.LabelSelector = &authorizationv1.LabelSelectorAttributes{RawSelector: scope.LabelSelector}
	}
	return recheck.Question{Verbs: []string{"list", "watch"}, Attributes: a}
}

// couldNotCheck ends a stream whose user could not be asked about: not an allow, and not
// terminal. The browser opens it again later, and the API server decides then.
func couldNotCheck(err error) error {
	delay, _ := apierrors.SuggestsClientDelay(err)
	se := gateway.UpstreamUnavailable("the API server could not say whether you may still read this; retry later",
		time.Duration(delay)*time.Second)
	se.Cause = err
	return se
}

// backend returns a krm-stream backend that acts as the user behind p. The gateway
// asks for one at every snapshot cycle.
func (u *upstream) backend(_ context.Context, _ string, p gateway.Principal) (gateway.Backend, error) {
	cred, ok := p.(gate.Credential)
	if !ok || cred.Token == "" {
		return nil, gateway.Unauthenticated("not signed in")
	}
	if u.cluster.Server.Host == "" {
		// The scope policy has refused it already. client-go would take it for localhost.
		return nil, gateway.ScopeInvalid("no such target")
	}
	kb, err := kube.NewBackendForConfig(u.userConfig(cred))
	if err != nil {
		return nil, err
	}
	return gateway.ObserveBackend(userBackend{kb, cred}, observer{u.streams.gate.Metrics(), metrics.IdentityUser}), nil
}

// userBackend is a backend that acts as the user behind cred, and tells a refusal from the end
// of their session.
type userBackend struct {
	gateway.Backend
	cred gate.Credential
}

func (b userBackend) Watch(ctx context.Context, scope gateway.Scope) (gateway.Watcher, error) {
	w, err := b.Backend.Watch(ctx, scope)
	if err != nil {
		return nil, signedOut(ctx, b.cred, err)
	}
	return userWatcher{w, b.cred}, nil
}

// userWatcher is a watch of userBackend.
type userWatcher struct {
	gateway.Watcher
	cred gate.Credential
}

func (w userWatcher) Next(ctx context.Context) (gateway.WatchEvent, error) {
	e, err := w.Watcher.Next(ctx)
	e.Err = signedOut(ctx, w.cred, e.Err) // how the API server ends a watch that is open
	return e, signedOut(ctx, w.cred, err)
}

// signedOut returns err, or if it says that Kubernetes refuses cred's user what they asked, and
// that is because they signed out, an error that says so. The API server refuses an ended token
// everything (docs/token-webhook.md), with the same 403 as for what its user may not do.
func signedOut(ctx context.Context, cred gate.Credential, err error) error {
	var se *gateway.StreamError
	if apierrors.IsForbidden(err) || (errors.As(err, &se) && se.Code == gateway.CodeForbidden) {
		if cred.HasSignedOut(ctx) {
			return gateway.Unauthenticated("you have signed out")
		}
	}
	return err
}

// userConfig reaches the API server as the user behind cred. Built by hand, with
// nothing from the environment: no kubeconfig, no in-cluster service account, no
// proxy. The token is the user's and only the user's, and goes to the configured API
// server alone: client-go would follow a redirect and send the token along, so
// krm-stream's client refuses every redirect, as /k8s does, and ends the stream.
func (u *upstream) userConfig(cred gate.Credential) *rest.Config {
	return &rest.Config{
		Host:        u.cluster.Server.String(),
		BearerToken: cred.Token,
		Transport:   u.streams.transport,
		UserAgent:   u.userAgent,
	}
}

// observer counts what krm-stream reports about the watches opened with one identity, and
// the streams that share them.
type observer struct {
	metrics  *metrics.Metrics
	identity string
}

func (o observer) Observe(obs gateway.Observation) {
	switch obs.Kind {
	case gateway.ObservationUpstreamWatchOpened:
		o.metrics.UpstreamWatchOpened(o.identity)
	case gateway.ObservationUpstreamWatchClosed:
		o.metrics.UpstreamWatchClosed(o.identity)
	case gateway.ObservationSharedSubscriptionOpened:
		o.metrics.SharedSubscriptionOpened()
	case gateway.ObservationSharedSubscriptionClosed:
		o.metrics.SharedSubscriptionClosed()
	case gateway.ObservationSharedOverflow:
		o.metrics.SharedOverflow()
	}
}
