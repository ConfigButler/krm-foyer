package stream

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ConfigButler/krm-stream/gateway"
	"github.com/ConfigButler/krm-stream/gateway/kube"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/flowcontrol"

	"github.com/ConfigButler/krm-foyer/internal/gate"
	"github.com/ConfigButler/krm-foyer/internal/metrics"
	"github.com/ConfigButler/krm-foyer/internal/recheck"
	upstreamerr "github.com/ConfigButler/krm-foyer/internal/upstream"
)

// Shared watches (docs/design.md, "Shared watches"): for the resources configured
// for it, every stream of one scope reads from one watch at the API server, opened
// once with an identity of krm-foyer's own. That identity sees more than most
// users, so the API server is asked, with a SubjectAccessReview, whether each user
// may list and watch the scope before the stream is served, and again while it is
// open. RBAC stays the boundary; sharing only changes who holds the watch.

// SharedConfig turns shared watches on.
type SharedConfig struct {
	// TokenFile holds the token of the shared-watch identity: a service account
	// that may list and watch the shared resources and create SubjectAccessReviews,
	// and nothing else. It is read again as it changes, so a projected token rotates.
	TokenFile string
	// Resources are the resources whose streams share watches. Any other resource
	// is streamed with the user's own token, as without sharing.
	Resources []gateway.GroupResource
	// NamespacedResources are shared in the namespaces named for them alone, for an
	// identity granted them there and nowhere else. A stream of one in any other
	// namespace, or in every namespace, is the user's own, as without sharing.
	NamespacedResources []NamespacedResource
	// QPS is how many requests a second the shared-watch identity's client sends:
	// every review and every shared watch, for every user. Bursts are twice as many.
	// Zero means DefaultSharedQPS.
	QPS float32
}

const (
	// subjectTimeout bounds the SelfSubjectReview that finds who a user is.
	subjectTimeout = 10 * time.Second
	// DefaultSharedQPS is the QPS when none is configured. The shared-watch
	// identity's client sends every SubjectAccessReview and opens every shared watch,
	// for every user: client-go's default of 5 a second would queue them. The API
	// server's own priority and fairness applies on top.
	DefaultSharedQPS = 100
)

// ParseResources reads resources as kubectl writes them, comma-separated:
// notes.hello.krm-foyer.example for a group's, configmaps for the core group's.
func ParseResources(list string) ([]gateway.GroupResource, error) {
	var out []gateway.GroupResource
	seen := map[gateway.GroupResource]bool{}
	for _, item := range strings.Split(list, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		resource, group, _ := strings.Cut(item, ".")
		if resource == "" || strings.ContainsAny(item, "/ ") || strings.ToLower(item) != item {
			return nil, fmt.Errorf("%q is not a resource as kubectl writes one, such as notes.hello.krm-foyer.example or configmaps", item)
		}
		gr := sharedResource(group, resource)
		if !seen[gr] {
			seen[gr] = true
			out = append(out, gr)
		}
	}
	return out, nil
}

// sharedResource is how a shared resource is admitted: in one namespace, or in every
// namespace for a user RBAC allows that, as for a cluster-scoped resource.
func sharedResource(group, resource string) gateway.GroupResource {
	return gateway.GroupResource{Group: group, Resource: resource, Scope: gateway.ResourceScopeNamespaced, AllowAllNamespaces: true}
}

// NamespacedResource is a resource shared in some namespaces only: RoleBindings in
// the one namespace an application's grants live in, say, where a ClusterRole
// would let the shared identity read every RoleBinding in the cluster.
type NamespacedResource struct {
	gateway.GroupResource
	Namespaces []string
}

// ParseNamespacedResources reads namespace/resource pairs, comma-separated, the
// resource as kubectl writes it: voter/rolebindings.rbac.authorization.k8s.io. The
// namespaces of one resource are gathered, so it is listed once.
func ParseNamespacedResources(list string) ([]NamespacedResource, error) {
	var out []NamespacedResource
	at := map[gateway.GroupResource]int{}
	for _, item := range strings.Split(list, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		namespace, name, ok := strings.Cut(item, "/")
		if !ok || len(validation.IsDNS1123Label(namespace)) > 0 {
			return nil, fmt.Errorf("%q is not a namespace and a resource, such as voter/rolebindings.rbac.authorization.k8s.io", item)
		}
		parsed, err := ParseResources(name)
		if err != nil {
			return nil, err
		}
		if len(parsed) != 1 {
			return nil, fmt.Errorf("%q names no resource", item)
		}
		// Never in every namespace: the identity is granted these namespaces alone.
		gr := parsed[0]
		gr.AllowAllNamespaces = false
		i, seen := at[gr]
		if !seen {
			i = len(out)
			at[gr] = i
			out = append(out, NamespacedResource{GroupResource: gr})
		}
		if !slices.Contains(out[i].Namespaces, namespace) {
			out[i].Namespaces = append(out[i].Namespaces, namespace)
		}
	}
	return out, nil
}

