package proxy

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"

	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/api/validate/content"
	"k8s.io/apimachinery/pkg/fields"

	"github.com/ConfigButler/krm-foyer/internal/gate"
	"github.com/ConfigButler/krm-foyer/internal/kubeapi"
	"github.com/ConfigButler/krm-foyer/internal/recheck"
)

// again is what the gate asks again about the answer to a request for path at cluster, as
// CheckPath returned them: nil when it holds nothing to ask about. It sets tokenRefused if the
// answer is that the API server does not take the token.
func (p *Proxy) again(cluster kubeapi.Cluster, method, path, query string, tokenRefused *atomic.Bool) *gate.Recheck {
	every := p.recheck.Interval()
	if every == 0 {
		return nil
	}
	q, ok := questionOf(method, path, query)
	if !ok {
		return nil
	}
	var open *recheck.Open // set before the first question
	return &gate.Recheck{
		Every: every,
		Opened: func(cred gate.Credential, askNow func()) func() {
			open = p.recheck.Opened(cluster, cred, recheck.OpenOptions{Wake: askNow})
			return open.Close
		},
		Ask: func(ctx context.Context, _ gate.Credential) gate.Cause {
			err := open.Ask(ctx, q)
			tokenRefused.Store(errors.Is(err, recheck.ErrTokenRefused))
			return cause(err)
		},
	}
}

// cause is why an answer must be cut short, given what the API server said about its
// user. Only a yes lets it go on.
func cause(err error) gate.Cause {
	switch {
	case err == nil:
		return ""
	case recheck.IsNo(err):
		return gate.CauseAccessEnded
	default:
		return gate.CauseAccessUnknown
	}
}

// questionOf is what a request's open answer is asked about: whether its user may still
// read what it holds. It returns false for a write, which has already happened, and for
// what is no resource: discovery, which holds no objects.
//
// path is CheckPath's, so canonical, and read as the API server reads it to authorize the
// request (RequestInfoFactory in k8s.io/apiserver): a question about less than the request
// was allowed would let its answer outlive lost access, and one about more would cut off
// those who may read it.
//
// It does not tell a watch from a list (docs/bounds.md, "Native watches"): either verb
// lets its user read what the answer holds.
func questionOf(method, checked, query string) (recheck.Question, bool) {
	if method != http.MethodGet && method != http.MethodHead {
		return recheck.Question{}, false
	}
	segments := strings.Split(strings.TrimPrefix(checked, "/"), "/")
	for i, s := range segments {
		// Decoded once, after the path was split, as the API server matches it. CheckPath
		// refused what does not decode, and an encoded "/".
		decoded, err := url.PathUnescape(s)
		if err != nil {
			return recheck.Question{}, false
		}
		segments[i] = decoded
	}
	var a authorizationv1.ResourceAttributes
	switch {
	case segments[0] == "api" && len(segments) >= 3:
		a.Version, segments = segments[1], segments[2:]
	case segments[0] == "apis" && len(segments) >= 4:
		a.Group, a.Version, segments = segments[1], segments[2], segments[3:]
	default:
		return recheck.Question{}, false
	}
	deprecatedWatch := segments[0] == "watch"
	if deprecatedWatch {
		if segments = segments[1:]; len(segments) == 0 {
			return recheck.Question{}, false
		}
	}
	if segments[0] == "namespaces" && len(segments) > 1 {
		a.Namespace = segments[1]
		// What follows a namespace's name is a resource in it, but for the namespace's own
		// two subresources.
		if len(segments) > 2 && segments[2] != "status" && segments[2] != "finalize" {
			segments = segments[2:]
		}
	}
	a.Resource = segments[0]
	if len(segments) > 1 {
		a.Name = segments[1]
	}
	if len(segments) > 2 {
		a.Subresource = segments[2]
	}
	if a.Name != "" && !deprecatedWatch {
		return recheck.Question{Verbs: []string{"get"}, Attributes: a}, true
	}
	if !deprecatedWatch {
		a.Name = selectors(&a, query)
	}
	return recheck.Question{Verbs: listOrWatch, Attributes: a}, true
}

var listOrWatch = []string{"list", "watch"}

// selectors sets a's selectors from query, and returns the one name the field selector
// requires, or "": a role that names one object allows a watch of it with such a selector.
// The API server is written in Go too, and reads the same bytes with the same parsers: the
// first value of each parameter counts, and a pair with a semicolon in it does not.
func selectors(a *authorizationv1.ResourceAttributes, query string) string {
	values, _ := url.ParseQuery(query)
	if raw := values.Get("labelSelector"); raw != "" {
		a.LabelSelector = &authorizationv1.LabelSelectorAttributes{RawSelector: raw}
	}
	raw := values.Get("fieldSelector")
	if raw == "" {
		return ""
	}
	a.FieldSelector = &authorizationv1.FieldSelectorAttributes{RawSelector: raw}
	selector, err := fields.ParseSelector(raw)
	if err != nil {
		return ""
	}
	name, ok := selector.RequiresExactMatch("metadata.name")
	if !ok || len(content.IsPathSegmentName(name)) > 0 {
		return ""
	}
	return name
}
