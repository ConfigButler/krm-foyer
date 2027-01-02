// Package server assembles krm-foyer's HTTP routes.
package server

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/ConfigButler/krm-foyer/internal/kubeapi"
	"github.com/ConfigButler/krm-foyer/internal/pages"
)

// Config is what the routes need to know about this deployment.
type Config struct {
	// Version is shown on the start page and should match the image tag.
	Version string
	// API is the path Kubernetes serves, which the browser helper reads from
	// /_foyer/config.js. Kubernetes needs it.
	API *kubeapi.API
	// Kubernetes serves API's path: the API proxy. Nil leaves it unrouted.
	Kubernetes http.Handler
	// Stream serves /stream/v1: live resources from krm-stream. Nil leaves it
	// unrouted.
	Stream http.Handler
	// Auth serves /auth/: login, logout and the session. Nil leaves it unrouted.
	Auth http.Handler
	// WhoAmI serves GET /auth/whoami. Nil leaves it to Auth.
	WhoAmI http.Handler
	// Access serves GET /_foyer/access, the page with what the user may do. Nil leaves it
	// unrouted.
	Access http.Handler
	// Check serves GET /auth/check, and everything under /auth/check/, for an ingress. Nil
	// leaves both to Auth.
	Check http.Handler
	// WaitingFor says what krm-foyer waits for before it can serve logins, and nothing when
	// it can. Nil means that it always can.
	WaitingFor func() string
}

// New returns the handler for every route krm-foyer serves.
func New(cfg Config) http.Handler {
	apiPath := kubeapi.DefaultPath
	if cfg.Kubernetes != nil {
		apiPath = cfg.API.Path()
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", plain("ok"))
	// Liveness never depends on the issuer or the session store; readiness does, so a pod
	// that cannot reach them yet gets no traffic, and is not restarted for it either.
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if cfg.WaitingFor != nil {
			if what := cfg.WaitingFor(); what != "" {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("waiting for " + what + "\n"))
				return
			}
		}
		plain("ok")(w, r)
	})
	if cfg.Auth != nil {
		mux.Handle("/auth/", cfg.Auth)
	}
	if cfg.WhoAmI != nil {
		mux.Handle("GET /auth/whoami", cfg.WhoAmI)
	}
	if cfg.Check != nil {
		mux.Handle("GET /auth/check", cfg.Check)
	}
	if cfg.Stream != nil {
		// Every method, so that the stream answers one that is not a GET with an
		// interruption of its own rather than ServeMux's plain 405.
		mux.Handle("/stream/v1", cfg.Stream)
	}
	// /_foyer/ is the one path prefix krm-foyer reserves for its own files, so it
	// never collides with an application served on the same origin.
	files := http.StripPrefix("/_foyer/", noListing(http.FileServerFS(pages.Assets())))
	mux.Handle("GET /_foyer/", files)
	mux.HandleFunc("GET /_foyer/foyer.d.ts", func(w http.ResponseWriter, r *http.Request) {
		// Left to the file server it is what the system takes .ts for, which can be a video.
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		files.ServeHTTP(w, r)
	})
	if cfg.Kubernetes != nil {
		mux.HandleFunc("GET /_foyer/config.js", configJS(cfg.API))
	}
	if cfg.Access != nil {
		mux.Handle("GET /_foyer/access", cfg.Access)
	}
	// {$} matches "/" only, and nothing else falls through to an application: krm-foyer
	// owns its prefixes and the ingress routes the rest elsewhere. Behind an ingress this
	// page is only seen when krm-foyer is reached directly; see docs/ingress.md.
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		pages.Render(w, http.StatusOK, "start.html", struct {
			Version string
			Login   bool
			APIPath string
		}{cfg.Version, cfg.Auth != nil, apiPath})
	})
	site := securityHeaders(mux)
	var check http.Handler
	if cfg.Check != nil {
		check = securityHeaders(cfg.Check)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if check != nil && strings.HasPrefix(r.RequestURI, "/auth/check/") {
			// What follows is a page of the application, with any method, exactly as the
			// browser asked the ingress for it. ServeMux would redirect the browser to a
			// cleaned path, and one with dots in it could pass for the API's. As received:
			// another spelling of the prefix is no check.
			check.ServeHTTP(w, r)
			return
		}
		if cfg.Kubernetes != nil && cfg.API.Owns(r) {
			// The proxy sets its own response headers, and gets the request before
			// ServeMux, which would redirect a non-canonical path to a cleaned one.
			// Rejecting it is the proxy's job: see docs/ingress-decisions.md.
			cfg.Kubernetes.ServeHTTP(w, r)
			return
		}
		site.ServeHTTP(w, r)
	})
}

// configJS serves what the browser helper has to know about this deployment, as a module
// it imports: where the API is, with {cluster} in it when a page must name one. Nothing in
// it is secret, and it needs no session.
func configJS(api *kubeapi.API) http.HandlerFunc {
	path, err := json.Marshal(api.Path())
	if err != nil {
		panic(err) // a string: cannot fail
	}
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		// Asked again on every load, so that a page never builds a path of the past.
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write([]byte("export const apiPath = " + string(path) + ";\n"))
	}
}

// noListing answers 404 for directories, which http.FileServer would otherwise
// list. There is nothing secret in them, but a listing is an interface nobody
// designed.
func noListing(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "" || strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func plain(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(body + "\n"))
	}
}

// securityHeaders applies to every response. krm-foyer's own pages load nothing
// but same-origin stylesheets, so the policy can be this strict. Application
// pages are served separately and need their own policy.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", pages.CSP)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}