// shared is what shared streams need, made once for the life of the process.
type shared struct {
	backend   *gateway.SharedBackend
	resources []gateway.GroupResource
	// confined holds the namespaces a namespaced resource is shared in; a resource
	// without an entry is shared in every namespace.
	confined  map[gateway.GroupResource][]string
	authorize *kube.CachedAuthorizer
	// called is how many checks there may be because of calls.
	called flowcontrol.RateLimiter

	forgetting sync.Mutex
	forgot     time.Time // when authorize last forgot everything
}

func newShared(cfg SharedConfig, s *Streams) (*shared, error) {
	if cfg.TokenFile == "" || len(cfg.Resources)+len(cfg.NamespacedResources) == 0 {
		return nil, errors.New("shared watches need a token file and at least one resource")
	}
	resources := slices.Clone(cfg.Resources)
	confined := map[gateway.GroupResource][]string{}
	for _, nr := range cfg.NamespacedResources {
		// Shared everywhere and in some namespaces is a contradiction, and the wider
		// reading would serve namespaces the identity was never meant to cover.
		if slices.ContainsFunc(cfg.Resources, func(gr gateway.GroupResource) bool {
			return gr.Group == nr.Group && gr.Resource == nr.Resource
		}) {
			return nil, fmt.Errorf("%s is shared in every namespace and in some: name it once", nr.Resource)
		}
		if len(nr.Namespaces) == 0 {
			return nil, fmt.Errorf("%s is shared in no namespace", nr.Resource)
		}
		// Never in every namespace, whatever the caller built: the identity is granted
		// these namespaces alone.
		gr := nr.GroupResource
		gr.AllowAllNamespaces = false
		resources = append(resources, gr)
		confined[gr] = slices.Clone(nr.Namespaces)
	}
	// The shared identity sees more than its readers may, so what they may read must be
	// asked again: without rechecks a shared stream would outlive its user's access.
	if s.recheck.Interval() == 0 {
		return nil, errors.New("shared watches need a recheck interval")
	}
	qps := cfg.QPS
	if qps == 0 {
		qps = DefaultSharedQPS
	}
	if qps < 0 {
		return nil, fmt.Errorf("the shared-watch request rate must be positive, got %v", qps)
	}
	// Checked now, so a missing or empty token stops krm-foyer at startup rather than
	// refusing every shared stream later. client-go reads the file again as it changes.
	if token, err := os.ReadFile(cfg.TokenFile); err != nil {
		return nil, fmt.Errorf("the shared-watch token: %w", err)
	} else if strings.TrimSpace(string(token)) == "" {
		return nil, fmt.Errorf("the shared-watch token file %s is empty", cfg.TokenFile)
	}
	// Built by hand like a user's, with nothing from the environment: the token is
	// read from the file it was given, never the pod's own service account, and goes
	// to the configured API server alone, refusing redirects.
	// A shared watch is one identity's, at one API server, and two clusters with the same
	// namespace would share it.
	only, ok := s.api.Named("")
	if !ok {
		return nil, errors.New("shared watches need one API server, not several clusters")
	}
	rc := &rest.Config{
		Host:            only.Server.String(),
		BearerTokenFile: cfg.TokenFile,
		Transport:       s.transport,
		UserAgent:       "krm-foyer shared watches",
		// Limit at the transport below: client-go deliberately skips its own
		// limiter for watches. Disable its per-client limiters to avoid charging
		// reviews and fallback lists twice.
		QPS: -1,
	}
	httpClient, err := kube.HTTPClientFor(rc)
	if err != nil {
		return nil, err
	}
	httpClient.Transport = sharedTransport{
		next: httpClient.Transport,
		rate: flowcontrol.NewTokenBucketRateLimiter(qps, max(1, int(2*qps))),
	}
	data, err := dynamic.NewForConfigAndClient(rc, httpClient)
	if err != nil {
		return nil, err
	}
	clientset, err := kubernetes.NewForConfigAndClient(rc, httpClient)
	if err != nil {
		return nil, err
	}
	m := s.gate.Metrics()
	observe := observer{m, metrics.IdentityShared}
	sh := &shared{
		// The backend inside is observed, not the shared one: what is counted is the watches
		// at the API server. krm-stream sends the browser a terminal INTERNAL when this
		// identity itself is refused, without the text, which would name it.
		backend: gateway.NewSharedBackend(gateway.ObserveBackend(kube.NewBackend(data), observe),
			gateway.SharedOptions{Observer: observe}),
		resources: resources,
		confined:  confined,
		// A user's streams of one scope (a page opened in several tabs) and their rechecks
		// would each send two SubjectAccessReviews. A decision is reused for the question it
		// answered: the whole subject, and the scope but for its label selector.
		authorize: kube.NewCachedAuthorizer(clientset, subjectOf, kube.CachedAuthorizerOptions{
			TTL:        s.recheck.DecisionTTL(),
			OnDecision: func(d kube.Decision) { countDecision(m, d) },
		}),
		called: flowcontrol.NewTokenBucketRateLimiter(qps/4, max(1, int(qps/2))),
	}
	s.recheck.AlsoForget(sh.forget)
	return sh, nil
}

