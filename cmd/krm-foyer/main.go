// Command krm-foyer serves browser login, Kubernetes API access and live krm-stream
// resources on one origin. See docs/design.md for the service contract.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/access"
	"github.com/ConfigButler/krm-foyer/internal/auth"
	"github.com/ConfigButler/krm-foyer/internal/checknow"
	"github.com/ConfigButler/krm-foyer/internal/gate"
	"github.com/ConfigButler/krm-foyer/internal/kubeapi"
	"github.com/ConfigButler/krm-foyer/internal/metrics"
	"github.com/ConfigButler/krm-foyer/internal/proxy"
	"github.com/ConfigButler/krm-foyer/internal/recheck"
	"github.com/ConfigButler/krm-foyer/internal/server"
	"github.com/ConfigButler/krm-foyer/internal/servingcert"
	"github.com/ConfigButler/krm-foyer/internal/session"
	"github.com/ConfigButler/krm-foyer/internal/sessionstore"
	"github.com/ConfigButler/krm-foyer/internal/stream"
	"github.com/ConfigButler/krm-foyer/internal/tokenwebhook"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	cfg, err := parseConfig(os.Args[1:], os.ReadFile, os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		logger.Error("invalid configuration", "err", err)
		os.Exit(2)
	}
	limitMemory(os.Getenv, os.ReadFile, logger)
	if err := run(cfg, logger); err != nil {
		logger.Error("krm-foyer stopped", "err", err)
		os.Exit(1)
	}
}

// config is the command line, checked.
type config struct {
	listen          string
	tlsCert, tlsKey string
	// metricsListen is where /metrics is served, apart from the origin. Empty
	// serves no metrics.
	metricsListen string
	// webhook is nil when no API server asks about tokens.
	webhook *webhookConfig
	// calls is nil when nobody can call to have open answers checked now.
	calls *callsConfig
	// login is nil when no sign-in is configured: krm-foyer then serves its start
	// page and probes only.
	login *loginConfig
}

// webhookConfig is the listener for API servers that ask whether a token was ended.
type webhookConfig struct {
	listen, tlsCert, tlsKey, clientCA string
}

// callsConfig is the listener for programs that change access, and call to have open answers
// checked now.
type callsConfig struct {
	listen, tlsCert, tlsKey, clientCA string
}

// loginConfig is sign-in and the API half. They come together, because the API
// half's only credential is a session and a session only comes from login, but each
// package keeps its own section. What handler wires (the sessions, the credentials,
// the gate, the logger and the metrics) is left out here.
type loginConfig struct {
	auth     auth.Config
	sessions session.Config
	// store is where open sessions are recorded, without what seals the records. Nil
	// records none.
	store      *sessionstore.Config
	gate       gate.Config
	kubernetes proxy.Config
	// shared is nil without shared watches.
	shared *stream.SharedConfig
	// recheck is how often open answers are asked about again.
	recheck recheck.Config
	// streamWrites bounds each write of a stream to the browser.
	streamWrites time.Duration
}

