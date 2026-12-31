package auth

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"

	"github.com/ConfigButler/krm-foyer/internal/interruption"
	"github.com/ConfigButler/krm-foyer/internal/kubeapi"
	"github.com/ConfigButler/krm-foyer/internal/session"
)

// IdentityHeader carries /auth/check's identity, when the ingress asks for it: the
// base64url encoding (unpadded) of a JSON CheckIdentity. One field, so an ingress
// copies it whole, and a backend parses one value, never a choice between several.
const IdentityHeader = "Krm-Foyer-Identity"

// appendedPage is the path of a check that has its options and the page in it, for an
// ingress that can only put a prefix before the path it is asked for:
// /auth/check/redirect=true/admin/x?tab=1.
const appendedPage = "/auth/check/"

// The headers an ingress sends /auth/check to say which request it is checking.
// Traefik's ForwardAuth sets both; nginx's auth_request needs them set in the recipe.
const (
	forwardedMethod = "X-Forwarded-Method"
	forwardedURI    = "X-Forwarded-Uri"
	originalURI     = "X-Original-Uri"
)

// CheckIdentity is who /auth/check says the user is, for a domain backend on the same
// origin: the API server's own answer to a SelfSubjectReview with the user's token,
// and the session's display name and connector as /auth/session shows them. It never
// holds a token.
type CheckIdentity struct {
	// Cluster is the one that named the user, when there are several: the same username
	// may be someone else on another.
	Cluster     string                    `json:"cluster,omitempty"`
	UserInfo    authenticationv1.UserInfo `json:"userInfo"`
	DisplayName string                    `json:"displayName"`
	Connector   string                    `json:"connector,omitempty"`
	Issuer      string                    `json:"issuer"`
	ExpiresAt   time.Time                 `json:"expiresAt"`
}

// Identify answers who cluster takes the user of r to be. It is given the request
// as the ingress forwarded it (the method the browser used, the page it asked for),
// and answers r itself when it cannot say, returning false: the session refused, a
// bound reached, the API server's refusal, or a failure.
type Identify func(w http.ResponseWriter, r *http.Request, cluster kubeapi.Cluster) (authenticationv1.UserInfo, bool)

// Check serves /auth/check for an ingress: is the browser behind this request
// signed in, and may it make it? See docs/ingress.md, "The check".
//
//   - 204 when it may, or 200 when the page is appended (see asked), as that is the only
//     yes Envoy knows. With ?identity=true, the answer carries IdentityHeader, which
//     identify fills. With several clusters, cluster= names the one to ask, since each
//     may know the user by another name; without a name the check is refused.
//   - The refusal /k8s would give otherwise: 401 with no session, 403 for a mutation
//     without CSRF proof or from another origin, as a Status for code and a page for a
//     person.
//   - With ?redirect=true, a page load with no session is a 302 to the login instead,
//     at the public URL, which returns to the page the ingress names.
//
// The request checked is the one the ingress forwards. Neither its method nor its page
// grants anything a browser could not get by asking for itself, so neither is trusted
// for more: a page that is not a local path becomes /.
func (a *Auth) Check(api *kubeapi.API, identify Identify) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		options, checked, yes, ok := asked(r)
		if !ok {
			badCheck.Write(w)
			return
		}
		q, err := url.ParseQuery(options)
		redirect, okRedirect := flag(q, "redirect")
		withIdentity, okIdentity := flag(q, "identity")
		unknown := false
		for key := range q {
			// A cluster says which one names the user, so it is only for a check that asks.
			unknown = unknown || key != "redirect" && key != "identity" && (key != "cluster" || !withIdentity)
		}
		if err != nil || !okRedirect || !okIdentity || unknown {
			badCheck.Write(w)
			return
		}
		var cluster kubeapi.Cluster
		if withIdentity {
			var refused *interruption.Interruption
			if cluster, refused = api.FromQuery(q); refused != nil {
				refused.Write(w)
				return
			}
		}
		s, err := a.cfg.Sessions.Use(checked)
		if err != nil {
			if redirect && isPageLoad(checked) && errors.Is(err, session.ErrNoSession) {
				// Absolute, on the configured public origin: an ingress resolves a
				// relative Location against the check's own address (Traefik does), which
				// is krm-foyer's Service, not the browser's origin. Not http.Redirect: it
				// would clean the path. localPath allows nothing that could end the header.
				w.Header().Set("Location", strings.TrimSuffix(a.redirectURI, "/auth/callback")+
					"/auth/login?"+url.Values{"return_to": {checked.RequestURI}}.Encode())
				w.WriteHeader(http.StatusFound)
				return
			}
			refused := a.refusal(err)
			a.logger.Info("refused", "by", "krm-foyer", "status", refused.Status, "reason", refused.Reason,
				"method", checked.Method, "route", "/auth/check")
			refused.Serve(w, checked)
			return
		}
		if !withIdentity {
			w.WriteHeader(yes)
			return
		}
		info, ok := identify(w, checked, cluster)
		if !ok {
			return
		}
		var id identity
		claims, err := tokenClaims(s.IDToken)
		if err == nil {
			id, err = a.claims.extract(claims)
		}
		if err != nil {
			// sessionClaims changed since this login: the claims show nothing rather
			// than a guess, as in /auth/session. Who Kubernetes says the user is stands.
			a.logger.Warn("a session's claims do not match sessionClaims")
			id = identity{}
		}
		body, err := json.Marshal(CheckIdentity{
			Cluster: cluster.Name, UserInfo: info, DisplayName: id.DisplayName, Connector: id.Connector,
			Issuer: s.Issuer, ExpiresAt: s.Expires,
		})
		if err != nil {
			panic(err) // strings, lists and a time: cannot fail
		}
		w.Header().Set(IdentityHeader, base64.RawURLEncoding.EncodeToString(body))
		w.WriteHeader(yes)
	})
}

