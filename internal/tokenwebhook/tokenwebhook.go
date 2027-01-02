// Package tokenwebhook answers the API server's question whether a token may still be used:
// krm-foyer as an authorization webhook, which an API server asks before its own RBAC. So
// signing out of krm-foyer also ends the token at the API server, for whoever holds it.
//
// It only ever takes access away. It answers "no opinion" or "denied", and has no words for
// "allowed": whoever gets past it is still up to RBAC. docs/token-webhook.md says how to run
// it, and docs/design.md, "Ended tokens at the API server", is the contract.
package tokenwebhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/metrics"
	"github.com/ConfigButler/krm-foyer/internal/session"
)

// What the API server is configured to say about a token (claimMappings.extra), and what it
// says by itself. A question without any key that starts with ours is not about a token of a
// person, and none of krm-foyer's business.
const (
	ours         = "configbutler.ai/token/"
	issuerKey    = ours + "issuer"
	subjectKey   = ours + "subject"
	clientKey    = ours + "client"
	issuedKey    = ours + "issued-at"
	credentialID = "authentication.kubernetes.io/credential-id"
	// tokenID starts a credential ID that is the jti of a token.
	tokenID = "JTI="
)

const (
	// Path is where an API server asks.
	Path = "/authorize"
	// answerWithin is how long an answer may take, whatever happens: a question that comes in
	// slowly, and a store that hangs, included. The API server has to have it within a second.
	answerWithin = 800 * time.Millisecond
	// maxQuestion is how long a question may be. One holds a person's groups, and no object.
	maxQuestion = 1 << 20
	// complainEvery is how often the log says that questions cannot be read.
	complainEvery = time.Minute
)

// Tokens knows which tokens were ended. It answers before ctx ends. session.Manager is one.
type Tokens interface {
	Token(ctx context.Context, t session.Token) session.Standing
}

// Config is what a Handler needs.
type Config struct {
	Tokens Tokens
	// Logger hears of questions that cannot be read. Nil discards them.
	Logger *slog.Logger
	// Metrics counts the answers. Nil counts nothing.
	Metrics *metrics.Metrics
}

// Handler answers every request as a SubjectAccessReview: whatever asks gets an answer that it
// can read, also on another path and with another method. An API server that gets none may let
// the token through, as kcp does.
type Handler struct {
	cfg Config

	mu sync.Mutex
	// complained and broke are when the log last said so (complain, failed).
	complained, broke time.Time
}

// New returns the Handler for cfg.
func New(cfg Config) *Handler {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	return &Handler{cfg: cfg}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	result, version := metrics.TokenInvalid, v1
	defer func() {
		if recover() != nil {
			h.failed()
			result = metrics.TokenInvalid
		}
		say(w, version, denials[result])
		h.cfg.Metrics.TokenAnswer(result, time.Since(start).Seconds())
	}()
	ctx, cancel := context.WithTimeout(r.Context(), answerWithin)
	defer cancel()
	// Not every ResponseWriter can: the server's does.
	_ = http.NewResponseController(w).SetReadDeadline(start.Add(answerWithin))
	t, version, err := read(http.MaxBytesReader(w, r.Body, maxQuestion))
	switch {
	case errors.Is(err, errNoToken):
		result = metrics.TokenNone
	case err != nil:
		h.complain(err.Error())
	default:
		result = standings[h.cfg.Tokens.Token(ctx, t)]
	}
}

// standings is the result for each Standing. One that is not here has none, and is denied.
var standings = map[session.Standing]string{
	session.TokenOpen:        metrics.TokenOpen,
	session.TokenPresumed:    metrics.TokenPresumed,
	session.TokenEnded:       metrics.TokenEnded,
	session.TokenUnaccounted: metrics.TokenUnaccounted,
	session.TokenUnknown:     metrics.TokenUnknown,
}

// denial is why a question is denied. Kubernetes shows it to the person, kcp does not.
type denial string

const (
	// noOpinion is the one that is none.
	noOpinion   denial = "-"
	ended       denial = "krm-foyer: you signed out, and this token ended with that. Sign in again. kubectl may first have to forget the token it saved."
	unaccounted denial = "krm-foyer: this token is from before the record of who signed out. Sign in again. kubectl may first have to forget the token it saved."
	unknown     denial = "krm-foyer: it cannot be found out now whether this token was ended. Try again in a moment."
	unreadable  denial = "krm-foyer: the question about this token cannot be read."
)

// denials is what each result says. A result that is not here is denied too (say).
var denials = map[string]denial{
	metrics.TokenNone:        noOpinion,
	metrics.TokenOpen:        noOpinion,
	metrics.TokenPresumed:    noOpinion,
	metrics.TokenEnded:       ended,
	metrics.TokenUnaccounted: unaccounted,
	metrics.TokenUnknown:     unknown,
	metrics.TokenInvalid:     unreadable,
}

// The versions of a SubjectAccessReview that an API server asks with. It understands the answer
// only in the same one.
const (
	v1      = "authorization.k8s.io/v1"
	v1beta1 = "authorization.k8s.io/v1beta1"
)

