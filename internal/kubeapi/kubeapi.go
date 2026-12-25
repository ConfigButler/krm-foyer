// Package kubeapi is where the Kubernetes API is: the path browsers use for it on
// krm-foyer's origin, and the API server that path leads to. With several clusters behind
// one host, the path names one of them, and so does a stream's target or whoami's cluster.
//
// A name is part of an address and gives no permission: the API server it leads to decides
// what the user may do there. What this package makes sure of is that a name fills one
// segment of the configured URL and can lead nowhere else. See docs/clusters.md.
package kubeapi

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/ConfigButler/krm-foyer/internal/interruption"
	"github.com/ConfigButler/krm-foyer/internal/upstream"
)

const (
	// DefaultPath is where the API is on the origin when none is configured.
	DefaultPath = "/k8s"
	// DefaultClustersPath is DefaultPath with several clusters.
	DefaultClustersPath = "/k8s/clusters/" + placeholder

	placeholder = "{cluster}"
	// maxName is the longest cluster name, as krm-stream has it for a target.
	maxName = 253
)

// reserved are the first segments of krm-foyer's other routes.
var reserved = map[string]bool{"auth": true, "stream": true, "_foyer": true, "healthz": true, "readyz": true}

// Config is where the API is.
type Config struct {
	// Path is where browsers find it on the origin, with {cluster} as one of its segments
	// when Server has it. Empty means DefaultPath, or DefaultClustersPath.
	Path string
	// Server is the API server's URL: https, and the path it is at, if any, which goes
	// before the path of every request (see upstream.ServerURL). {cluster} may stand for
	// one segment of that path.
	Server string
	// NamePattern is a regular expression (RE2) a cluster's whole name must match. Empty
	// allows every valid name.
	NamePattern string
}

// API reads the path of the Kubernetes API. Create it with New.
type API struct {
	path string
	// before and after are the parts of path around {cluster}; with one cluster, before is
	// all of it.
	before, after string
	several       bool
	names         *regexp.Regexp
	// server is the API server's URL. With several clusters its path is empty, and a
	// cluster's is serverBefore, its name and serverAfter.
	server                    url.URL
	serverBefore, serverAfter string
}

// Cluster is one API server.
type Cluster struct {
	// Name is what the browser called it, or "" when there is only one.
	Name string
	// Server is its URL, as upstream.ServerURL returns it.
	Server url.URL
}

// Log is attrs for a log line about c, with its name when it has one.
func (c Cluster) Log(attrs ...any) []any {
	if c.Name == "" {
		return attrs
	}
	return append(attrs, "cluster", c.Name)
}

// New checks cfg.
func New(cfg Config) (*API, error) {
	a := &API{path: cfg.Path}
	if err := a.setServer(cfg.Server); err != nil {
		return nil, err
	}
	if a.path == "" {
		a.path = DefaultPath
		if a.several {
			a.path = DefaultClustersPath
		}
	}
	if err := a.setPath(); err != nil {
		return nil, err
	}
	if cfg.NamePattern == "" {
		return a, nil
	}
	if !a.several {
		return nil, errors.New("a cluster name pattern needs " + placeholder + " in the API server's URL")
	}
	// On its own first: "a)|(b" is no pattern, though it is one inside a group.
	if _, err := regexp.Compile(cfg.NamePattern); err != nil {
		return nil, fmt.Errorf("the cluster name pattern: %w", err)
	}
	names, err := regexp.Compile(`\A(?:` + cfg.NamePattern + `)\z`)
	if err != nil {
		return nil, fmt.Errorf("the cluster name pattern: %w", err)
	}
	a.names = names
	return a, nil
}

func (a *API) setServer(server string) error {
	sample := server
	if strings.Contains(server, placeholder) {
		before, after, _ := strings.Cut(server, placeholder)
		_, rest, _ := strings.Cut(before, "://")
		if strings.Contains(after, placeholder) || !strings.Contains(rest, "/") ||
			!strings.HasSuffix(before, "/") || after != "" && after[0] != '/' {
			return errors.New("the API server's URL may have " + placeholder + " once, as one whole segment of its path")
		}
		a.several = true
		sample = before + "x" + after // any name: all of them need no encoding
		a.serverAfter = after
	}
	u, err := url.Parse(sample)
	if err != nil {
		return fmt.Errorf("the API server's URL: %w", err)
	}
	if a.server, err = upstream.ServerURL(u); err != nil {
		return err
	}
	if a.several {
		a.serverBefore = strings.TrimSuffix(a.server.Path, "x"+a.serverAfter)
		a.server.Path = ""
	}
	return nil
}

func (a *API) setPath() error {
	if a.path[0] != '/' {
		return fmt.Errorf("the API path must start with a slash, got %q", a.path)
	}
	named := -1
	for i, s := range strings.Split(a.path[1:], "/") {
		if s == placeholder {
			if named >= 0 || i == 0 {
				return fmt.Errorf("the API path may have %s once, and not as its first segment, got %q", placeholder, a.path)
			}
			named = i
			continue
		}
		if why := NonCanonical(s); why != "" || strings.Contains(s, "%") {
			if why == "" {
				why = "percent-encoding"
			}
			return fmt.Errorf("the API path %q has a segment that is not plain: %s", a.path, why)
		}
		if i == 0 && reserved[s] {
			return fmt.Errorf("the API path %q starts with /%s, which krm-foyer uses itself", a.path, s)
		}
	}
	if (named >= 0) != a.several {
		return errors.New(placeholder + " goes in both the API path and the API server's URL, or in neither")
	}
	a.before, a.after, _ = strings.Cut(a.path, "/"+placeholder)
	return nil
}

