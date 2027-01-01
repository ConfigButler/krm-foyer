package proxy

import (
	"net/http"
	"strings"

	"github.com/ConfigButler/krm-foyer/internal/interruption"
	"github.com/ConfigButler/krm-foyer/internal/kubeapi"
)

// CheckPath takes the path of a request target exactly as it arrived, without the
// query, and returns the cluster it names and the path to send to that cluster's API
// server: the same bytes minus the path api is at. It refuses, with an
// *interruption.Interruption, a path that is not canonical, names no cluster that is
// served, is not one of the API routes, or names a subresource krm-foyer does not support.
//
// It works on the escaped form only and never decodes into a second form, so the
// path checked and the path forwarded cannot differ. See "Path hygiene" in
// docs/design.md and "Why routing by path is safe" in docs/ingress-decisions.md.
func CheckPath(api *kubeapi.API, raw string) (kubeapi.Cluster, string, *interruption.Interruption) {
	cluster, upstream, refused := api.Read(raw)
	if refused != nil {
		return kubeapi.Cluster{}, "", refused
	}
	segments := strings.Split(upstream[1:], "/")
	switch segments[0] {
	case "api", "apis":
		if what := unsupported(segments); what != "" {
			return kubeapi.Cluster{}, "", &interruption.Interruption{
				Status: http.StatusNotImplemented, Reason: "NotImplemented",
				Message: "the " + what + " subresource is not supported by krm-foyer",
			}
		}
		return cluster, upstream, nil
	case "version":
		if len(segments) == 1 {
			return cluster, upstream, nil
		}
	case "openapi":
		if len(segments) >= 2 {
			return cluster, upstream, nil
		}
	}
	return kubeapi.Cluster{}, "", api.NotARoute()
}

// Unsupported reports whether krm-foyer refuses a subresource, whatever RBAC allows.
func Unsupported(subresource string) bool {
	switch subresource {
	case "exec", "attach", "portforward", "proxy":
		return true
	}
	return false
}

// unsupported returns the name of a subresource krm-foyer refuses in a resource
// path (segments start at "api" or "apis"), or "". Exec, attach and port-forward
// need upgrade protocols; the proxy subresources reach arbitrary applications and
// are deferred (docs/design.md, API contract).
func unsupported(segments []string) string {
	// Skip /api/{version} or /apis/{group}/{version}.
	rest := segments[min(len(segments), 2):]
	if segments[0] == "apis" {
		rest = segments[min(len(segments), 3):]
	}
	if len(rest) > 0 && rest[0] == "watch" { // the deprecated /watch/ prefix
		rest = rest[1:]
	}
	if len(rest) > 0 && rest[0] == "proxy" { // the removed /api/v1/proxy/ form
		return "proxy"
	}
	if len(rest) >= 3 && rest[0] == "namespaces" {
		rest = rest[2:]
	}
	// rest is now resource, name, subresource, ...
	if len(rest) >= 3 {
		if Unsupported(rest[2]) {
			return rest[2]
		}
	}
	return ""
}