func parseConfig(args []string, readFile func(string) ([]byte, error), output io.Writer) (config, error) {
	fs := flag.NewFlagSet("krm-foyer", flag.ContinueOnError)
	fs.SetOutput(output)
	var (
		cfg                            config
		publicURL, issuer, clientID    string
		secretFile, issuerCAFile       string
		sessionKeysFile, loginFile     string
		scopes, apiServer, apiServerCA string
		absolute, checkEvery           time.Duration
		maxDuration                    time.Duration
		perSession, inAll, burst       int
		sessionStreams, allStreams     int
		perSecond                      float64
		maxBytes                       int64
		sharedResources, sharedToken   string
		sharedNamespaced               string
		recheckEvery, decisionTTL      time.Duration
		streamWrites                   time.Duration
		apiPath, clusterNames          string
		sharedQPS                      float64
		valkey                         valkeyFlags
		webhook                        webhookConfig
		calls                          callsConfig
		tokenLifetime                  time.Duration
	)
	fs.StringVar(&cfg.listen, "listen", ":8080", "address to listen on")
	fs.StringVar(&cfg.tlsCert, "tls-cert-file", "", "serve TLS with this certificate (PEM); needs -tls-key-file. A renewed pair is served without a restart")
	fs.StringVar(&cfg.tlsKey, "tls-key-file", "", "the private key for -tls-cert-file (PEM)")
	fs.StringVar(&cfg.metricsListen, "metrics-listen", ":9090", "address to serve Prometheus metrics on, apart from the origin; empty serves none")
	fs.StringVar(&publicURL, "public-url", "", "krm-foyer's origin as browsers reach it, such as https://app.example.com")
	fs.StringVar(&issuer, "oidc-issuer", "", "the OIDC issuer URL the API server trusts")
	fs.StringVar(&clientID, "oidc-client-id", "", "krm-foyer's client ID at the issuer; the API server must accept ID tokens for it")
	fs.StringVar(&secretFile, "oidc-client-secret-file", "", "a file holding the client secret")
	fs.StringVar(&issuerCAFile, "oidc-ca-file", "", "extra CA certificates (PEM) to trust for the issuer, besides the system's")
	fs.StringVar(&scopes, "oidc-scopes", strings.Join(auth.DefaultScopes, ","), "comma-separated scopes to ask for at login")
	fs.StringVar(&apiServer, "kubernetes-server", "", "the API server's URL, such as https://kubernetes.default.svc, with the path the API is at, if any; "+
		"with {cluster} as a segment of that path, it is several API servers behind one host. See docs/clusters.md")
	fs.StringVar(&apiPath, "api-path", "", "where browsers find the Kubernetes API on the origin: "+kubeapi.DefaultPath+
		" by default, or "+kubeapi.DefaultClustersPath+" when -kubernetes-server has {cluster}, which both must have then")
	fs.StringVar(&clusterNames, "cluster-name-pattern", "",
		"a regular expression (RE2) the whole name of a cluster must match; every valid name by default")
	fs.StringVar(&apiServerCA, "kubernetes-ca-file", "", "the CA certificates (PEM) that sign the API server's certificate")
	fs.StringVar(&sessionKeysFile, "session-keys-file", "",
		"a file of the keys session and login cookies are sealed with, one per line in standard base64, 32 bytes each: "+
			"the first seals new cookies, every one opens them. See docs/design.md, \"Sessions\"")
	fs.StringVar(&valkey.address, "valkey-address", "",
		"the host:port of a Valkey that records the open sessions, so that a logout ends a session everywhere, for a copy of its cookie too; "+
			"empty records none. See docs/session-store.md")
	fs.StringVar(&valkey.username, "valkey-username", "", "krm-foyer's user at Valkey; empty is its default user")
	fs.StringVar(&valkey.passwordFile, "valkey-password-file", "", "a file holding that user's password; required with -valkey-address")
	fs.StringVar(&valkey.keyPrefix, "valkey-key-prefix", "krm-foyer",
		"what the name of every key in Valkey starts with; one for each krm-foyer that shares a Valkey")
	fs.BoolVar(&valkey.tls, "valkey-tls", true, "connect to Valkey with TLS, and check its certificate and name; =false sends the password in the clear")
	fs.StringVar(&valkey.caFile, "valkey-ca-file", "", "the CA certificates (PEM) that sign Valkey's certificate, instead of the system's")
	fs.StringVar(&webhook.listen, "webhook-listen", "",
		"address on which API servers ask whether a token was ended by signing out, never the one browsers use; empty answers nobody. "+
			"It needs -valkey-address and the other -webhook flags. See docs/token-webhook.md")
	fs.StringVar(&webhook.tlsCert, "webhook-tls-cert-file", "", "the certificate (PEM) to serve -webhook-listen with. A renewed pair is served without a restart")
	fs.StringVar(&webhook.tlsKey, "webhook-tls-key-file", "", "the private key for -webhook-tls-cert-file (PEM)")
	fs.StringVar(&webhook.clientCA, "webhook-client-ca-file", "",
		"the CA certificates (PEM) of the API servers' client certificates: whoever has one of theirs may ask, and nobody else")
	fs.DurationVar(&tokenLifetime, "webhook-token-lifetime", DefaultTokenLifetime,
		"how long the issuer's ID tokens last at most; one that was issued longer ago is refused")
	fs.StringVar(&loginFile, "login-config-file", "",
		"a YAML file of extra authorization parameters for the issuer and the claims /auth/session shows; "+
			"see docs/design.md, \"Login parameters\"")
	fs.DurationVar(&absolute, "session-absolute-timeout", 8*time.Hour,
		"end any session this long after login, however it is used; the token's expiry ends it sooner")
	fs.DurationVar(&checkEvery, "session-check-interval", gate.DefaultSessionCheckInterval,
		"how often an open response asks whether its session is still live; it is cut short when not")
	fs.DurationVar(&maxDuration, "max-response-duration", gate.DefaultMaxResponseDuration,
		"how long a response, a watch above all, may stay open; it is cut short then")
	fs.IntVar(&perSession, "max-session-concurrent-requests", gate.DefaultMaxSessionConcurrentRequests,
		"how many requests, watches included, one session may have in flight; more get 429")
	fs.IntVar(&inAll, "max-concurrent-requests", gate.DefaultMaxConcurrentRequests,
		"how many requests, watches included, this replica may have in flight; more get 429")
	fs.IntVar(&sessionStreams, "max-session-streams", gate.DefaultMaxSessionStreams,
		"how many streams one session may have open, counted apart from requests; more get 429")
	fs.IntVar(&allStreams, "max-streams", gate.DefaultMaxStreams,
		"how many streams this replica may have open, counted apart from requests; more get 429")
	fs.Float64Var(&perSecond, "session-request-rate", gate.DefaultSessionRequestRate,
		"how many requests a second one session may send, once its burst is spent; more get 429 with Retry-After")
	fs.IntVar(&burst, "session-request-burst", gate.DefaultSessionRequestBurst,
		"how many requests one session may send at once")
	fs.Int64Var(&maxBytes, "max-response-bytes", proxy.DefaultMaxResponseBytes,
		"the most decoded bytes a response may have; past it, 502 if known in advance, otherwise it is cut short")
	fs.StringVar(&sharedResources, "shared-watch-resources", "",
		"resources whose streams share one watch per scope, as kubectl names them, comma-separated "+
			"(notes.hello.krm-foyer.example,configmaps); needs -shared-watch-token-file. See docs/watches.md")
	fs.StringVar(&sharedNamespaced, "shared-watch-namespaced-resources", "",
		"resources shared in some namespaces only, as namespace/resource, comma-separated "+
			"(voter/rolebindings.rbac.authorization.k8s.io); in any other namespace a stream is the user's own. "+
			"Needs -shared-watch-token-file. See docs/watches.md")
	fs.StringVar(&sharedToken, "shared-watch-token-file", "",
		"the token of the identity shared watches are opened with: a service account that may list and watch "+
			"the shared resources and create subjectaccessreviews, and nothing else")
	fs.DurationVar(&recheckEvery, "recheck-interval", recheck.DefaultInterval,
		"how often the API server is asked again whether the user of an open stream, watch or log may still read it, which ends when not; "+
			"0 never asks, and is refused with shared watches")
	fs.DurationVar(&decisionTTL, "recheck-decision-ttl", recheck.DefaultDecisionTTL,
		"how long such an answer is reused for the same user and the same question")
	fs.StringVar(&calls.listen, "recheck-listen", "",
		"address on which a program that changes access calls to have open answers checked now, never the one browsers use; "+
			"empty takes no calls. It needs the three -recheck flags below. See docs/live-access.md")
	fs.StringVar(&calls.tlsCert, "recheck-tls-cert-file", "", "the certificate (PEM) to serve -recheck-listen with. A renewed pair is served without a restart")
	fs.StringVar(&calls.tlsKey, "recheck-tls-key-file", "", "the private key for -recheck-tls-cert-file (PEM)")
	fs.StringVar(&calls.clientCA, "recheck-client-ca-file", "",
		"the CA certificates (PEM) of those programs' client certificates: whoever has one of theirs may call, and nobody else")
	fs.Float64Var(&sharedQPS, "shared-watch-qps", stream.DefaultSharedQPS,
		"how many requests a second the shared-watch identity may send, reviews and watches for every user; bursts are twice as many")
	fs.DurationVar(&streamWrites, "stream-write-timeout", stream.DefaultWriteTimeout,
		"how long one write of a stream to the browser may take; a browser that stops reading ends its stream then")
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}
	if fs.NArg() > 0 {
		return config{}, fmt.Errorf("unexpected arguments %q", fs.Args())
	}
	if (cfg.tlsCert == "") != (cfg.tlsKey == "") {
		return config{}, errors.New("-tls-cert-file and -tls-key-file go together")
	}

	required := map[string]string{
		"-public-url": publicURL, "-oidc-issuer": issuer, "-oidc-client-id": clientID,
		"-oidc-client-secret-file": secretFile, "-session-keys-file": sessionKeysFile,
		"-kubernetes-server": apiServer,
	}
	var missing []string
	for name, v := range required {
		if v == "" {
			missing = append(missing, name)
		}
	}
	switch {
	case len(missing) == len(required):
		if issuerCAFile != "" || apiServerCA != "" || apiPath != "" || clusterNames != "" || loginFile != "" || sharedResources != "" || sharedNamespaced != "" || sharedToken != "" {
			return config{}, errors.New("-oidc-ca-file, -kubernetes-ca-file, -api-path, -cluster-name-pattern, -login-config-file and the -shared-watch flags need the sign-in flags too")
		}
		if valkey != (valkeyFlags{keyPrefix: valkey.keyPrefix, tls: valkey.tls}) {
			return config{}, errors.New("the -valkey flags need the sign-in flags too")
		}
		if webhook != (webhookConfig{}) {
			return config{}, errors.New("the -webhook flags need the sign-in flags too")
		}
		if calls != (callsConfig{}) {
			return config{}, errors.New("the -recheck-listen flags need the sign-in flags too")
		}
		return cfg, nil // no sign-in and no API proxy: the start page and probes only
	case len(missing) > 0:
		slices.Sort(missing)
		return config{}, fmt.Errorf("sign-in and the API proxy need all of %s; missing %s",
			"-public-url, -oidc-issuer, -oidc-client-id, -oidc-client-secret-file, -session-keys-file and -kubernetes-server",
			strings.Join(missing, ", "))
	}

	// Sign-in.
	secret, err := readFile(secretFile)
	if err != nil {
		return config{}, fmt.Errorf("reading the client secret: %w", err)
	}
	login := &loginConfig{auth: auth.Config{
		PublicURL: publicURL, Issuer: issuer, ClientID: clientID,
		// Secrets mounted from files often end in a newline that is not part of them.
		ClientSecret: strings.TrimRight(string(secret), "\r\n"),
	}}
	if login.auth.ClientSecret == "" {
		return config{}, errors.New("the client secret file is empty")
	}
	for _, s := range strings.Split(scopes, ",") {
		if s = strings.TrimSpace(s); s != "" {
			login.auth.Scopes = append(login.auth.Scopes, s)
		}
	}
	if issuerCAFile != "" {
		if login.auth.RootCAs, err = x509.SystemCertPool(); err != nil {
			return config{}, err
		}
		if err := appendCAs(login.auth.RootCAs, issuerCAFile, readFile); err != nil {
			return config{}, err
		}
	}

	if loginFile != "" {
		text, err := readFile(loginFile)
		if err != nil {
			return config{}, fmt.Errorf("reading the login configuration: %w", err)
		}
		if login.auth.Login, err = auth.ParseLoginConfig(text); err != nil {
			return config{}, fmt.Errorf("-login-config-file: %w", err)
		}
		if err := login.auth.Login.Validate(); err != nil {
			return config{}, fmt.Errorf("-login-config-file: %w", err)
		}
	}

	// Sessions. A mutation must come from the public URL's origin. Without its keys,
	// krm-foyer does not start: a key of its own making would end every session at
	// the next restart, and differ from any other replica's.
	keys, err := readFile(sessionKeysFile)
	if err != nil {
		return config{}, fmt.Errorf("reading the session keys: %w", err)
	}
	login.sessions = session.Config{Origin: publicURL, AbsoluteTimeout: absolute}
	if login.sessions.Keys, err = session.ParseKeys(keys); err != nil {
		return config{}, fmt.Errorf("-session-keys-file: %w", err)
	}
	if absolute <= 0 {
		return config{}, fmt.Errorf("-session-absolute-timeout must be positive, got %v", absolute)
	}

	// Where open sessions are recorded.
	if login.store, err = valkey.config(readFile); err != nil {
		return config{}, err
	}

	// Where API servers ask about tokens.
	if webhook != (webhookConfig{}) {
		if webhook.listen == "" || webhook.tlsCert == "" || webhook.tlsKey == "" || webhook.clientCA == "" {
			return config{}, errors.New("-webhook-listen, -webhook-tls-cert-file, -webhook-tls-key-file and -webhook-client-ca-file go together")
		}
		if login.store == nil {
			return config{}, errors.New("-webhook-listen needs -valkey-address: without it nobody knows which tokens were ended")
		}
		if webhook.listen == cfg.listen || webhook.listen == cfg.metricsListen {
			return config{}, errors.New("-webhook-listen needs an address of its own")
		}
		if tokenLifetime < time.Minute {
			return config{}, fmt.Errorf("-webhook-token-lifetime must be a minute at least, got %v", tokenLifetime)
		}
		cfg.webhook = &webhook
		login.sessions.TokenLifetime, login.store.TokenLifetime = tokenLifetime, tokenLifetime
	}

	// The bounds every request through the API half is held to.
	if checkEvery <= 0 {
		return config{}, fmt.Errorf("-session-check-interval must be positive, got %v", checkEvery)
	}
	login.gate.SessionCheckInterval = checkEvery
	if maxDuration <= 0 {
		return config{}, fmt.Errorf("-max-response-duration must be positive, got %v", maxDuration)
	}
	login.gate.MaxResponseDuration = maxDuration
	if perSession <= 0 || inAll <= 0 {
		return config{}, fmt.Errorf("-max-session-concurrent-requests and -max-concurrent-requests must be positive, got %d and %d", perSession, inAll)
	}
	login.gate.MaxSessionConcurrentRequests, login.gate.MaxConcurrentRequests = perSession, inAll
	if sessionStreams <= 0 || allStreams <= 0 {
		return config{}, fmt.Errorf("-max-session-streams and -max-streams must be positive, got %d and %d", sessionStreams, allStreams)
	}
	login.gate.MaxSessionStreams, login.gate.MaxStreams = sessionStreams, allStreams
	if perSecond <= 0 || burst <= 0 {
		return config{}, fmt.Errorf("-session-request-rate and -session-request-burst must be positive, got %v and %d", perSecond, burst)
	}
	login.gate.SessionRequestRate, login.gate.SessionRequestBurst = perSecond, burst
	if streamWrites <= 0 {
		return config{}, fmt.Errorf("-stream-write-timeout must be positive, got %v", streamWrites)
	}
	login.streamWrites = streamWrites

	// Open answers are asked about again.
	if recheckEvery < 0 {
		return config{}, fmt.Errorf("-recheck-interval must not be negative, got %v", recheckEvery)
	}
	if recheckEvery > 0 && (decisionTTL <= 0 || decisionTTL > recheckEvery) {
		return config{}, fmt.Errorf("-recheck-decision-ttl must be positive and no longer than -recheck-interval; got %v and %v", decisionTTL, recheckEvery)
	}
	login.recheck = recheck.Config{Interval: recheckEvery, DecisionTTL: decisionTTL}

	// Who changes access can have them asked about now.
	if calls != (callsConfig{}) {
		if calls.listen == "" || calls.tlsCert == "" || calls.tlsKey == "" || calls.clientCA == "" {
			return config{}, errors.New("-recheck-listen, -recheck-tls-cert-file, -recheck-tls-key-file and -recheck-client-ca-file go together")
		}
		if calls.listen == cfg.listen || calls.listen == cfg.metricsListen || calls.listen == webhook.listen {
			return config{}, errors.New("-recheck-listen needs an address of its own")
		}
		if recheckEvery == 0 {
			return config{}, errors.New("-recheck-interval must be positive with -recheck-listen: a call can get lost, and the interval is what holds")
		}
		if webhook.clientCA != "" {
			shared, err := shareCA(calls.clientCA, webhook.clientCA, readFile)
			if err != nil {
				return config{}, err
			}
			if shared {
				return config{}, errors.New("-recheck-client-ca-file and -webhook-client-ca-file have a CA in common: " +
					"then a certificate for the one also opens the other")
			}
		}
		cfg.calls = &calls
	}

	// The API proxy.
	if maxBytes <= 0 {
		return config{}, fmt.Errorf("-max-response-bytes must be positive, got %d", maxBytes)
	}
	login.kubernetes.MaxResponseBytes = maxBytes
	if login.kubernetes.API, err = kubeapi.New(kubeapi.Config{Path: apiPath, Server: apiServer, NamePattern: clusterNames}); err != nil {
		return config{}, fmt.Errorf("-api-path, -kubernetes-server and -cluster-name-pattern: %w", err)
	}
	if apiServerCA != "" {
		login.kubernetes.RootCAs = x509.NewCertPool()
		if err := appendCAs(login.kubernetes.RootCAs, apiServerCA, readFile); err != nil {
			return config{}, err
		}
	}

	// Shared watches, for the resources named: off unless both flags are given.
	if (sharedResources == "" && sharedNamespaced == "") != (sharedToken == "") {
		return config{}, errors.New("-shared-watch-resources or -shared-watch-namespaced-resources, and -shared-watch-token-file, go together")
	}
	if sharedToken != "" {
		resources, err := stream.ParseResources(sharedResources)
		if err != nil {
			return config{}, fmt.Errorf("-shared-watch-resources: %w", err)
		}
		namespaced, err := stream.ParseNamespacedResources(sharedNamespaced)
		if err != nil {
			return config{}, fmt.Errorf("-shared-watch-namespaced-resources: %w", err)
		}
		if len(resources)+len(namespaced) == 0 {
			return config{}, errors.New("the -shared-watch flags name no resource")
		}
		for _, nr := range namespaced {
			for _, gr := range resources {
				if gr.Group == nr.Group && gr.Resource == nr.Resource {
					return config{}, fmt.Errorf("%s is in -shared-watch-resources and -shared-watch-namespaced-resources: name it once", nr.Resource)
				}
			}
		}
		if sharedQPS <= 0 {
			return config{}, fmt.Errorf("-shared-watch-qps must be positive, got %v", sharedQPS)
		}
		if login.kubernetes.API.Several() {
			return config{}, errors.New("the -shared-watch flags need one API server, not {cluster} in -kubernetes-server: " +
				"a shared watch is opened with one identity, at one API server")
		}
		if recheckEvery == 0 {
			return config{}, errors.New("-recheck-interval must be positive with shared watches: " +
				"their users would keep what they may no longer read")
		}
		login.shared = &stream.SharedConfig{TokenFile: sharedToken, Resources: resources, NamespacedResources: namespaced,
			QPS: float32(sharedQPS)}
	}
	cfg.login = login
	return cfg, nil
}

