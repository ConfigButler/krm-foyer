// Package recheck asks the API server, while an answer is open, whether its user may
// still read what it holds. Kubernetes checks a watch when it starts and never again,
// so without this an open answer outlives the access it was opened with.
//
// It adds no access rule of krm-foyer's: the question is a SelfSubjectAccessReview, sent
// with the user's own token, and the API server's answer to it is what ends the open one.
// See docs/live-access.md, "Part 1".
package recheck

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/ConfigButler/krm-stream/gateway/kube"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	authorizationclient "k8s.io/client-go/kubernetes/typed/authorization/v1"
	"k8s.io/client-go/rest"

	"github.com/ConfigButler/krm-foyer/internal/gate"
	"github.com/ConfigButler/krm-foyer/internal/kubeapi"
	"github.com/ConfigButler/krm-foyer/internal/metrics"
	"github.com/ConfigButler/krm-foyer/internal/upstream"
)

const (
	// DefaultInterval is how often an open answer is asked about when none is configured.
	DefaultInterval = 30 * time.Second
	// DefaultDecisionTTL is how long an answer is reused when none is configured.
	DefaultDecisionTTL = 10 * time.Second
	// Timeout bounds one check, however many reviews it takes.
	Timeout = 10 * time.Second
)

// What the API server says instead of yes. Any other error is no answer at all: not a no,
// and never a yes.
var (
	ErrDenied       = errors.New("the API server no longer allows it")
	ErrTokenRefused = errors.New("the API server does not accept the token")
)

// Question is what an open answer is asked about: whether its user may do any one of
// Verbs with Attributes, whose own Verb is left empty.
type Question struct {
	Verbs      []string
	Attributes authorizationv1.ResourceAttributes
}

// Config is how often to ask, and how to reach the API server.
type Config struct {
	// RootCAs verifies the API server's certificate. Nil means the system roots.
	RootCAs *x509.CertPool
	// Interval is how often each open answer is asked about. Zero asks nothing.
	Interval time.Duration
	// DecisionTTL is how long an answer is reused for the same question. Lost access ends
	// an open answer within Interval + DecisionTTL + Timeout.
	DecisionTTL time.Duration
	// Logger receives one line per check that got no answer. Nil discards them.
	Logger *slog.Logger
	// Metrics counts the checks. Nil counts nothing.
	Metrics *metrics.Metrics
	// Now is the clock the lifetime of an answer is measured by. Nil means time.Now.
	Now func() time.Time
	// WhoIs has the Checker take calls to check what is open now (CheckNow), and is how it finds
	// out whom a call is about. Nil takes none.
	WhoIs WhoIs
}

// Checker asks the API server about open answers. Create it with New.
type Checker struct {
	interval, ttl, timeout time.Duration
	transport              http.RoundTripper
	logger                 *slog.Logger
	answers                *answers // that the users' own tokens ask for
	shared                 *answers // that the shared watches' identity asks for (Open.AskShared)
	metrics                *metrics.Metrics
	now                    func() time.Time
	whoIs                  WhoIs
	calls                  calls
}