// sharedTransport charges every request by the shared identity to one budget:
// access reviews, watch openings, fallback lists and retries. Waiting ends with
// the request, so a queued watch can still be abandoned and a review times out.
type sharedTransport struct {
	next http.RoundTripper
	rate flowcontrol.RateLimiter
}

func (t sharedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := t.rate.Wait(r.Context()); err != nil {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, err
	}
	return t.next.RoundTrip(r)
}

// forget has no answer stand in any more that was asked for at since or before.
func (sh *shared) forget(since time.Time) {
	sh.forgetting.Lock()
	defer sh.forgetting.Unlock()
	if !sh.forgot.After(since) {
		sh.forgot = time.Now()
		sh.authorize.Invalidate()
	}
}

// calls is how a shared stream is checked because of a call (docs/live-access.md). Each check is
// two requests of the one identity that asks about everybody, and a question that has to wait too
// long for its turn ends the stream it is about. So these checks take half of the turns at most.
func (sh *shared) calls(rechecks *gateway.Rechecks) recheck.OpenOptions {
	return recheck.OpenOptions{
		Wake: func(since time.Time) {
			sh.forget(since)
			rechecks.Request(nil)
		},
		May: sh.called.TryAccept,
	}
}

// resultOf is what a check of a shared stream's user came to, for the metrics.
func resultOf(err error) string {
	var se *gateway.StreamError
	switch {
	case err == nil:
		return metrics.ResultAllowed
	case errors.As(err, &se) && (se.Code == gateway.CodeForbidden || se.Code == gateway.CodeUnauthenticated):
		return metrics.ResultDenied
	default:
		return metrics.ResultError
	}
}

// serves reports whether streams of scope share a watch. A namespaced resource's do
// in its namespaces alone; elsewhere, and in every namespace at once, the stream is
// the user's own, since the shared identity may not watch it there.
func (sh *shared) serves(scope gateway.Scope) bool {
	if sh == nil {
		return false
	}
	return slices.ContainsFunc(sh.resources, func(gr gateway.GroupResource) bool {
		if gr.Group != scope.Group || gr.Resource != scope.Resource {
			return false
		}
		namespaces, isConfined := sh.confined[gr]
		return !isConfined || slices.Contains(namespaces, scope.Namespace)
	})
}

// subscriber is a shared stream's caller: the session's credential, which the
// stream needs for nothing but finding who the user is, and that answer.
type subscriber struct {
	subject kube.Subject
}

func subjectOf(p gateway.Principal) (kube.Subject, error) {
	sub, ok := p.(subscriber)
	if !ok {
		return kube.Subject{}, errors.New("not a shared stream's caller")
	}
	return sub.subject, nil
}

// unknownSubject is the answer when the API server took the user's token but could
// not say who it belongs to. Not UNAUTHENTICATED: signing in again would not help,
// and a page that signs in again on it would loop. Terminal, since retrying would
// not help either; the error itself is not passed on.
func unknownSubject(err error) error {
	return &gateway.StreamError{Code: gateway.CodeInternal, Message: "the API server could not say who you are",
		Terminal: true, Cause: err}
}