// DefaultTokenLifetime is the -webhook-token-lifetime when none is given: what Dex gives an ID
// token by default, and longer than most issuers do.
const DefaultTokenLifetime = 24 * time.Hour

// valkeyFlags are the -valkey flags as they were given.
type valkeyFlags struct {
	address, username, passwordFile, keyPrefix, caFile string
	tls                                                bool
}

// config is the session store the flags describe, or nil without an address.
func (v valkeyFlags) config(readFile func(string) ([]byte, error)) (*sessionstore.Config, error) {
	if v.address == "" {
		if v.username != "" || v.passwordFile != "" || v.caFile != "" {
			return nil, errors.New("-valkey-username, -valkey-password-file and -valkey-ca-file need -valkey-address")
		}
		return nil, nil
	}
	host, port, err := net.SplitHostPort(v.address)
	if n, portErr := strconv.ParseUint(port, 10, 16); err != nil || host == "" || portErr != nil || n == 0 {
		return nil, fmt.Errorf("-valkey-address must be a host and a port, such as valkey.valkey.svc:6379, got %q", v.address)
	}
	// A Valkey without a password would let every pod that reaches it end sessions.
	if v.passwordFile == "" {
		return nil, errors.New("-valkey-address needs -valkey-password-file")
	}
	password, err := readFile(v.passwordFile)
	if err != nil {
		return nil, fmt.Errorf("reading the Valkey password: %w", err)
	}
	cfg := &sessionstore.Config{Address: v.address, Username: v.username, KeyPrefix: v.keyPrefix,
		Password: strings.TrimRight(string(password), "\r\n")}
	if cfg.Password == "" {
		return nil, errors.New("the Valkey password file is empty")
	}
	if !v.tls {
		if v.caFile != "" {
			return nil, errors.New("-valkey-ca-file is of no use with -valkey-tls=false")
		}
		return cfg, nil
	}
	cfg.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}
	if v.caFile != "" {
		cfg.TLS.RootCAs = x509.NewCertPool()
		if err := appendCAs(cfg.TLS.RootCAs, v.caFile, readFile); err != nil {
			return nil, err
		}
	}
	return cfg, nil
}