// New returns a checker.
func New(cfg Config) (*Checker, error) {
	if cfg.Interval < 0 {
		return nil, fmt.Errorf("the recheck interval must not be negative, got %v", cfg.Interval)
	}
	if cfg.Interval > 0 && (cfg.DecisionTTL <= 0 || cfg.DecisionTTL > cfg.Interval) {
		return nil, fmt.Errorf("the decision lifetime must be positive and no longer than the recheck interval, got %v and %v",
			cfg.DecisionTTL, cfg.Interval)
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Checker{
		interval: cfg.Interval, ttl: cfg.DecisionTTL, timeout: Timeout,
		transport: upstream.Transport(cfg.RootCAs), logger: logger,
		answers: newAnswers(cfg.DecisionTTL, now, cfg.Metrics, metrics.IdentityUser),
		shared:  newAnswers(cfg.DecisionTTL, now, cfg.Metrics, metrics.IdentityShared),
		metrics: cfg.Metrics, now: now, whoIs: cfg.WhoIs,
		calls: calls{open: map[*Open]struct{}{}, queue: map[*Open]struct{}{}, recent: map[about]time.Time{}},
	}, nil
}

// Interval is how often to ask about an open answer. Zero, also of a nil checker, means
// never.
func (c *Checker) Interval() time.Duration {
	if c == nil {
		return 0
	}
	return c.interval
}

// DecisionTTL is how long an answer is reused.
func (c *Checker) DecisionTTL() time.Duration { return c.ttl }

// Ask asks cluster, with cred's own token, whether its user may still do what q says: nil
// for yes, ErrDenied or ErrTokenRefused for no, and any other error for no answer. A
// recent answer to the same question about the same token, at the same API server, stands in
// for asking. It returns when ctx ends.
func (c *Checker) Ask(ctx context.Context, cluster kubeapi.Cluster, cred gate.Credential, q Question) error {
	return c.ask(ctx, cluster, cred, q, time.Time{})
}

// ask is Ask, where only an answer stands in that was asked for after since.
func (c *Checker) ask(ctx context.Context, cluster kubeapi.Cluster, cred gate.Credential, q Question, since time.Time) error {
	if cred.Token == "" {
		return errors.New("no token to ask with") // never as the anonymous user
	}
	return c.answers.get(ctx, key(cluster.Server, cred.Token, q), since, c.timeout, func(ctx context.Context) error {
		err := c.review(ctx, cluster.Server, cred.Token, q)
		if (errors.Is(err, ErrDenied) || apierrors.IsForbidden(err)) && cred.HasSignedOut(ctx) {
			// krm-foyer itself told the API server to refuse this token. What the user may read has
			// not changed, and signing in again gives it back.
			err = ErrTokenRefused
		}
		switch {
		case err == nil || IsNo(err):
		case apierrors.IsForbidden(err):
			// Two causes, which look the same from here. Neither is the review's "no", so the
			// answer ends as one to try again, and the API server refuses the retry itself.
			c.logger.Warn("the API server refused the user a selfsubjectaccessreview, so what they have open cannot be checked and ends: "+
				"either it refuses them everything, as kcp does in a workspace they may not enter, "+
				"or it withdrew what Kubernetes grants everyone signed in through system:basic-user",
				cluster.Log("user", cred.User)...)
		default:
			c.logger.Warn("could not check whether a user may still read what they have open", cluster.Log("user", cred.User, "cause", class(err))...)
		}
		return err
	})
}

// errNotEvaluated is the API server's authorizer failing: "not allowed" with an evaluation
// error, also when it says denied, as a webhook does that is set to deny when it fails.
// The API server would answer the request itself with a 500.
var errNotEvaluated = errors.New("the API server could not evaluate the review")

// review asks about each verb until one is allowed. A verb that could not be evaluated
// might have been: then nothing is known, unless another verb is allowed.
func (c *Checker) review(ctx context.Context, server url.URL, token string, q Question) error {
	// Built by hand, with nothing from the environment, for this user alone: no
	// kubeconfig, no in-cluster service account, no proxy.
	cfg := &rest.Config{Host: server.String(), BearerToken: token, Transport: c.transport, UserAgent: "krm-foyer recheck"}
	// It refuses every redirect: one could take the token elsewhere.
	httpClient, err := kube.HTTPClientFor(cfg)
	if err != nil {
		return err
	}
	client, err := authorizationclient.NewForConfigAndClient(cfg, httpClient)
	if err != nil {
		return err
	}
	no := ErrDenied
	for _, verb := range q.Verbs {
		attributes := q.Attributes
		attributes.Verb = verb
		got, err := client.SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{
			Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &attributes},
		}, metav1.CreateOptions{})
		if apierrors.IsUnauthorized(err) {
			return ErrTokenRefused
		}
		if err != nil {
			return err
		}
		if got.Status.Allowed && !got.Status.Denied {
			return nil
		}
		if got.Status.EvaluationError != "" {
			no = errNotEvaluated
		}
	}
	return no
}

// key is everything the answer to q depends on: the API server asked, the token, and the
// question. Every part is quoted, so that no two questions are written alike, and hashed,
// so that no token is kept.
func key(server url.URL, token string, q Question) string {
	a := q.Attributes
	var fields, labels string
	if a.FieldSelector != nil {
		fields = a.FieldSelector.RawSelector
	}
	if a.LabelSelector != nil {
		labels = a.LabelSelector.RawSelector
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%q %q %q", []string{server.String(), token}, q.Verbs, []string{
		a.Group, a.Version, a.Resource, a.Subresource, a.Namespace, a.Name, fields, labels,
	}))
	return string(sum[:])
}

// IsNo reports whether err is the API server saying no, rather than giving no answer.
func IsNo(err error) bool { return errors.Is(err, ErrDenied) || errors.Is(err, ErrTokenRefused) }

// class is upstream.Class, which also names an authorizer that failed.
func class(err error) string {
	if errors.Is(err, errNotEvaluated) {
		return "not_evaluated"
	}
	return upstream.Class(err)
}
