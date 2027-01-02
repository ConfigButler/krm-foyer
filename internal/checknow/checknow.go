// Package checknow takes calls to check what somebody has open now, from whoever changes access
// and knows of it at once (docs/live-access.md, "A call to check now"). It has every krm-foyer pod
// ask the API server about those open answers, and not wait until their interval is over.
//
// A call decides nothing, opens nothing and ends nothing. What it has asked is asked with the
// token of the person whose answer is open, and the API server decides. Who calls is not told who
// has what open.
package checknow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ConfigButler/krm-foyer/internal/kubeapi"
	"github.com/ConfigButler/krm-foyer/internal/metrics"
)

const (
	// Path is where to call, with POST.
	Path = "/check"
	// answerWithin is how long an answer takes at most: a call that comes while others are being
	// passed on waits for those, and then for its own (relay).
	answerWithin = 2*publishWithin + 500*time.Millisecond
	// maxCall is how long a call may be, and maxUser how long a username.
	maxCall, maxUser = 8 << 10, 1 << 10
)

// Checks has open answers checked in this pod. recheck.Checker does.
type Checks interface {
	// CheckNow is about a user at a cluster, or everybody there if user is empty.
	CheckNow(cluster, user string)
	// CheckAll is about everybody, at every cluster.
	CheckAll()
}

// Config is what a Service needs.
type Config struct {
	// API knows which clusters there are.
	API    *kubeapi.API
	Checks Checks
	// Channel is how the other pods are told. Nil means that there are none.
	Channel Channel
	// Sealer seals what is told them. It is needed with a Channel.
	Sealer Sealer
	// Logger hears when this pod does not hear the others, and when it does again. Nil discards it.
	Logger *slog.Logger
	// Metrics counts the calls. Nil counts nothing.
	Metrics *metrics.Metrics
	// Now is the clock. Nil means time.Now.
	Now func() time.Time
}

// Service takes calls. Its handler is for a listener that only trusted programs reach.
type Service struct {
	cfg   Config
	relay *relay
}

// New returns the Service for cfg.
func New(cfg Config) (*Service, error) {
	if cfg.API == nil || cfg.Checks == nil {
		return nil, errors.New("no API servers, or nothing that checks")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	s := &Service{cfg: cfg}
	if cfg.Channel != nil {
		if cfg.Sealer == nil {
			return nil, errors.New("nothing to seal with what the other pods are told")
		}
		s.relay = newRelay(cfg)
	}
	return s, nil
}

// Run listens to the other pods until ctx ends.
func (s *Service) Run(ctx context.Context) {
	if s.relay != nil {
		s.relay.listen(ctx)
	}
}

// answer is what a caller is told. It says nothing about what is open.
type answer struct {
	// ThisPod is always "checking".
	ThisPod string `json:"thisPod,omitempty"`
	// OtherPods is one of the three below.
	OtherPods string `json:"otherPods,omitempty"`
	// Error is why nothing is checked, and then there is nothing else.
	Error string `json:"error,omitempty"`
}

const (
	// told is that Valkey passed it on to every pod that listens. One that does not checks
	// everything it has open as soon as it listens again.
	told = "told"
	// notTold is that nobody knows whether the others heard of it. Calling again is right.
	notTold = "not told"
	// noOthers is that krm-foyer has no Valkey, and so should be one pod.
	noOthers = "none"
)

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), answerWithin)
	defer cancel()
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(answerWithin))
	status, body, result := s.call(ctx, w, r)
	s.cfg.Metrics.RecheckCall(result)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if status == http.StatusMethodNotAllowed {
		w.Header().Set("Allow", http.MethodPost)
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (s *Service) call(ctx context.Context, w http.ResponseWriter, r *http.Request) (int, answer, string) {
	refuse := func(status int, why string) (int, answer, string) {
		return status, answer{Error: why}, metrics.CallInvalid
	}
	if r.URL.Path != Path {
		return refuse(http.StatusNotFound, "there is only "+Path)
	}
	if r.Method != http.MethodPost {
		return refuse(http.StatusMethodNotAllowed, "call it with POST")
	}
	t, err := read(http.MaxBytesReader(w, r.Body, maxCall))
	if err != nil {
		return refuse(http.StatusBadRequest, err.Error())
	}
	switch _, served := s.cfg.API.Named(t.Cluster); {
	case served:
	case !s.cfg.API.Several():
		return refuse(http.StatusBadRequest, "there is one cluster here, which has no name: leave cluster out")
	case t.Cluster == "":
		return refuse(http.StatusBadRequest, "name the cluster")
	default:
		return refuse(http.StatusNotFound, "krm-foyer serves no cluster by that name")
	}

	// Here first: whatever becomes of the others, this pod does its part.
	s.cfg.Checks.CheckNow(t.Cluster, t.User)
	if s.relay == nil {
		return http.StatusOK, answer{ThisPod: "checking", OtherPods: noOthers}, metrics.CallAlone
	}
	if err := s.relay.tell(ctx, t); err != nil {
		return http.StatusServiceUnavailable, answer{ThisPod: "checking", OtherPods: notTold}, metrics.CallNotTold
	}
	return http.StatusOK, answer{ThisPod: "checking", OtherPods: told}, metrics.CallTold
}

// target is whose open answers a call is about.
type target struct {
	// Cluster is the name it has in the path, or empty if there is only one.
	Cluster string `json:"cluster,omitempty"`
	// User is their username in Kubernetes, or empty for everybody.
	User string `json:"user,omitempty"`
}

// read reads a call: a JSON object with a user, a cluster, both or neither. What is left out
// narrows nothing down. A name that is there has to be one: a caller that lost it may not mean
// everybody, and has to hear of it.
func read(body io.Reader) (target, error) {
	raw, err := io.ReadAll(body)
	if err != nil {
		return target{}, errors.New("the call is too long, or did not come in whole")
	}
	noObject := errors.New(`the call is no JSON object, such as {"user": "alice"}`)
	// By hand, since Unmarshal takes the last one of two names, and the caller may mean the first.
	in := json.NewDecoder(bytes.NewReader(raw))
	if first, err := in.Token(); !utf8.Valid(raw) || err != nil || first != json.Delim('{') {
		return target{}, noObject
	}
	said := map[string]string{}
	for in.More() {
		key, err := in.Token()
		if err != nil {
			return target{}, noObject
		}
		value, err := in.Token()
		if err != nil {
			return target{}, noObject
		}
		k, _ := key.(string)
		if k != "user" && k != "cluster" {
			return target{}, errors.New("a call has user and cluster, and nothing else")
		}
		if _, twice := said[k]; twice {
			return target{}, errors.New("a call has one " + k)
		}
		// Go puts utf8.RuneError for what is no character, such as half of a surrogate pair, and
		// another name is somebody else's.
		name, _ := value.(string)
		if name == "" || strings.ContainsRune(name, utf8.RuneError) {
			return target{}, errors.New("user and cluster are names: leave out what is not meant")
		}
		said[k] = name
	}
	if _, err := in.Token(); err != nil { // the }
		return target{}, noObject
	}
	if _, err := in.Token(); !errors.Is(err, io.EOF) {
		return target{}, noObject
	}
	if len(said["user"]) > maxUser {
		return target{}, errors.New("that is too long for a username")
	}
	return target{Cluster: said["cluster"], User: said["user"]}, nil
}