// shareCA reports whether two files have a CA certificate in common, by its key.
func shareCA(one, other string, readFile func(string) ([]byte, error)) (bool, error) {
	keys := map[string]bool{}
	for i, file := range []string{one, other} {
		text, err := readFile(file)
		if err != nil {
			return false, fmt.Errorf("reading CA certificates: %w", err)
		}
		for block, rest := pem.Decode(text); block != nil; block, rest = pem.Decode(rest) {
			cert, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				continue // it signs nothing for anybody: a pool skips it too
			}
			if key := string(cert.RawSubjectPublicKeyInfo); i == 0 {
				keys[key] = true
			} else if keys[key] {
				return true, nil
			}
		}
	}
	return false, nil
}

func appendCAs(pool *x509.CertPool, file string, readFile func(string) ([]byte, error)) error {
	text, err := readFile(file)
	if err != nil {
		return fmt.Errorf("reading CA certificates: %w", err)
	}
	if !pool.AppendCertsFromPEM(text) {
		return fmt.Errorf("no PEM certificates in %s", file)
	}
	return nil
}

// service is krm-foyer, built from its configuration.
type service struct {
	// handler serves every route of the origin.
	handler http.Handler
	// discover finds the issuer, in the background.
	discover func(context.Context)
	// sessions has work in the background (Run), and some to finish at the end (Finish).
	// Nil without login.
	sessions *session.Manager
	// calls takes calls to check what is open now, and has work in the background. Nil if
	// nobody can call.
	calls *checknow.Service
}

