// Package access serves /_foyer/access: what the signed-in user may do, for a person with
// nothing but a browser. Both answers on it are the API server's own, to reviews sent with
// the user's own token: the rules of a namespace from a SelfSubjectRulesReview, and
// "can I?" from a SelfSubjectAccessReview. krm-foyer adds nothing to them and decides
// nothing by them. Code asks Kubernetes the same reviews through the API path; there is no
// second JSON form of them here. See docs/design.md, "What may I do".
package access

import (
	"cmp"
	"context"
	"crypto/x509"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ConfigButler/krm-stream/gateway/kube"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/validate/content"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	authorizationclient "k8s.io/client-go/kubernetes/typed/authorization/v1"
	"k8s.io/client-go/rest"

	"github.com/ConfigButler/krm-foyer/internal/gate"
	"github.com/ConfigButler/krm-foyer/internal/interruption"
	"github.com/ConfigButler/krm-foyer/internal/kubeapi"
	"github.com/ConfigButler/krm-foyer/internal/pages"
	"github.com/ConfigButler/krm-foyer/internal/proxy"
	"github.com/ConfigButler/krm-foyer/internal/upstream"
)

// timeout bounds the reviews of one page.
const timeout = 10 * time.Second

// Config is what the page needs to ask the API server, or one of several.
type Config struct {
	API *kubeapi.API
	// RootCAs verifies the API server's certificate. Nil means the system roots.
	RootCAs *x509.CertPool
	// Gate finds the user and holds the page to a session's bounds.
	Gate *gate.Gate
}

// New returns the handler of GET /_foyer/access.
func New(cfg Config) (http.Handler, error) {
	if cfg.API == nil {
		return nil, errors.New("no API server")
	}
	if cfg.Gate == nil {
		return nil, errors.New("no gate")
	}
	return &handler{api: cfg.API, gate: cfg.Gate, transport: upstream.Transport(cfg.RootCAs)}, nil
}

type handler struct {
	api       *kubeapi.API
	gate      *gate.Gate
	transport http.RoundTripper
}

// view is what the page shows.
type view struct {
	User    string
	Several bool
	// Form is what was asked, to fill the forms with again.
	Form form
	// Problem is why nothing was asked, or what Kubernetes said when it refused to answer.
	Problem string
	Refused bool
	Rules   *rules
	Answer  *answer
	// NoRules is why there are no Rules beside an Answer that came.
	NoRules string
}

type form struct{ Cluster, Namespace, Verb, Resource, Name string }

// rules is a SelfSubjectRulesReview's answer.
type rules struct {
	Rows       []row
	Incomplete bool
	Why        string
}

// row is what the user may do with one resource, or with the named objects of it.
type row struct {
	Resource     string
	Verbs, Names []string
}

// answer is a SelfSubjectAccessReview's answer.
type answer struct {
	Said, Question, Reason string
	// Unserved is that krm-foyer has no such route, whatever Kubernetes says.
	Unserved bool
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a := h.gate.Admit(w, r)
	if a == nil {
		return
	}
	defer a.Close()
	v := view{User: a.User, Several: h.api.Several()}

	cluster, question, refused := h.read(r.URL.RawQuery, &v.Form)
	if refused != nil {
		a.Refused(gate.ByFoyer, "status", refused.Status, "reason", refused.Reason, "message", refused.Message)
		v.Problem = refused.Message
		pages.Render(w, refused.Status, "access.html", v)
		return
	}

	ctx, cancel := context.WithTimeout(a.Request.Context(), timeout)
	defer cancel()
	err := h.ask(ctx, cluster, a.Token, r.UserAgent(), question, &v)
	if err == nil {
		pages.Render(w, http.StatusOK, "access.html", v)
		return
	}
	st, refusal := refusalOf(err)
	if refusal {
		// Its text is for the user alone. The log has the status, which is not text.
		a.Refused(gate.ByKubernetes, cluster.Log("status", st.Code, "reason", http.StatusText(int(st.Code)))...)
	} else {
		h.gate.Logger().Warn("could not find what a user may do", cluster.Log("cause", upstream.Class(err))...)
	}
	switch {
	case v.Answer != nil && refusal:
		// The question was answered, and only the list beside it is missing.
		v.NoRules = st.Message
		pages.Render(w, http.StatusOK, "access.html", v)
	case v.Answer != nil:
		v.NoRules = "the API server could not say; try again later"
		pages.Render(w, http.StatusOK, "access.html", v)
	case refusal:
		// The API server's own refusal, with its status and in its words.
		v.Refused, v.Problem = true, st.Message
		pages.Render(w, int(st.Code), "access.html", v)
	default:
		a.Interrupt(w, &interruption.Interruption{
			Status: http.StatusServiceUnavailable, Reason: "ServiceUnavailable",
			Message: "the API server could not say what you may do; try again later",
		})
	}
}