// badCheck answers a check the ingress asked wrongly: an unknown option, no page where one
// must follow, or a forwarded method that is not one.
var badCheck = &interruption.Interruption{
	Status: http.StatusBadRequest, Reason: "BadRequest",
	Message: "/auth/check takes only redirect=true, identity=true and with it cluster=<name>, in its query or as " +
		"/auth/check/<options> before the page's own path, and one X-Forwarded-Method",
}

// flag reads an option of /auth/check: absent, or exactly once as true.
func flag(q url.Values, key string) (on, ok bool) {
	v, given := q[key]
	if !given {
		return false, true
	}
	return true, len(v) == 1 && v[0] == "true"
}

// asked reads a check: its options, still encoded, the request it is about, and the status
// that is a yes. The request is as krm-foyer checks its own: the browser's method, the page
// it asked for, and the browser's own headers, Cookie, Origin and the CSRF proof among
// them. An ingress says so in one of two ways:
//
//   - GET /auth/check?<options>, with the method in X-Forwarded-Method and the page in
//     X-Forwarded-Uri or X-Original-Uri. Without the first, the check is of a GET.
//   - /auth/check/<options><page>, with the browser's method. The page is everything from
//     the first slash after the options, its query included, byte for byte. So nothing in
//     it is an option, and no header names another page.
//
// A check asked with another method than GET or HEAD is of that method whatever
// X-Forwarded-Method says: a browser may have sent that itself, to have a write checked as
// a read. More than one, or one that is not a method, is no request at all.
func asked(r *http.Request) (options string, checked *http.Request, yes int, ok bool) {
	checked = r.Clone(r.Context())
	var pages []string
	rest, appended := strings.CutPrefix(r.RequestURI, appendedPage)
	if appended {
		// A page is a path, so what ends the options is a slash, never a question mark.
		end := strings.IndexAny(rest, "/?")
		if end < 0 || rest[end] != '/' {
			return "", nil, 0, false
		}
		options, pages, yes = rest[:end], []string{rest[end:]}, http.StatusOK
	} else {
		options, yes = r.URL.RawQuery, http.StatusNoContent
		for _, name := range []string{forwardedURI, originalURI} {
			if v := r.Header.Values(name); len(v) == 1 {
				pages = append(pages, v[0])
			}
		}
		checked.Method = http.MethodGet
	}
	if methods, given := r.Header[forwardedMethod]; given {
		if len(methods) != 1 || !isToken(methods[0]) {
			return "", nil, 0, false
		}
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			checked.Method = methods[0]
		}
	}
	checked.RequestURI = "/"
	if i := slices.IndexFunc(pages, localPath); i >= 0 {
		checked.RequestURI = pages[i]
	}
	return options, checked, yes, true
}

// isPageLoad reports whether the browser is loading a page: a GET or HEAD that is not
// a fetch from a script, as far as the browser says. Only a page load is sent to the
// login; a script gets the 401 it can act on.
func isPageLoad(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	mode := r.Header.Values("Sec-Fetch-Mode")
	return len(mode) == 0 || len(mode) == 1 && mode[0] == "navigate"
}

// isToken reports whether s is an HTTP method: a token of RFC 9110.
func isToken(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if c <= ' ' || c > '~' || c == '"' || c == '(' || c == ')' || c == ',' || c == '/' || c == ':' ||
			c == ';' || c == '<' || c == '=' || c == '>' || c == '?' || c == '@' || c == '[' || c == '\\' ||
			c == ']' || c == '{' || c == '}' {
			return false
		}
	}
	return true
}