// build builds the service that cfg describes, recording into m.
func build(cfg config, logger *slog.Logger, m *metrics.Metrics) (*service, error) {
	if cfg.login == nil {
		return &service{handler: server.New(server.Config{Version: version}), discover: func(context.Context) {}}, nil
	}
	l := *cfg.login
	var store *sessionstore.Store
	if l.store != nil {
		cfg := *l.store
		cfg.Sealer = l.sessions.Keys.For(session.SessionRecord)
		var err error
		if store, err = sessionstore.New(cfg); err != nil {
			return nil, fmt.Errorf("the session store: %w", err)
		}
		l.sessions.Store = store
	}
	l.sessions.Metrics, l.sessions.Logger = m, logger
	sessions, err := session.New(l.sessions)
	if err != nil {
		return nil, err
	}
	l.auth.Sessions, l.auth.Logger = sessions, logger
	l.auth.Keys, l.auth.Metrics = l.sessions.Keys, m
	login, err := auth.New(l.auth)
	if err != nil {
		return nil, err
	}
	// Login is the API half's only credential source for what a user does: there is no
	// other way to give krm-foyer a token, and no service-account fallback. Shared
	// watches, when configured, hold an identity of their own for the watches alone,
	// and ask the API server about every user who reads them.
	l.gate.Credentials, l.gate.Logger, l.gate.Metrics = login, logger, m
	g, err := gate.New(l.gate)
	if err != nil {
		return nil, err
	}
	l.recheck.RootCAs, l.recheck.Logger, l.recheck.Metrics = l.kubernetes.RootCAs, logger, m
	var streams *stream.Streams
	if cfg.calls != nil {
		// Once there is something open, so are they.
		l.recheck.WhoIs = func(ctx context.Context, cluster kubeapi.Cluster, cred gate.Credential) (string, error) {
			return streams.Username(ctx, cluster, cred)
		}
	}
	again, err := recheck.New(l.recheck)
	if err != nil {
		return nil, err
	}
	l.kubernetes.Gate, l.kubernetes.Recheck = g, again
	api, err := proxy.New(l.kubernetes)
	if err != nil {
		return nil, err
	}
	streams, err = stream.New(stream.Config{
		API: l.kubernetes.API, RootCAs: l.kubernetes.RootCAs, Gate: g, Recheck: again, Shared: l.shared,
		WriteTimeout: l.streamWrites,
	})
	if err != nil {
		return nil, err
	}
	may, err := access.New(access.Config{API: l.kubernetes.API, RootCAs: l.kubernetes.RootCAs, Gate: g})
	if err != nil {
		return nil, err
	}
	routes := server.New(server.Config{
		Version: version, API: l.kubernetes.API, Access: may, Kubernetes: api, Stream: streams, WhoAmI: streams.WhoAmI(),
		Check: login.Check(l.kubernetes.API, streams.Identify), Auth: login.Handler(),
		WaitingFor: func() string {
			switch {
			case !login.Ready():
				return "the OIDC issuer"
			case !sessions.Ready():
				return "the session store"
			}
			return ""
		},
	})
	foyer := &service{handler: routes, discover: login.Run, sessions: sessions}
	if cfg.calls != nil {
		calls := checknow.Config{API: l.kubernetes.API, Checks: again, Logger: logger, Metrics: m}
		if store != nil {
			calls.Channel, calls.Sealer = store.Channel("recheck"), l.sessions.Keys.For(session.RecheckMessage)
		}
		if foyer.calls, err = checknow.New(calls); err != nil {
			return nil, err
		}
	}
	return foyer, nil
}