// refusalOf is the Status with which the API server refused to answer, if err is one.
func refusalOf(err error) (metav1.Status, bool) {
	var api apierrors.APIStatus
	if !errors.As(err, &api) || api.Status().Code < 400 || api.Status().Code >= 500 {
		return metav1.Status{}, false
	}
	return api.Status(), true
}

// ask fills v with the API server's answers: the question's when there is one, and then the
// rules when a namespace was named. They are two grants, and the first needs no second: an
// error with v.Answer filled in is about the rules alone.
func (h *handler) ask(ctx context.Context, cluster kubeapi.Cluster, token, userAgent string, question *authorizationv1.ResourceAttributes, v *view) error {
	if v.Form.Namespace == "" && question == nil {
		return nil
	}
	cfg := &rest.Config{Host: cluster.Server.String(), BearerToken: token, Transport: h.transport, UserAgent: userAgent}
	httpClient, err := kube.HTTPClientFor(cfg) // refuses every redirect: one could take the token elsewhere
	if err != nil {
		return err
	}
	client, err := authorizationclient.NewForConfigAndClient(cfg, httpClient)
	if err != nil {
		return err
	}
	if question != nil {
		if v.Answer, err = canI(ctx, client, cluster, question); err != nil {
			return err
		}
	}
	if v.Form.Namespace != "" {
		got, err := client.SelfSubjectRulesReviews().Create(ctx, &authorizationv1.SelfSubjectRulesReview{
			Spec: authorizationv1.SelfSubjectRulesReviewSpec{Namespace: v.Form.Namespace},
		}, metav1.CreateOptions{})
		if err != nil {
			return err
		}
		v.Rules = &rules{
			Rows: rows(got.Status.ResourceRules),
			// RBAC says with the error alone that it could not read some of the rules.
			Incomplete: got.Status.Incomplete || got.Status.EvaluationError != "",
			Why:        got.Status.EvaluationError,
		}
	}
	return nil
}

// canI asks question.
func canI(ctx context.Context, client authorizationclient.AuthorizationV1Interface, cluster kubeapi.Cluster, question *authorizationv1.ResourceAttributes) (*answer, error) {
	got, err := client.SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{
		Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: question},
	}, metav1.CreateOptions{})
	if err != nil {
		return nil, err
	}
	said := &answer{Question: inWords(question, cluster), Reason: got.Status.Reason, Unserved: proxy.Unsupported(question.Subresource)}
	switch {
	case got.Status.Allowed && !got.Status.Denied:
		said.Said = "Yes."
	case got.Status.EvaluationError != "":
		// An authorizer failed, and may be set to deny when it does. The API server would
		// answer the request itself with a 500.
		said.Said, said.Reason = "Kubernetes could not tell.", got.Status.EvaluationError
	default:
		said.Said = "No."
	}
	return said, nil
}

// rows writes rules one resource a line, as kubectl auth can-i --list does: the verbs of
// all the rules about a resource together, apart from those about named objects of it.
func rows(from []authorizationv1.ResourceRule) []row {
	verbs := map[string]*row{}
	for _, rule := range from {
		names := slices.Compact(slices.Sorted(slices.Values(rule.ResourceNames)))
		for _, group := range rule.APIGroups {
			for _, resource := range rule.Resources {
				name := written(group, resource)
				key := strings.Join(append([]string{name}, names...), "\x00")
				if verbs[key] == nil {
					verbs[key] = &row{Resource: name, Names: names}
				}
				verbs[key].Verbs = append(verbs[key].Verbs, rule.Verbs...)
			}
		}
	}
	out := make([]row, 0, len(verbs))
	for _, r := range verbs {
		slices.Sort(r.Verbs)
		r.Verbs = slices.Compact(r.Verbs)
		out = append(out, *r)
	}
	slices.SortFunc(out, func(a, b row) int {
		return cmp.Or(strings.Compare(a.Resource, b.Resource), slices.Compare(a.Names, b.Names))
	})
	return out
}