// principal finds who the user behind cred is to Kubernetes, with a
// SelfSubjectReview sent with the user's own token: the username, groups, UID and
// extras the API server makes of it, which the SubjectAccessReviews then ask about.
// Nothing the browser says, and no claim krm-foyer reads from the token, decides it.
func (u *upstream) principal(ctx context.Context, cred gate.Credential) (gateway.Principal, error) {
	m := u.streams.gate.Metrics()
	if cred.Token == "" {
		return nil, gateway.Unauthenticated("not signed in")
	}
	info, err := u.selfSubjectReview(ctx, cred)
	switch {
	case err == nil && info.Username != "":
	case err == nil:
		m.SubjectReview(metrics.SubjectError)
		u.streams.logger.Warn("the API server named no user for a shared stream's caller")
		return nil, unknownSubject(errors.New("no username"))
	case apierrors.IsUnauthorized(err):
		m.SubjectReview(metrics.SubjectRefused)
		return nil, gateway.Unauthenticated("the API server does not accept this session's token")
	case apierrors.IsForbidden(err) && cred.HasSignedOut(ctx):
		m.SubjectReview(metrics.SubjectRefused)
		return nil, gateway.Unauthenticated("you have signed out")
	default:
		m.SubjectReview(metrics.SubjectError)
		u.streams.logger.Warn("could not find who a shared stream's caller is", "cause", upstreamerr.Class(err))
		if retryable(err) {
			delay, _ := apierrors.SuggestsClientDelay(err)
			return nil, gateway.UpstreamUnavailable("the API server could not say who you are; retry later",
				time.Duration(delay)*time.Second)
		}
		return nil, unknownSubject(err)
	}
	m.SubjectReview(metrics.SubjectResolved)
	sub := subscriber{subject: kube.Subject{User: info.Username, UID: info.UID, Groups: slices.Clone(info.Groups)}}
	if len(info.Extra) > 0 {
		sub.subject.Extra = make(map[string]authorizationv1.ExtraValue, len(info.Extra))
		for k, v := range info.Extra {
			sub.subject.Extra[k] = slices.Clone(authorizationv1.ExtraValue(v))
		}
	}
	return sub, nil
}

// selfSubjectReview asks the API server, with the user's own token and nothing else,
// who that token belongs to. It is the one place krm-foyer asks: for a shared
// stream's reviews, for /auth/whoami, and for whom a call is about. The call is bounded by subjectTimeout, and
// a redirect is refused, not followed.
func (u *upstream) selfSubjectReview(ctx context.Context, cred gate.Credential) (authenticationv1.UserInfo, error) {
	cfg := u.userConfig(cred)
	httpClient, err := kube.HTTPClientFor(cfg)
	if err != nil {
		return authenticationv1.UserInfo{}, err
	}
	client, err := kubernetes.NewForConfigAndClient(cfg, httpClient)
	if err != nil {
		return authenticationv1.UserInfo{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, subjectTimeout)
	defer cancel()
	review, err := client.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil {
		return authenticationv1.UserInfo{}, err
	}
	return review.Status.UserInfo, nil
}

// retryable reports whether err may pass: the API server busy, failing or out of
// reach.
func retryable(err error) bool {
	if apierrors.IsTooManyRequests(err) || apierrors.IsServiceUnavailable(err) || apierrors.IsInternalError(err) ||
		apierrors.IsServerTimeout(err) || apierrors.IsTimeout(err) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var api apierrors.APIStatus
	if errors.As(err, &api) {
		return api.Status().Code >= http.StatusInternalServerError
	}
	return !errors.Is(err, kube.ErrRedirectRefused) // no answer at all: the connection failed
}

// countDecision counts a decision about a shared stream's user. A review that failed is
// counted once, not again for every check that waited for it.
func countDecision(m *metrics.Metrics, d kube.Decision) {
	source, result := metrics.SourceAPIServer, metrics.ResultError
	switch d.Outcome {
	case kube.DecisionAllowed:
		result = metrics.ResultAllowed
	case kube.DecisionDenied:
		result = metrics.ResultDenied
	case kube.DecisionFailed:
		if d.Reused {
			return
		}
	}
	if d.Reused {
		source = metrics.SourceCache
	}
	m.AccessCheck(metrics.IdentityShared, source, result, d.Took.Seconds())
}