func run(cfg config, logger *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	m := metrics.New()
	foyer, err := build(cfg, logger, m)
	if err != nil {
		return err
	}
	srv, endRequests := newServer(cfg.listen, foyer.handler, logger)
	srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.tlsCert != "" {
		// Before anything listens: with no certificate to fall back on, a bad one stops
		// krm-foyer.
		cert, err := servingcert.New(servingcert.Config{CertFile: cfg.tlsCert, KeyFile: cfg.tlsKey, Logger: logger, Expires: m.TLSCertificateExpiry})
		if err != nil {
			return err
		}
		srv.TLSConfig.GetCertificate = cert.GetCertificate
		go cert.Run(ctx)
	}
	var webhookSrv *http.Server
	if cfg.webhook != nil {
		cert, err := servingcert.New(servingcert.Config{CertFile: cfg.webhook.tlsCert, KeyFile: cfg.webhook.tlsKey,
			Logger: logger, Expires: m.WebhookCertificateExpiry})
		if err != nil {
			return fmt.Errorf("the token webhook: %w", err)
		}
		webhookSrv, err = tokenwebhook.NewServer(tokenwebhook.ServerConfig{
			Address: cfg.webhook.listen, Certificate: cert.GetCertificate, ClientCAFile: cfg.webhook.clientCA, Logger: logger,
			Handler: tokenwebhook.New(tokenwebhook.Config{Tokens: foyer.sessions, Logger: logger, Metrics: m}),
		})
		if err != nil {
			return fmt.Errorf("the token webhook: %w", err)
		}
		go cert.Run(ctx)
	}
	var callsSrv *http.Server
	if cfg.calls != nil {
		cert, err := servingcert.New(servingcert.Config{CertFile: cfg.calls.tlsCert, KeyFile: cfg.calls.tlsKey,
			Logger: logger, Expires: m.RecheckCertificateExpiry})
		if err != nil {
			return fmt.Errorf("the calls to check now: %w", err)
		}
		// A listener of its own, with its own client CA: an API server that may ask about tokens
		// has no business here, and the other way round.
		callsSrv, err = tokenwebhook.NewServer(tokenwebhook.ServerConfig{
			Address: cfg.calls.listen, Certificate: cert.GetCertificate, ClientCAFile: cfg.calls.clientCA, Logger: logger,
			Handler: foyer.calls,
		})
		if err != nil {
			return fmt.Errorf("the calls to check now: %w", err)
		}
		go cert.Run(ctx)
	}
	go foyer.discover(ctx)
	if foyer.sessions != nil {
		// Not until ctx ends: requests are still served for a while after that.
		background, cancel := context.WithCancel(context.Background())
		defer cancel()
		go foyer.sessions.Run(background)
		if foyer.calls != nil {
			go foyer.calls.Run(background)
		}
	}

	// Either listener failing stops krm-foyer: running without the metrics it was
	// configured to serve would hide that they are missing.
	errs := make(chan error, 4)

	// Metrics have a listener of their own, never the origin, where any page could
	// read them. Plain HTTP: what they say is counts, and the deployment keeps the
	// port to the monitoring system (docs/bounds.md, "Metrics").
	var metricsSrv *http.Server
	if cfg.metricsListen != "" {
		metricsSrv = &http.Server{
			Addr:              cfg.metricsListen,
			Handler:           metricsHandler(m),
			ReadHeaderTimeout: 10 * time.Second,
			ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
		}
		go func() {
			if err := metricsSrv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				errs <- fmt.Errorf("metrics listener: %w", err)
			}
		}()
	}

	if webhookSrv != nil {
		go func() {
			if err := listenAndServe(webhookSrv, true); !errors.Is(err, http.ErrServerClosed) {
				errs <- fmt.Errorf("the token webhook: %w", err)
			}
		}()
	}

	if callsSrv != nil {
		go func() {
			if err := listenAndServe(callsSrv, true); !errors.Is(err, http.ErrServerClosed) {
				errs <- fmt.Errorf("the calls to check now: %w", err)
			}
		}()
	}

	go func() {
		logger.Info("krm-foyer listening", "addr", cfg.listen, "version", version,
			"tls", cfg.tlsCert != "", "login", cfg.login != nil, "token_webhook", cfg.webhook != nil, "recheck_calls", cfg.calls != nil)
		errs <- listenAndServe(srv, cfg.tlsCert != "")
	}()

	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
	}

	// Kubernetes sends SIGTERM and waits terminationGracePeriodSeconds (30s by
	// default) before killing the pod, so stop well inside that.
	stopBy, cancel := context.WithTimeout(context.Background(), shutdownDrain+shutdownTimeout)
	defer cancel()
	if webhookSrv != nil {
		// At once: an API server holds one connection, and goes to another pod when this one says
		// that it ends. What it has asked is still answered.
		go func() { _ = webhookSrv.Shutdown(stopBy) }()
	}
	if callsSrv != nil {
		// At once too: a caller goes to another pod, which tells the others.
		go func() { _ = callsSrv.Shutdown(stopBy) }()
	}
	shutdown(srv, endRequests, shutdownDrain, shutdownTimeout, logger)
	if foyer.sessions != nil {
		// Only now: until its last request was answered, this pod could still handle a
		// logout. What the session store does not know of by then, it never hears.
		foyer.sessions.Finish(stopBy)
	}
	if metricsSrv != nil {
		// Last, so that they show what happens until here.
		_ = metricsSrv.Shutdown(stopBy)
	}
	if err := <-errs; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// How krm-foyer stops: requests in flight get shutdownDrain to finish by