// Path is the API's path on the origin, with {cluster} in it when there are several.
func (a *API) Path() string { return a.path }

// Several reports whether a browser must name a cluster.
func (a *API) Several() bool { return a.several }

// Owns reports whether r is for the API's path, or for anything else under its first
// segment, in any spelling: as received, decoded or cleaned. A disguised path must reach
// the proxy to be refused there, not be redirected by ServeMux to a path the proxy would
// accept.
func (a *API) Owns(r *http.Request) bool {
	first, _, _ := strings.Cut(a.path[1:], "/")
	raw, _, _ := strings.Cut(r.RequestURI, "?")
	for _, p := range []string{raw, r.URL.Path, path.Clean(r.URL.Path)} {
		if p == "/"+first || strings.HasPrefix(p, "/"+first+"/") {
			return true
		}
	}
	return false
}

// Read takes the path of a request target exactly as it arrived, without the query, and
// returns the cluster it names and what follows the API's path, which is one or more
// segments, each canonical (see NonCanonical). Both are the browser's own bytes.
func (a *API) Read(raw string) (Cluster, string, *interruption.Interruption) {
	rest, ok := strings.CutPrefix(raw, a.before)
	if !ok || rest == "" || rest == "/" || rest[0] != '/' {
		return Cluster{}, "", a.NotARoute()
	}
	for _, s := range strings.Split(rest[1:], "/") {
		if why := NonCanonical(s); why != "" {
			return Cluster{}, "", &interruption.Interruption{
				Status: http.StatusBadRequest, Reason: "BadRequest",
				Message: "non-canonical path: " + why + "; krm-foyer rejects such paths instead of normalizing them",
			}
		}
	}
	if !a.several {
		return Cluster{Server: a.server}, rest, nil
	}
	name, _, _ := strings.Cut(rest[1:], "/")
	c, ok := a.Named(name)
	if !ok {
		return Cluster{}, "", noSuchCluster()
	}
	rest, ok = strings.CutPrefix(rest[1+len(name):], a.after)
	if !ok || rest == "" || rest[0] != '/' {
		return Cluster{}, "", a.NotARoute()
	}
	return c, rest, nil
}

// Named is the cluster a browser calls name, or false when none is served by that name.
// With one cluster, that is the one with no name.
func (a *API) Named(name string) (Cluster, bool) {
	if !a.several {
		return Cluster{Server: a.server}, name == ""
	}
	if !validName(name) || a.names != nil && !a.names.MatchString(name) {
		return Cluster{}, false
	}
	server := a.server
	server.Path = a.serverBefore + name + a.serverAfter
	return Cluster{Name: name, Server: server}, true
}

// FromQuery is the cluster q names with cluster=, which it must do once when there are
// several, and may not when there is one. krm-foyer picks none: the answer would be about
// the wrong user, and nobody would notice.
func (a *API) FromQuery(q url.Values) (Cluster, *interruption.Interruption) {
	names, given := q["cluster"]
	switch {
	case !a.several && given:
		return Cluster{}, badCluster("krm-foyer serves one cluster here, which has no name: leave cluster out")
	case !a.several:
		return Cluster{Server: a.server}, nil
	case len(names) != 1 || names[0] == "":
		return Cluster{}, badCluster("name one cluster, as cluster=<name>")
	}
	c, ok := a.Named(names[0])
	if !ok {
		return Cluster{}, noSuchCluster()
	}
	return c, nil
}

// NotARoute answers a path that is not one of the API's.
func (a *API) NotARoute() *interruption.Interruption {
	return &interruption.Interruption{
		Status: http.StatusNotFound, Reason: "NotFound",
		Message: "not a Kubernetes API route: krm-foyer serves " + a.path + "/api, " + a.path + "/apis, " + a.path + "/version and " + a.path + "/openapi",
	}
}

func noSuchCluster() *interruption.Interruption {
	return &interruption.Interruption{
		Status: http.StatusNotFound, Reason: "NotFound", Message: "krm-foyer serves no cluster by that name",
	}
}

func badCluster(message string) *interruption.Interruption {
	return &interruption.Interruption{Status: http.StatusBadRequest, Reason: "BadRequest", Message: message}
}

// validName reports whether s may name a cluster: krm-stream's rule for a target, so that
// one name works everywhere. Every such name is a canonical segment that needs no
// encoding, and none is a dot segment.
func validName(s string) bool {
	if s == "" || len(s) > maxName {
		return false
	}
	for i := range len(s) {
		c := s[i]
		switch {
		case 'a' <= c && c <= 'z', '0' <= c && c <= '9':
		case (c == '-' || c == '.') && i > 0 && i < len(s)-1:
		default:
			return false
		}
	}
	return true
}
