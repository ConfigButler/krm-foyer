package proxy

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ConfigButler/krm-foyer/internal/kubeapi"
	"github.com/ConfigButler/krm-foyer/internal/recheck"
)

// read is a question as one line: verbs group/version resource/subresource ns/name, and
// the selectors.
func read(q recheck.Question) string {
	a := q.Attributes
	s := strings.Join(q.Verbs, "|") + " " + a.Group + "/" + a.Version + " " + a.Resource + "/" + a.Subresource + " " + a.Namespace + "/" + a.Name
	if a.FieldSelector != nil {
		s += " fields:" + a.FieldSelector.RawSelector
	}
	if a.LabelSelector != nil {
		s += " labels:" + a.LabelSelector.RawSelector
	}
	return s
}

// An open answer is asked about as the API server read its request: the same resource,
// namespace, name and subresource (RequestInfoFactory in k8s.io/apiserver), and list or
// watch where the API server chose one of the two.
func TestQuestionOf(t *testing.T) {
	for target, want := range map[string]string{ //nolint:gosec // paths of Secrets, not credentials
		"/api/v1/namespaces/shop/pods":                          "list|watch /v1 pods/ shop/",
		"/api/v1/namespaces/shop/pods?watch=1":                  "list|watch /v1 pods/ shop/",
		"/api/v1/pods?watch=1":                                  "list|watch /v1 pods/ /",
		"/api/v1/nodes":                                         "list|watch /v1 nodes/ /",
		"/api/v1/namespaces":                                    "list|watch /v1 namespaces/ /",
		"/apis/apps/v1/namespaces/shop/deployments":             "list|watch apps/v1 deployments/ shop/",
		"/apis/apps/v1/namespaces/shop/deployments/web":         "get apps/v1 deployments/ shop/web",
		"/api/v1/namespaces/shop/pods/web-1":                    "get /v1 pods/ shop/web-1",
		"/api/v1/namespaces/shop/pods/web-1?watch=1":            "get /v1 pods/ shop/web-1", // the API server ignores watch here
		"/api/v1/namespaces/shop/pods/web-1/log?follow=true":    "get /v1 pods/log shop/web-1",
		"/api/v1/namespaces/shop/pods/web-1/log/x":              "get /v1 pods/log shop/web-1",
		"/apis/rbac.authorization.k8s.io/v1/clusterroles/a%2Bb": "get rbac.authorization.k8s.io/v1 clusterroles/ /a+b",
		// A namespace is an object of its own, and has two subresources; anything else after
		// its name is a resource in it.
		"/api/v1/namespaces/shop":          "get /v1 namespaces/ shop/shop",
		"/api/v1/namespaces/shop/status":   "get /v1 namespaces/status shop/shop",
		"/api/v1/namespaces/shop/finalize": "get /v1 namespaces/finalize shop/shop",
		"/api/v1/namespaces/shop/statuses": "list|watch /v1 statuses/ shop/",
		// One name required by a field selector is the name, as for the API server.
		"/api/v1/namespaces/shop/configmaps?watch=1&fieldSelector=metadata.name=menu":            "list|watch /v1 configmaps/ shop/menu fields:metadata.name=menu",
		"/api/v1/namespaces/shop/configmaps?%66ieldSelector=metadata.name%3Dmenu":                "list|watch /v1 configmaps/ shop/menu fields:metadata.name=menu",
		"/api/v1/namespaces/shop/configmaps?fieldSelector=metadata.name%3D%3Dmenu":               "list|watch /v1 configmaps/ shop/menu fields:metadata.name==menu",
		"/api/v1/namespaces/shop/configmaps?fieldSelector=metadata.name%3Dmenu,metadata.uid%3Du": "list|watch /v1 configmaps/ shop/menu fields:metadata.name=menu,metadata.uid=u",
		"/api/v1/namespaces/shop/configmaps?fieldSelector=metadata.name!%3Dmenu":                 "list|watch /v1 configmaps/ shop/ fields:metadata.name!=menu",
		"/api/v1/namespaces/shop/configmaps?fieldSelector=metadata.namespace%3Dmenu":             "list|watch /v1 configmaps/ shop/ fields:metadata.namespace=menu",
		"/api/v1/namespaces/shop/pods?labelSelector=app%3Dweb":                                   "list|watch /v1 pods/ shop/ labels:app=web",
		"/api/v1/namespaces/shop/pods/web-1?labelSelector=app%3Dweb":                             "get /v1 pods/ shop/web-1",
		// Only the first of a repeated selector counts, and a pair with a semicolon does not:
		// a second one must not make the question smaller than the answer.
		"/api/v1/namespaces/shop/secrets?watch=1&fieldSelector=type%3Da&fieldSelector=metadata.name%3Dmine": "list|watch /v1 secrets/ shop/ fields:type=a",
		"/api/v1/namespaces/shop/secrets?watch=1&fieldSelector=&fieldSelector=metadata.name%3Dmine":         "list|watch /v1 secrets/ shop/",
		"/api/v1/namespaces/shop/secrets?watch=1&fieldSelector=metadata.name%3Dmine;x":                      "list|watch /v1 secrets/ shop/",
		"/api/v1/namespaces/shop/secrets?watch=1&FieldSelector=metadata.name%3Dmine":                        "list|watch /v1 secrets/ shop/",
		"/api/v1/namespaces/shop/secrets?fieldSelector=metadata.name%3Da%2Fb":                               "list|watch /v1 secrets/ shop/ fields:metadata.name=a/b",
		"/api/v1/namespaces/shop/secrets?fieldSelector=((":                                                  "list|watch /v1 secrets/ shop/ fields:((",
		// The deprecated watch paths, for which the API server takes no selector.
		"/api/v1/watch/pods":                                                       "list|watch /v1 pods/ /",
		"/api/v1/watch/namespaces/shop/pods":                                       "list|watch /v1 pods/ shop/",
		"/api/v1/watch/namespaces/shop/pods/web-1":                                 "list|watch /v1 pods/ shop/web-1",
		"/apis/apps/v1/watch/namespaces/shop/deployments":                          "list|watch apps/v1 deployments/ shop/",
		"/api/v1/watch/namespaces/shop/secrets?fieldSelector=metadata.name%3Dmine": "list|watch /v1 secrets/ shop/",
	} {
		path, query, _ := strings.Cut(target, "?")
		_, checked, refused := CheckPath(one, kubeapi.DefaultPath+path)
		if refused != nil {
			t.Errorf("%s is refused, so it tests nothing: %v", target, refused.Message)
			continue
		}
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			q, ok := questionOf(method, checked, query)
			if got := read(q); !ok || got != want {
				t.Errorf("%s %s: asked %q (%v), want %q", method, target, got, ok, want)
			}
		}
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			if q, ok := questionOf(method, checked, query); ok {
				t.Errorf("%s %s: a write is asked about: %q", method, target, read(q))
			}
		}
	}
	for _, path := range []string{"/version", "/api", "/api/v1", "/apis", "/apis/apps", "/apis/apps/v1", "/openapi/v2", "/openapi/v3/apis/apps/v1", "/api/v1/watch"} {
		if q, ok := questionOf(http.MethodGet, path, "watch=1"); ok {
			t.Errorf("%s holds no objects, and is asked about: %q", path, read(q))
		}
	}
}