// themselves. Streams never do, so then every request still open is ended, and
// whatever remains at shutdownTimeout is cut.
const (
	shutdownDrain   = 5 * time.Second
	shutdownTimeout = 20 * time.Second
)

// newServer serves h on addr. endRequests ends the context of every request it
// serves, the streams too, which otherwise stay open until the browser leaves.
func newServer(addr string, h http.Handler, logger *slog.Logger) (srv *http.Server, endRequests context.CancelFunc) {
	requests, endRequests := context.WithCancel(context.Background())
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		// A keep-alive connection with no request on it is closed after this.
		IdleTimeout: 2 * time.Minute,
		BaseContext: func(net.Listener) context.Context { return requests },
		ErrorLog:    slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}, endRequests
}

// listenAndServe is srv's own, or ListenAndServeTLS with the certificate that srv has, on connections
// that end with a FIN.
func listenAndServe(srv *http.Server, withTLS bool) error {
	ln, err := listen(srv.Addr)
	if err != nil {
		return err
	}
	if withTLS {
		return srv.ServeTLS(ln, "", "")
	}
	return srv.Serve(ln)
}

// listen listens on addr, for connections that end with a FIN.
func listen(addr string) (net.Listener, error) {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", addr)
	if err != nil {
		return nil, err
	}
	return finListener{ln}, nil
}