// written is a resource as the form takes it: notes.hello.krm-foyer.example, and
// deployments.apps/scale for a subresource.
func written(group, resource string) string {
	resource, sub, has := strings.Cut(resource, "/")
	if group != "" {
		resource += "." + group
	}
	if has {
		resource += "/" + sub
	}
	return resource
}

// inWords is the question as it was asked. A resource without its group is another
// resource, so the group is always named, and so is the cluster when there are several.
func inWords(q *authorizationv1.ResourceAttributes, cluster kubeapi.Cluster) string {
	s := q.Verb + " " + q.Resource
	if q.Subresource != "" {
		s += "/" + q.Subresource
	}
	if q.Group == "" {
		s += " in the core API group"
	} else {
		s += " in the API group " + q.Group
	}
	if q.Name != "" {
		s += ", named " + q.Name
	}
	if q.Namespace == "" {
		s += ", in the whole cluster"
	} else {
		s += ", in the namespace " + q.Namespace
	}
	if cluster.Name != "" {
		s += ", on the cluster " + cluster.Name
	}
	return s
}

// read takes the query apart: the cluster to ask, and the "can I?" question, or nil without
// one. It fills in f as far as it can, also when it refuses. A value given twice is refused:
// either of the two would answer a question nobody knows was asked.
func (h *handler) read(raw string, f *form) (kubeapi.Cluster, *authorizationv1.ResourceAttributes, *interruption.Interruption) {
	q, err := url.ParseQuery(raw)
	*f = form{Cluster: q.Get("cluster"), Namespace: q.Get("namespace"), Verb: q.Get("verb"), Resource: q.Get("resource"), Name: q.Get("name")}
	if err != nil {
		return kubeapi.Cluster{}, nil, notAQuestion("the address does not parse")
	}
	for _, field := range []string{"namespace", "verb", "resource", "name"} {
		if len(q[field]) > 1 {
			return kubeapi.Cluster{}, nil, notAQuestion("the address gives " + field + " more than once")
		}
	}
	asksCanI := f.Verb != "" || f.Resource != "" || f.Name != ""

	var cluster kubeapi.Cluster
	if q.Has("cluster") || f.Namespace != "" || asksCanI {
		var refused *interruption.Interruption
		if cluster, refused = h.api.FromQuery(q); refused != nil {
			return kubeapi.Cluster{}, nil, refused
		}
	}
	if f.Namespace != "" && len(validation.IsDNS1123Label(f.Namespace)) > 0 {
		return cluster, nil, notAQuestion("that is not the name of a namespace")
	}
	if !asksCanI {
		return cluster, nil, nil
	}
	if !verb.MatchString(f.Verb) {
		return cluster, nil, notAQuestion("give a verb, such as get, list, watch, create, update, patch or delete")
	}
	group, resource, sub, ok := readResource(f.Resource)
	if !ok {
		return cluster, nil, notAQuestion("give a resource, such as configmaps, deployments.apps or pods/log")
	}
	// Not every name is a DNS name: RBAC's are any path segment, of any length.
	if len(content.IsPathSegmentName(f.Name)) > 0 {
		return cluster, nil, notAQuestion("that is not the name of an object")
	}
	return cluster, &authorizationv1.ResourceAttributes{
		Verb: f.Verb, Group: group, Resource: resource, Subresource: sub, Namespace: f.Namespace, Name: f.Name,
	}, nil
}

var verb = regexp.MustCompile(`^([a-z]+|\*)$`)

// readResource reads resource[.group][/subresource], as written writes it.
func readResource(s string) (group, resource, sub string, ok bool) {
	of, sub, hasSub := strings.Cut(s, "/")
	resource, group, hasGroup := strings.Cut(of, ".")
	label := func(s string) bool { return len(validation.IsDNS1123Label(s)) == 0 }
	ok = (resource == "*" || label(resource)) &&
		(!hasGroup || group == "*" || len(validation.IsDNS1123Subdomain(group)) == 0) &&
		(!hasSub || sub == "*" || label(sub))
	return group, resource, sub, ok
}

func notAQuestion(message string) *interruption.Interruption {
	return &interruption.Interruption{Status: http.StatusBadRequest, Reason: "BadRequest", Message: message}
}