// say writes the answer, and is the only thing that does. Its words are all here, and "allowed"
// is always false: with nothing else said, the API server asks RBAC.
func say(w http.ResponseWriter, version string, why denial) {
	body := `{"apiVersion":"` + v1
	if version == v1beta1 {
		body = `{"apiVersion":"` + v1beta1
	}
	body += `","kind":"SubjectAccessReview","status":{"allowed":false`
	switch why {
	case noOpinion:
	case ended, unaccounted, unknown:
		body += `,"denied":true,"reason":"` + string(why) + `"`
	default:
		body += `,"denied":true,"reason":"` + string(unreadable) + `"`
	}
	body += `}}`
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, body)
}

// complain says in the log what is wrong with a question, at most once a minute: whoever can
// ask could fill it. What the question says about the token is never in why.
func (h *Handler) complain(why string) {
	if h.due(&h.complained) {
		h.cfg.Logger.Warn("a question of an API server about a token was denied, as it cannot be read: "+
			"see docs/token-webhook.md for what its configuration has to say", "why", why)
	}
}

// failed says in the log where krm-foyer panicked, as often. What it panicked with is left out: it
// may hold what the question says. The stack shows no values, only where they are.
func (h *Handler) failed() {
	if h.due(&h.broke) {
		h.cfg.Logger.Error("krm-foyer failed on a question of an API server about a token, and denied it", "stack", string(debug.Stack()))
	}
}

// due reports whether last is long enough ago to say it again, and then sets it to now.
func (h *Handler) due(last *time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !last.IsZero() && time.Since(*last) < complainEvery {
		return false
	}
	*last = time.Now()
	return true
}

// errNoToken is that a question says nothing about a token of a person.
var errNoToken = errors.New("not about a token")

// read returns the token that a question is about, and the version to answer in. Any error but
// errNoToken means that it may be about one, and that it does not say which.
func read(body io.Reader) (t session.Token, version string, err error) {
	version = v1
	raw, err := io.ReadAll(body)
	if err != nil {
		var long *http.MaxBytesError
		if errors.As(err, &long) {
			return t, version, fmt.Errorf("it is longer than %d bytes", maxQuestion)
		}
		return t, version, errors.New("it did not come in whole, or not in time")
	}
	var review struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Spec       *struct {
			Extra map[string][]string `json:"extra"`
		} `json:"spec"`
	}
	if json.Unmarshal(raw, &review) != nil {
		// Nothing of the error: it can quote the question.
		return t, version, errors.New("it is no SubjectAccessReview in JSON")
	}
	known := review.APIVersion == v1 || review.APIVersion == v1beta1
	if review.Kind != "SubjectAccessReview" || review.Spec == nil || !known {
		if review.Kind == "SubjectAccessReview" && !known && !bytes.Contains(bytes.ToLower(raw), []byte(ours)) {
			return t, version, errNoToken // of a version to come, and it says nothing about a token
		}
		return t, version, errors.New("it is no SubjectAccessReview of version v1 or v1beta1")
	}
	version = review.APIVersion
	t, err = tokenOf(review.Spec.Extra)
	return t, version, err
}

// tokenOf returns the token that extra describes. An API server writes each key once, in lower
// case and with one value. Anything else is not what it was configured to say, and somebody who
// may impersonate made it up.
func tokenOf(extra map[string][]string) (session.Token, error) {
	said := map[string]string{}
	about := false
	for key, values := range extra {
		lower := strings.ToLower(key)
		token := strings.HasPrefix(lower, ours)
		about = about || token
		if !token && lower != credentialID {
			continue
		}
		if key != lower || len(values) != 1 || values[0] == "" {
			said[lower] = "" // no such thing is ever said
			continue
		}
		if _, twice := said[key]; !twice {
			said[key] = values[0]
		}
	}
	if !about {
		return session.Token{}, errNoToken
	}
	for _, key := range []string{issuerKey, subjectKey, issuedKey} {
		if said[key] == "" {
			return session.Token{}, errors.New("it has not exactly one " + key)
		}
	}
	if client, is := said[clientKey]; is && client == "" {
		return session.Token{}, errors.New("it has not exactly one " + clientKey)
	}
	t := session.Token{Issuer: said[issuerKey], Subject: said[subjectKey], Client: said[clientKey]}
	if id, is := said[credentialID]; is {
		jti, ok := strings.CutPrefix(id, tokenID)
		if !ok || jti == "" {
			return session.Token{}, errors.New("its " + credentialID + " is not one ID of a token")
		}
		t.ID = jti
	}
	at, err := strconv.ParseInt(said[issuedKey], 10, 64)
	if err != nil || at <= 0 || at > maxTime || strconv.FormatInt(at, 10) != said[issuedKey] {
		return session.Token{}, errors.New("its " + issuedKey + " is no time in seconds")
	}
	t.Issued = time.Unix(at, 0)
	return t, nil
}

// maxTime is the end of the year 9999, in seconds since 1970.
const maxTime = 253402300799