type finListener struct{ net.Listener }

func (l finListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if tcp, ok := conn.(*net.TCPConn); ok {
		return finConn{tcp}, err
	}
	return conn, err
}

// finConn sends a FIN before it closes. Closing alone sends a reset in its place when the
// client has sent something that was not read yet, such as a request that arrives just as
// its connection is closed. kube-proxy's NAT forgets a connection that had a FIN as soon as
// the client uses its port again. One that had only a reset it remembers for 10 seconds, and
// until then sends whatever comes from that port to this pod, also when the pod is gone.
type finConn struct{ *net.TCPConn }

func (c finConn) Close() error {
	_ = c.CloseWrite()
	return c.TCPConn.Close()
}

// shutdown stops srv: no new connections, drain for the requests in flight to
// finish, then endRequests for the streams, and a hard close at timeout.
func shutdown(srv *http.Server, endRequests context.CancelFunc, drain, timeout time.Duration, logger *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv.Shutdown(ctx) }()
	var err error
	select {
	case err = <-done:
	case <-time.After(drain):
		endRequests()
		err = <-done
	}
	endRequests()
	if err != nil {
		logger.Warn("requests were still open when krm-foyer stopped; closing them", "after", timeout)
		_ = srv.Close()
		return
	}
	logger.Info("krm-foyer shut down cleanly")
}

// metricsHandler serves /metrics and nothing else.
func metricsHandler(m *metrics.Metrics) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", m.Handler())
	return mux
}
