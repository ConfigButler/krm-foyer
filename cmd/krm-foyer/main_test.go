package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/ConfigButler/krm-foyer/internal/metrics"
	"github.com/ConfigButler/krm-foyer/internal/session"
	"github.com/ConfigButler/krm-foyer/internal/sessionstore"
)

// files is a fake file system for parseConfig.
func files(m map[string]string) func(string) ([]byte, error) {
	return func(name string) ([]byte, error) {
		if v, ok := m[name]; ok {
			return []byte(v), nil
		}
		return nil, fs.ErrNotExist
	}
}

var loginArgs = []string{
	"-public-url", "https://foyer.example.test", "-oidc-issuer", "https://dex.example.test",
	"-oidc-client-id", "krm-foyer", "-oidc-client-secret-file", "/secret",
	"-session-keys-file", "/keys", "-kubernetes-server", "https://kubernetes.default.svc",
}

// testSessionKeys is a session keys file with one key.
const testSessionKeys = "c2Vzc2lvbi1rZXktZm9yLWtybS1mb3llci10ZXN0cyE=\n" //nolint:gosec // a test key

func TestParseConfigWithoutLogin(t *testing.T) {
	cfg, err := parseConfig(nil, files(nil), io.Discard)
	if err != nil || cfg.login != nil || cfg.listen != ":8080" || cfg.metricsListen != ":9090" {
		t.Fatalf("%+v, %v", cfg, err)
	}
}

func TestParseConfigWithLogin(t *testing.T) {
	cfg, err := parseConfig(append(loginArgs, "-oidc-scopes", "openid, email,groups"),
		files(map[string]string{"/secret": "s3cret\n", "/keys": testSessionKeys}), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	l := cfg.login
	if l == nil || l.auth.ClientSecret != "s3cret" || serverOf(t, cfg, "") != "https://kubernetes.default.svc" ||
		strings.Join(l.auth.Scopes, " ") != "openid email groups" || l.sessions.Origin != "https://foyer.example.test" ||
		l.sessions.Keys == nil || l.sessions.AbsoluteTimeout != 8*time.Hour ||
		l.gate.SessionCheckInterval != 5*time.Second || l.gate.MaxResponseDuration != 30*time.Minute ||
		l.gate.MaxSessionConcurrentRequests != 64 || l.gate.MaxConcurrentRequests != 2000 ||
		l.gate.MaxSessionStreams != 32 || l.gate.MaxStreams != 2000 ||
		l.gate.SessionRequestRate != 20 || l.gate.SessionRequestBurst != 100 ||
		l.kubernetes.MaxResponseBytes != 32<<20 || l.streamWrites != 10*time.Second ||
		l.recheck.Interval != 30*time.Second || l.recheck.DecisionTTL != 10*time.Second {
		t.Fatalf("%+v", l)
	}
}

// The login configuration is optional, and read from its file when given.
func TestParseConfigLogin(t *testing.T) {
	cfg, err := parseConfig(loginArgs, files(map[string]string{"/secret": "s", "/keys": testSessionKeys}), io.Discard)
	if err != nil || cfg.login.auth.Login.AuthorizationParameters != nil {
		t.Fatalf("without the flag: %+v, %v", cfg.login.auth.Login, err)
	}
	cfg, err = parseConfig(append(loginArgs, "-login-config-file", "/login"), files(map[string]string{
		"/secret": "s", "/keys": testSessionKeys,
		"/login": `{"authorizationParameters":{"connector_id":{"default":"audience","allowFromRequest":true}},` +
			`"sessionClaims":{"connector":"/federated_claims/connector_id"}}`,
	}), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if l := cfg.login.auth.Login; l.AuthorizationParameters["connector_id"].Default != "audience" ||
		l.SessionClaims.Connector != "/federated_claims/connector_id" {
		t.Fatalf("%+v", l)
	}
}

// The flags that name a Valkey, in files that are as good as real.
var valkeyArgs = append(slices.Clone(loginArgs), "-valkey-address", "valkey.test:6379", "-valkey-password-file", "/password")

// Without an address there is no session store. With one, TLS is on, and checks the name
// that was given, unless it is turned off by name.
func TestParseConfigValkey(t *testing.T) {
	srv := httptest.NewTLSServer(nil)
	srv.Close()
	secret := files(map[string]string{"/secret": "s", "/keys": testSessionKeys, "/password": "right-secret\n",
		"/ca": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))})
	parse := func(args ...string) *sessionstore.Config {
		t.Helper()
		cfg, err := parseConfig(args, secret, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return cfg.login.store
	}
	if s := parse(loginArgs...); s != nil {
		t.Fatalf("without the flags: a store at %s", s.Address)
	}
	s := parse(valkeyArgs...)
	if s == nil || s.Address != "valkey.test:6379" || s.Username != "" || s.Password != "right-secret" || s.KeyPrefix != "krm-foyer" {
		t.Fatal("not the store that the flags name")
	}
	if c := s.TLS; c == nil || c.ServerName != "valkey.test" || c.InsecureSkipVerify || c.RootCAs != nil || c.MinVersion != tls.VersionTLS12 {
		t.Fatalf("TLS %+v, want the name checked, by the system's CAs", c)
	}
	s = parse(append(slices.Clone(valkeyArgs), "-valkey-username", "foyer", "-valkey-key-prefix", "app", "-valkey-ca-file", "/ca")...)
	if s.Username != "foyer" || s.KeyPrefix != "app" || s.TLS.RootCAs == nil || s.TLS.InsecureSkipVerify {
		t.Fatal("not the store that the flags name")
	}
	if s = parse(append(slices.Clone(valkeyArgs), "-valkey-tls=false")...); s.TLS != nil {
		t.Fatal("TLS, though it was turned off")
	}
}

// API servers can ask about tokens only where they are told to, and with all that it takes.
func TestParseConfigWebhook(t *testing.T) {
	secret := files(map[string]string{"/secret": "s", "/keys": testSessionKeys, "/password": "right-secret"})
	flags := []string{"-webhook-listen", ":8444", "-webhook-tls-cert-file", "/cert", "-webhook-tls-key-file", "/key", "-webhook-client-ca-file", "/clients"}
	parse := func(base []string, args ...string) (config, error) {
		return parseConfig(append(append(slices.Clone(base), "-valkey-tls=false"), args...), secret, io.Discard)
	}
	cfg, err := parse(valkeyArgs)
	if err != nil || cfg.webhook != nil || cfg.login.sessions.TokenLifetime != 0 || cfg.login.store.TokenLifetime != 0 {
		t.Fatalf("without the flags: %+v, %v", cfg.webhook, err)
	}
	cfg, err = parse(valkeyArgs, flags...)
	if err != nil || cfg.webhook == nil || *cfg.webhook != (webhookConfig{":8444", "/cert", "/key", "/clients"}) ||
		cfg.login.sessions.TokenLifetime != 24*time.Hour || cfg.login.store.TokenLifetime != 24*time.Hour {
		t.Fatalf("with them: %+v, %v", cfg.webhook, err)
	}
	cfg, err = parse(valkeyArgs, append(slices.Clone(flags), "-webhook-token-lifetime", "1h")...)
	if err != nil || cfg.login.sessions.TokenLifetime != time.Hour || cfg.login.store.TokenLifetime != time.Hour {
		t.Fatalf("with a lifetime: %v", err)
	}
	refused := func(what, says string, base []string, args ...string) {
		t.Helper()
		if _, err := parse(base, args...); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: %v, want an error with %q", what, err, says)
		}
	}
	refused("no session store", "-valkey-address", loginArgs, flags...)
	for i := 0; i < len(flags); i += 2 {
		refused("without "+flags[i], "go together", valkeyArgs, slices.Delete(slices.Clone(flags), i, i+2)...)
	}
	refused("the browsers' address", "of its own", valkeyArgs, append(slices.Clone(flags), "-listen", ":8444")...)
	refused("the metrics' address", "of its own", valkeyArgs, append(slices.Clone(flags), "-metrics-listen", ":8444")...)
	refused("no lifetime", "-webhook-token-lifetime", valkeyArgs, append(slices.Clone(flags), "-webhook-token-lifetime", "0")...)
	if _, err := parseConfig(flags, secret, io.Discard); err == nil || !strings.Contains(err.Error(), "sign-in flags") {
		t.Errorf("without signing in: %v", err)
	}
}

func TestParseConfigCalls(t *testing.T) {
	apiServers, operators := newCA(t), newCA(t)
	secret := files(map[string]string{"/secret": "s", "/keys": testSessionKeys, "/password": "right-secret",
		"/api-servers": apiServers.pem(), "/operators": operators.pem(), "/both": operators.pem() + apiServers.pem()})
	flags := []string{"-recheck-listen", ":8445", "-recheck-tls-cert-file", "/cert", "-recheck-tls-key-file", "/key", "-recheck-client-ca-file", "/operators"}
	webhook := slices.Concat(valkeyArgs, []string{"-valkey-tls=false", "-webhook-listen", ":8444", "-webhook-tls-cert-file", "/cert",
		"-webhook-tls-key-file", "/key", "-webhook-client-ca-file", "/api-servers"})
	parse := func(base []string, args ...string) (config, error) {
		return parseConfig(slices.Concat(base, args), secret, io.Discard)
	}
	if cfg, err := parse(loginArgs); err != nil || cfg.calls != nil {
		t.Fatalf("without the flags: %+v, %v", cfg.calls, err)
	}
	for name, base := range map[string][]string{"alone": loginArgs, "beside the webhook": webhook} {
		if cfg, err := parse(base, flags...); err != nil || cfg.calls == nil || *cfg.calls != (callsConfig{":8445", "/cert", "/key", "/operators"}) {
			t.Errorf("%s: %+v, %v", name, cfg.calls, err)
		}
	}
	refused := func(what, says string, base []string, args ...string) {
		t.Helper()
		if _, err := parse(base, args...); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: %v, want an error with %q", what, err, says)
		}
	}
	for i := 0; i < len(flags); i += 2 {
		refused("without "+flags[i], "go together", loginArgs, slices.Delete(slices.Clone(flags), i, i+2)...)
	}
	refused("the browsers' address", "of its own", loginArgs, append(slices.Clone(flags), "-listen", ":8445")...)
	refused("the metrics' address", "of its own", loginArgs, append(slices.Clone(flags), "-metrics-listen", ":8445")...)
	refused("the webhook's address", "of its own", webhook, append(slices.Clone(flags), "-recheck-listen", ":8444")...)
	refused("the webhook's CA", "in common", webhook, append(slices.Clone(flags), "-recheck-client-ca-file", "/api-servers")...)
	refused("the webhook's CA among others", "in common", webhook, append(slices.Clone(flags), "-recheck-client-ca-file", "/both")...)
	refused("no interval", "-recheck-interval", loginArgs, append(slices.Clone(flags), "-recheck-interval", "0")...)
	refused("no signing in", "sign-in flags", nil, flags...)
}

// Shared watches are off unless asked for, and take the resources and the token
// file they are given, with the request rate's default.
func TestParseConfigSharedWatches(t *testing.T) {
	secret := files(map[string]string{"/secret": "s3cret", "/keys": testSessionKeys})
	cfg, err := parseConfig(loginArgs, secret, io.Discard)
	if err != nil || cfg.login.shared != nil {
		t.Fatalf("without the flags: %+v, %v; want no shared watches", cfg.login.shared, err)
	}
	cfg, err = parseConfig(append(loginArgs, "-shared-watch-resources", "notes.hello.krm-foyer.example, configmaps",
		"-shared-watch-token-file", "/token"), secret, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	sh := cfg.login.shared
	if sh == nil || sh.TokenFile != "/token" || len(sh.Resources) != 2 ||
		sh.Resources[0].Group != "hello.krm-foyer.example" || sh.Resources[0].Resource != "notes" ||
		sh.Resources[1].Group != "" || sh.Resources[1].Resource != "configmaps" ||
		sh.QPS != 100 {
		t.Fatalf("%+v", sh)
	}

	// Namespaced alone is enough, and gathers a resource's namespaces.
	cfg, err = parseConfig(append(loginArgs, "-shared-watch-namespaced-resources",
		"voter/rolebindings.rbac.authorization.k8s.io,team/rolebindings.rbac.authorization.k8s.io",
		"-shared-watch-token-file", "/token"), secret, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	sh = cfg.login.shared
	if sh == nil || len(sh.Resources) != 0 || len(sh.NamespacedResources) != 1 ||
		sh.NamespacedResources[0].Group != "rbac.authorization.k8s.io" || sh.NamespacedResources[0].Resource != "rolebindings" ||
		sh.NamespacedResources[0].AllowAllNamespaces ||
		!slices.Equal(sh.NamespacedResources[0].Namespaces, []string{"voter", "team"}) {
		t.Fatalf("%+v", sh)
	}
}

// serverOf is the URL of the API server cfg reaches for a cluster.
func serverOf(t *testing.T, cfg config, cluster string) string {
	t.Helper()
	c, ok := cfg.login.kubernetes.API.Named(cluster)
	if !ok {
		t.Fatalf("no cluster is called %q", cluster)
	}
	return c.Server.String()
}

// The path of the API is /k8s unless one is given, and has the cluster when the API
// server's URL has.
func TestParseConfigAPIPath(t *testing.T) {
	const several = "https://clusters.example.com/clusters/{cluster}"
	secret := files(map[string]string{"/secret": "s", "/keys": testSessionKeys})
	for _, tc := range []struct {
		args                  []string
		path, cluster, server string
	}{
		{nil, "/k8s", "", "https://kubernetes.default.svc"},
		{[]string{"-api-path", "/data"}, "/data", "", "https://kubernetes.default.svc"},
		{[]string{"-kubernetes-server", several}, "/k8s/clusters/{cluster}", "team-a", "https://clusters.example.com/clusters/team-a"},
		{[]string{"-kubernetes-server", several, "-api-path", "/workspaces/{cluster}/data", "-cluster-name-pattern", "team-[a-z0-9-]+"},
			"/workspaces/{cluster}/data", "team-a", "https://clusters.example.com/clusters/team-a"},
	} {
		cfg, err := parseConfig(append(slices.Clone(loginArgs), tc.args...), secret, io.Discard)
		if err != nil {
			t.Fatalf("%q: %v", tc.args, err)
		}
		if got := cfg.login.kubernetes.API.Path(); got != tc.path || serverOf(t, cfg, tc.cluster) != tc.server {
			t.Errorf("%q: at %s to %s", tc.args, got, serverOf(t, cfg, tc.cluster))
		}
	}
}

// Rechecks are turned off with an interval of 0, whatever the decision lifetime is.
func TestParseConfigTurnsRechecksOff(t *testing.T) {
	cfg, err := parseConfig(append(loginArgs, "-recheck-interval", "0"), files(map[string]string{"/secret": "s", "/keys": testSessionKeys}), io.Discard)
	if err != nil || cfg.login.recheck.Interval != 0 {
		t.Fatalf("%+v, %v", cfg.login, err)
	}
}

// Sign-in and the proxy come together or not at all, and nothing half-configured
// starts.
func TestParseConfigRefuses(t *testing.T) {
	without := func(flag string) []string {
		var out []string
		for i := 0; i < len(loginArgs); i += 2 {
			if loginArgs[i] != flag {
				out = append(out, loginArgs[i], loginArgs[i+1])
			}
		}
		return out
	}
	secret := map[string]string{"/secret": "s3cret", "/keys": testSessionKeys}
	withPassword := map[string]string{"/secret": "s3cret", "/keys": testSessionKeys, "/password": "x"}
	for name, tc := range map[string]struct {
		args  []string
		files map[string]string
		want  string
	}{
		"no public URL":           {without("-public-url"), secret, "-public-url"},
		"no issuer":               {without("-oidc-issuer"), secret, "-oidc-issuer"},
		"no client ID":            {without("-oidc-client-id"), secret, "-oidc-client-id"},
		"no secret file":          {without("-oidc-client-secret-file"), secret, "-oidc-client-secret-file"},
		"no API server":           {without("-kubernetes-server"), secret, "-kubernetes-server"},
		"no session keys file":    {without("-session-keys-file"), secret, "-session-keys-file"},
		"session keys missing":    {loginArgs, map[string]string{"/secret": "s"}, "reading the session keys"},
		"session keys empty":      {loginArgs, map[string]string{"/secret": "s", "/keys": "\n"}, "no session key"},
		"a session key too short": {loginArgs, map[string]string{"/secret": "s", "/keys": "c2hvcnQ="}, "-session-keys-file: line 1"},
		"the idle timeout of 0.1": {append(loginArgs, "-session-idle-timeout", "1h"), secret, "session-idle-timeout"},
		"login config missing":    {append(loginArgs, "-login-config-file", "/login"), secret, "reading the login configuration"},
		"login config misspelt": {append(loginArgs, "-login-config-file", "/login"),
			map[string]string{"/secret": "s", "/keys": testSessionKeys, "/login": "authorizationParameter: {}"}, "-login-config-file"},
		"login config reserved": {append(loginArgs, "-login-config-file", "/login"),
			map[string]string{"/secret": "s", "/keys": testSessionKeys, "/login": "authorizationParameters: {state: {allowFromRequest: true}}"}, "krm-foyer's own"},
		"login config, bad pointer": {append(loginArgs, "-login-config-file", "/login"),
			map[string]string{"/secret": "s", "/keys": testSessionKeys, "/login": "sessionClaims: {groups: groups}"}, "sessionClaims.groups"},
		"login config without login": {[]string{"-login-config-file", "/login"}, nil, "need the sign-in flags"},
		"no session timeout":         {append(loginArgs, "-session-absolute-timeout", "0s"), secret, "-session-absolute-timeout"},
		"secret file missing":        {loginArgs, nil, "client secret"},
		"secret file empty":          {loginArgs, map[string]string{"/secret": "\n", "/keys": testSessionKeys}, "empty"},
		"only a cert":                {[]string{"-tls-cert-file", "/c"}, nil, "-tls-key-file"},
		"only a key":                 {[]string{"-tls-key-file", "/k"}, nil, "-tls-cert-file"},
		"CA without login":           {[]string{"-kubernetes-ca-file", "/ca"}, nil, "sign-in flags"},
		"CA not PEM":                 {append(loginArgs, "-kubernetes-ca-file", "/ca"), map[string]string{"/secret": "s", "/keys": testSessionKeys, "/ca": "nope"}, "no PEM"},
		"stray argument":             {[]string{"serve"}, nil, "unexpected"},
		"no session checks":          {append(loginArgs, "-session-check-interval", "0s"), secret, "-session-check-interval"},
		"no response duration":       {append(loginArgs, "-max-response-duration", "0s"), secret, "-max-response-duration"},
		"no concurrency":             {append(loginArgs, "-max-concurrent-requests", "0"), secret, "-max-concurrent-requests"},
		"no session concurrency":     {append(loginArgs, "-max-session-concurrent-requests", "-1"), secret, "-max-session-concurrent-requests"},
		"no session streams":         {append(loginArgs, "-max-session-streams", "0"), secret, "-max-session-streams"},
		"no streams":                 {append(loginArgs, "-max-streams", "-1"), secret, "-max-streams"},
		"no request rate":            {append(loginArgs, "-session-request-rate", "0"), secret, "-session-request-rate"},
		"no request burst":           {append(loginArgs, "-session-request-burst", "0"), secret, "-session-request-burst"},
		"shared without token":       {append(loginArgs, "-shared-watch-resources", "configmaps"), secret, "go together"},
		"shared token alone":         {append(loginArgs, "-shared-watch-token-file", "/token"), secret, "go together"},
		"shared resource bad":        {append(loginArgs, "-shared-watch-resources", "apps/deployments", "-shared-watch-token-file", "/token"), secret, "-shared-watch-resources"},
		"shared names none":          {append(loginArgs, "-shared-watch-resources", ",", "-shared-watch-token-file", "/token"), secret, "name no resource"},
		"namespaced without token":   {append(loginArgs, "-shared-watch-namespaced-resources", "voter/configmaps"), secret, "go together"},
		"namespaced bad":             {append(loginArgs, "-shared-watch-namespaced-resources", "configmaps", "-shared-watch-token-file", "/token"), secret, "-shared-watch-namespaced-resources"},
		"shared both ways": {append(loginArgs, "-shared-watch-resources", "configmaps", "-shared-watch-namespaced-resources", "voter/configmaps",
			"-shared-watch-token-file", "/token"), secret, "name it once"},
		"namespaced without login": {[]string{"-shared-watch-namespaced-resources", "voter/configmaps"}, nil, "need the sign-in flags"},
		"decisions outlive check":  {append(loginArgs, "-recheck-decision-ttl", "1m"), secret, "-recheck-decision-ttl"},
		"no decision lifetime":     {append(loginArgs, "-recheck-decision-ttl", "0s"), secret, "-recheck-decision-ttl"},
		"a negative recheck":       {append(loginArgs, "-recheck-interval", "-1s"), secret, "-recheck-interval"},
		"shared without rechecks": {append(loginArgs, "-shared-watch-resources", "configmaps", "-shared-watch-token-file", "/token",
			"-recheck-interval", "0"), secret, "-recheck-interval"},
		"cluster in the path alone":   {append(loginArgs, "-api-path", "/k8s/{cluster}"), secret, "{cluster}"},
		"cluster in the server alone": {append(loginArgs, "-api-path", "/k8s", "-kubernetes-server", "https://api.example/clusters/{cluster}"), secret, "{cluster}"},
		"an API path of ours":         {append(loginArgs, "-api-path", "/auth"), secret, "-api-path"},
		"names without clusters":      {append(loginArgs, "-cluster-name-pattern", "team-.*"), secret, "-cluster-name-pattern"},
		"a pattern that is none":      {append(loginArgs, "-kubernetes-server", "https://api.example/{cluster}", "-cluster-name-pattern", "("), secret, "-cluster-name-pattern"},
		"an API path without login":   {[]string{"-api-path", "/data"}, nil, "need the sign-in flags"},
		"a pattern without login":     {[]string{"-cluster-name-pattern", ".*"}, nil, "need the sign-in flags"},
		"an API server's password":    {append(loginArgs, "-kubernetes-server", "https://u:p@api.example"), secret, "user info"},
		"shared with several clusters": {append(loginArgs, "-kubernetes-server", "https://api.example/clusters/{cluster}",
			"-shared-watch-resources", "configmaps", "-shared-watch-token-file", "/token"), secret, "one API server"},
		"the shared recheck of 0.5":  {append(loginArgs, "-shared-watch-recheck-interval", "30s"), secret, "shared-watch-recheck-interval"},
		"the shared lifetime of 0.5": {append(loginArgs, "-shared-watch-decision-ttl", "10s"), secret, "shared-watch-decision-ttl"},
		"no stream write timeout":    {append(loginArgs, "-stream-write-timeout", "0s"), secret, "-stream-write-timeout"},
		"no shared QPS": {append(loginArgs, "-shared-watch-resources", "configmaps", "-shared-watch-token-file", "/token",
			"-shared-watch-qps", "0"), secret, "-shared-watch-qps"},
		"shared without login":        {[]string{"-shared-watch-resources", "configmaps"}, nil, "need the sign-in flags"},
		"no byte limit":               {append(loginArgs, "-max-response-bytes", "0"), secret, "-max-response-bytes"},
		"Valkey without a password":   {append(loginArgs, "-valkey-address", "valkey.test:6379"), secret, "needs -valkey-password-file"},
		"Valkey's password missing":   {valkeyArgs, secret, "reading the Valkey password"},
		"Valkey's password empty":     {valkeyArgs, map[string]string{"/secret": "s", "/keys": testSessionKeys, "/password": "\n"}, "password file is empty"},
		"Valkey without a port":       {append(loginArgs, "-valkey-address", "valkey.test", "-valkey-password-file", "/password"), secret, "a host and a port"},
		"Valkey at no such port":      {append(loginArgs, "-valkey-address", "valkey.test:99999", "-valkey-password-file", "/password"), secret, "a host and a port"},
		"Valkey without a host":       {append(loginArgs, "-valkey-address", ":6379", "-valkey-password-file", "/password"), secret, "a host and a port"},
		"a password without Valkey":   {append(loginArgs, "-valkey-password-file", "/password"), secret, "need -valkey-address"},
		"a user without Valkey":       {append(loginArgs, "-valkey-username", "foyer"), secret, "need -valkey-address"},
		"a CA without Valkey":         {append(loginArgs, "-valkey-ca-file", "/ca"), secret, "need -valkey-address"},
		"Valkey's CA missing":         {append(valkeyArgs, "-valkey-ca-file", "/ca"), withPassword, "reading CA certificates"},
		"Valkey's CA without TLS":     {append(valkeyArgs, "-valkey-ca-file", "/ca", "-valkey-tls=false"), withPassword, "of no use"},
		"Valkey without login":        {[]string{"-valkey-address", "valkey.test:6379", "-valkey-password-file", "/password"}, withPassword, "sign-in flags"},
		"Valkey's password in a flag": {append(loginArgs, "-valkey-password", "x"), secret, "valkey-password"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseConfig(tc.args, files(tc.files), io.Discard)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one naming %q", err, tc.want)
			}
		})
	}
}

// Without login there is no /k8s and no /auth: the start page and probes only.
func TestHandlerWithoutLogin(t *testing.T) {
	s, err := build(config{}, slog.New(slog.DiscardHandler), nil)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]int{"/": 200, "/healthz": 200, "/readyz": 200, "/auth/login": 404, "/k8s/api": 404} {
		w := httptest.NewRecorder()
		s.handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		if w.Code != want {
			t.Errorf("GET %s = %d, want %d", path, w.Code, want)
		}
	}
}

// With login configured, the binary's /k8s has one credential source, the session.
// Without one it answers 401 and the API server is never contacted, whatever the
// browser sends. The issuer here is unreachable, so the pod is not ready either.
func TestHandlerWithLoginNeedsASession(t *testing.T) {
	var reached atomic.Int32
	api := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
	t.Cleanup(api.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: api.Certificate().Raw})
	args := append([]string{}, loginArgs...)
	args[len(args)-1] = api.URL
	args = append(args, "-kubernetes-ca-file", "/ca", "-oidc-issuer", "https://127.0.0.1:1")
	cfg, err := parseConfig(args, files(map[string]string{"/secret": "s", "/keys": testSessionKeys, "/ca": string(ca)}), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	s, err := build(cfg, slog.New(slog.DiscardHandler), nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, header := range []http.Header{
		nil,
		{"Authorization": {"Bearer from-the-browser"}},
		{"Cookie": {"__Host-krm-foyer-session=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}},
		{"Impersonate-User": {"system:admin"}},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/k8s/api/v1/namespaces", nil)
		r.Header = header.Clone()
		if r.Header == nil {
			r.Header = http.Header{}
		}
		w := httptest.NewRecorder()
		s.handler.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("with %v: %d, want 401", header, w.Code)
		}
	}
	if n := reached.Load(); n != 0 {
		t.Fatalf("the API server was reached %d times without a session", n)
	}

	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("/readyz = %d before the issuer was discovered", w.Code)
	}
	w = httptest.NewRecorder()
	s.handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/auth/login", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("/auth/login = %d before the issuer was discovered", w.Code)
	}
}

// The 401 page's sign-in link is one login accepts: the proxy writes it, login
// checks it, and the two must agree on what a return path is.
func TestSignInLinkIsAcceptedByLogin(t *testing.T) {
	cfg, err := parseConfig(loginArgs, files(map[string]string{"/secret": "s", "/keys": testSessionKeys}), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	s, err := build(cfg, slog.New(slog.DiscardHandler), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{
		"/k8s/api/v1/namespaces",
		"/k8s/apis/apps/v1/namespaces/team-a/deployments?labelSelector=app%3Dweb&limit=10",
		"/k8s/api/v1/namespaces/team-a/pods/web-0/log?container=app&follow=true",
		"/_foyer/access?namespace=team-a&verb=get&resource=deployments.apps%2Fscale",
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
		r.Header.Set("Sec-Fetch-Dest", "document")
		w := httptest.NewRecorder()
		s.handler.ServeHTTP(w, r)
		body := w.Body.String()
		i := strings.Index(body, `href="/auth/login?`)
		if w.Code != http.StatusUnauthorized || i < 0 {
			t.Fatalf("%s: %d without a sign-in link:\n%s", target, w.Code, body)
		}
		link := body[i+len(`href="`):]
		link = strings.ReplaceAll(link[:strings.IndexByte(link, '"')], "&amp;", "&")

		w = httptest.NewRecorder()
		s.handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, link, nil))
		// Not yet discovered, so 503; a return path login refused would be 400.
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "issuer-unavailable") {
			t.Errorf("%s: login answered %d to its sign-in link %s", target, w.Code, link)
		}
	}
}

// The whole program with a session store, from start to end: it reaches the store by itself,
// says what it waits for, and a logout that the store could not be told of while it was down
// is written in the time that krm-foyer takes to stop.
func TestRunWithASessionStore(t *testing.T) {
	valkey := miniredis.RunT(t)
	addr := freeAddress(t)
	cfg, err := parseConfig(append(slices.Clone(loginArgs), "-oidc-issuer", "https://"+freeAddress(t), "-listen", addr, "-metrics-listen", "",
		"-valkey-address", valkey.Addr(), "-valkey-password-file", "/password", "-valkey-tls=false"),
		files(map[string]string{"/secret": "s", "/keys": testSessionKeys, "/password": "right-secret"}), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	valkey.RequireAuth("right-secret")

	// Another pod, where somebody signed in.
	keys, err := session.ParseKeys([]byte(testSessionKeys))
	if err != nil {
		t.Fatal(err)
	}
	store, err := sessionstore.New(sessionstore.Config{Address: valkey.Addr(), Password: "right-secret", KeyPrefix: "krm-foyer", Sealer: keys.For(session.SessionRecord)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	other, err := session.New(session.Config{Keys: keys, Origin: "https://foyer.example.test", AbsoluteTimeout: time.Hour, Store: store})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	if err := other.Start(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil), session.Session{
		Issuer: "https://dex.example.test", Subject: "alice", IDToken: "a.b.c", TokenExpiry: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	cookie := w.Result().Cookies()[0]
	held := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	held.AddCookie(&http.Cookie{Name: cookie.Name, Value: cookie.Value}) //nolint:gosec // a request cookie has no attributes
	s, err := other.Lookup(held)
	if err != nil {
		t.Fatal(err)
	}

	logs := &logBuffer{}
	stopped := make(chan error, 1)
	go func() { stopped <- run(cfg, slog.New(slog.NewTextHandler(logs, nil))) }()
	ask := func(method, path string) (int, string) {
		r, err := http.NewRequestWithContext(t.Context(), method, "http://"+addr+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.AddCookie(&http.Cookie{Name: cookie.Name, Value: cookie.Value}) //nolint:gosec // a request cookie has no attributes
		r.Header.Set("Origin", "https://foyer.example.test")
		r.Header.Set("X-Csrf-Token", s.CSRFToken)
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			return 0, err.Error()
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for start := time.Now(); !ok(); time.Sleep(10 * time.Millisecond) {
			if time.Since(start) > 10*time.Second {
				t.Fatalf("no %s:\n%s", what, logs)
			}
		}
	}
	waitFor("session store", func() bool { return strings.Contains(logs.String(), "the session store is usable") })
	waitFor("session", func() bool { code, _ := ask(http.MethodGet, "/auth/session"); return code == http.StatusOK })

	valkey.SetError("LOADING it is starting")
	if code, said := ask(http.MethodPost, "/auth/logout"); code != http.StatusAccepted {
		t.Fatalf("a logout while the store is down = %d %s, want 202", code, said)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil { // run catches it
		t.Fatal(err)
	}
	waitFor("end of the requests", func() bool { return strings.Contains(logs.String(), "shut down cleanly") })
	valkey.SetError("")
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if _, err := other.Lookup(held); !errors.Is(err, session.ErrNoSession) {
		t.Fatalf("at the other pod, after krm-foyer stopped: %v, want the session ended\n%s", err, logs)
	}
}

// Who changes access calls on a listener of its own, with a certificate of its own CA. Nobody gets
// in with none, or with one that opens the token webhook, and the origin does not know the path. The
// other way round, a caller cannot ask about tokens.
func TestRunTakesCalls(t *testing.T) {
	valkey, serving, operators, apiServers := miniredis.RunT(t), newCA(t), newCA(t), newCA(t)
	dir, origin, calls, webhook := t.TempDir(), freeAddress(t), freeAddress(t), freeAddress(t)
	file := func(name, content string) string {
		name = filepath.Join(dir, name)
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return name
	}
	cert, key := serving.issue(t, x509.ExtKeyUsageServerAuth)
	certFile, keyFile := file("tls.crt", cert), file("tls.key", key)
	cfg, err := parseConfig(slices.Concat(loginArgs, []string{"-oidc-issuer", "https://" + freeAddress(t), "-listen", origin, "-metrics-listen", "",
		"-valkey-address", valkey.Addr(), "-valkey-password-file", file("password", "right-secret"), "-valkey-tls=false",
		"-oidc-client-secret-file", file("secret", "s"), "-session-keys-file", file("keys", testSessionKeys),
		"-recheck-listen", calls, "-recheck-tls-cert-file", certFile, "-recheck-tls-key-file", keyFile, "-recheck-client-ca-file", file("operators", operators.pem()),
		"-webhook-listen", webhook, "-webhook-tls-cert-file", certFile, "-webhook-tls-key-file", keyFile, "-webhook-client-ca-file", file("api-servers", apiServers.pem()),
	}), os.ReadFile, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	valkey.RequireAuth("right-secret")
	logs, stopped := &logBuffer{}, make(chan error, 1)
	go func() { stopped <- run(cfg, slog.New(slog.NewTextHandler(logs, nil))) }()

	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(serving.pem()))
	post := func(url string, from *ca) (int, string) {
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: "foyer.test"}
		if from != nil {
			cert, key := from.issue(t, x509.ExtKeyUsageClientAuth)
			pair, err := tls.X509KeyPair([]byte(cert), []byte(key))
			if err != nil {
				t.Fatal(err)
			}
			tlsConfig.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &pair, nil }
		}
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(`{"user":"alice"}`))
		if err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: tlsConfig}}
		resp, err := client.Do(r)
		if err != nil {
			return 0, err.Error()
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, strings.TrimSpace(string(b))
	}
	const told = `{"thisPod":"checking","otherPods":"told"}`
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		code, said := post("https://"+calls+"/check", operators)
		if code == http.StatusOK && said == told {
			break
		}
		if time.Since(start) > 10*time.Second {
			t.Fatalf("a call = %d %s\n%s", code, said, logs)
		}
	}
	for name, tc := range map[string]struct {
		url  string
		from *ca
	}{
		"without a certificate":                  {"https://" + calls + "/check", nil},
		"with one of the API servers":            {"https://" + calls + "/check", apiServers},
		"with one of the CA that it serves with": {"https://" + calls + "/check", serving},
		"without TLS":                            {"http://" + calls + "/check", nil},
		"at the webhook, as a caller":            {"https://" + webhook + "/authorize", operators},
	} {
		if code, said := post(tc.url, tc.from); code == http.StatusOK {
			t.Errorf("%s: %d %s", name, code, said)
		}
	}
	if code, _ := post("http://"+origin+"/check", nil); code != http.StatusNotFound && code != http.StatusMethodNotAllowed {
		t.Errorf("the origin answers a call with %d", code)
	}
	if code, said := post("https://"+webhook+"/authorize", apiServers); code != http.StatusOK {
		t.Errorf("an API server gets %d %s from the webhook", code, said)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil { // run catches it
		t.Fatal(err)
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
}

// ca is a CA for certificates of a test.
type ca struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newCA(t *testing.T) *ca {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "a CA"}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageCertSign}
	raw, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(raw)
	if err != nil {
		t.Fatal(err)
	}
	return &ca{cert, key}
}

func (c *ca) pem() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.cert.Raw}))
}

// issue returns a certificate for usage and its key, as PEM.
func (c *ca) issue(t *testing.T, usage x509.ExtKeyUsage) (cert, key string) {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "one"}, DNSNames: []string{"foyer.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{usage}}
	raw, err := x509.CreateCertificate(rand.Reader, template, c.cert, private.Public(), c.key)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: raw})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: secret}))
}

// What a pod waits for is what /readyz says: first the issuer, then the session store.
func TestReadinessNamesTheSessionStore(t *testing.T) {
	issuer := httptest.NewUnstartedServer(nil)
	issuer.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		u := issuer.URL
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"issuer":"`+u+`","authorization_endpoint":"`+u+`/a","token_endpoint":"`+u+`/t","jwks_uri":"`+u+`/k","id_token_signing_alg_values_supported":["RS256"]}`)
	})
	issuer.StartTLS()
	t.Cleanup(issuer.Close)
	valkey := miniredis.RunT(t)
	valkey.RequireAuth("right-secret")
	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: issuer.Certificate().Raw}))
	cfg, err := parseConfig(append(slices.Clone(loginArgs), "-oidc-issuer", issuer.URL, "-oidc-ca-file", "/ca",
		"-valkey-address", valkey.Addr(), "-valkey-password-file", "/password", "-valkey-tls=false"),
		files(map[string]string{"/secret": "s", "/keys": testSessionKeys, "/password": "right-secret", "/ca": ca}), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	s, err := build(cfg, slog.New(slog.DiscardHandler), metrics.New())
	if err != nil {
		t.Fatal(err)
	}
	ready := func(want string) {
		t.Helper()
		var got string
		for start := time.Now(); time.Since(start) < 5*time.Second; time.Sleep(10 * time.Millisecond) {
			w := httptest.NewRecorder()
			s.handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil))
			if got = fmt.Sprintf("%d %s", w.Code, w.Body); strings.Contains(got, want) {
				return
			}
		}
		t.Fatalf("/readyz = %q, want %q", got, want)
	}
	ready("503 waiting for the OIDC issuer")
	go s.discover(t.Context())
	ready("503 waiting for the session store")
	go s.sessions.Run(t.Context())
	ready("200 ok")
	valkey.Close()
	time.Sleep(50 * time.Millisecond)
	ready("200 ok") // it never turns back
}

// freeAddress is one that nothing listened on a moment ago.
func freeAddress(t *testing.T) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().String()
}

// Metrics are served on their own listener and nowhere on the origin, where any page
// could read them, and an interruption in the wired binary is counted there.
func TestMetricsAreServedApartAndCount(t *testing.T) {
	cfg, err := parseConfig(loginArgs, files(map[string]string{"/secret": "s", "/keys": testSessionKeys}), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	m := metrics.New()
	s, err := build(cfg, slog.New(slog.DiscardHandler), m)
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/k8s/api/v1/namespaces", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("/k8s without a session = %d", w.Code)
	}
	for _, path := range []string{"/metrics", "/k8s/metrics", "/_foyer/metrics"} {
		w = httptest.NewRecorder()
		s.handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		if strings.Contains(w.Body.String(), "krm_foyer_") {
			t.Errorf("the origin serves metrics at %s", path)
		}
	}

	// A session and a login of another deployment's keys: both are refused, and counted. Of
	// the configured keys, neither is counted: those are the keys that both got.
	theirs, err := session.ParseKeys([]byte("b3RoZXItZGVwbG95bWVudHMta2V5LW5vdC1vdXJzLi4="))
	if err != nil {
		t.Fatal(err)
	}
	ours, err := session.ParseKeys([]byte(testSessionKeys))
	if err != nil {
		t.Fatal(err)
	}
	state := sha256.Sum256([]byte("state"))
	for name, purpose := range map[string]session.Purpose{
		session.CookieName: session.SessionCookie,
		"__Host-krm-foyer-login-" + base64.RawURLEncoding.EncodeToString(state[:12]): session.LoginCookie,
	} {
		for _, keys := range []*session.Keys{theirs, ours} {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/auth/callback?code=c&state=state", nil)
			if purpose == session.SessionCookie {
				r = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/k8s/api/v1/namespaces", nil)
			}
			r.AddCookie(&http.Cookie{Name: name, Value: base64.RawURLEncoding.EncodeToString(keys.For(purpose).Seal([]byte("{}"), name))}) //nolint:gosec // a request cookie has no attributes
			s.handler.ServeHTTP(httptest.NewRecorder(), r)
		}
	}

	mh := metricsHandler(m)
	w = httptest.NewRecorder()
	mh.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	for _, want := range []string{
		`krm_foyer_interruptions_total{reason="Unauthorized"} 3`,
		`krm_foyer_unknown_key_cookies_total{cookie="session"} 1`,
		`krm_foyer_unknown_key_cookies_total{cookie="login"} 1`,
	} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("metrics lack %q:\n%s", want, w.Body.String())
		}
	}
	w = httptest.NewRecorder()
	mh.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	if w.Code != http.StatusNotFound {
		t.Errorf("the metrics listener serves / with %d", w.Code)
	}
}

// A metrics listener that cannot start stops krm-foyer, rather than leaving it
// running without the metrics it was configured to serve.
func TestRunFailsWhenMetricsCannotListen(t *testing.T) {
	taken, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()
	done := make(chan error, 1)
	go func() {
		done <- run(config{listen: "127.0.0.1:0", metricsListen: taken.Addr().String()}, slog.New(slog.DiscardHandler))
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "metrics") {
			t.Fatalf("run = %v, want an error naming the metrics listener", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("krm-foyer kept running without its metrics listener")
	}
}

// A certificate that cannot be served stops krm-foyer at the start, when there is no other
// one to go on with, before it listens on anything.
func TestRunFailsOnABadCertificate(t *testing.T) {
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	for _, name := range []string{"missing", "broken"} {
		if name == "broken" {
			for _, file := range []string{cert, key} {
				if err := os.WriteFile(file, []byte("not PEM"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
		done := make(chan error, 1)
		go func() {
			// Listening on anything would fail with an error of its own, about the address.
			done <- run(config{listen: "no.such.host.invalid:0", metricsListen: "no.such.host.invalid:0", tlsCert: cert, tlsKey: key},
				slog.New(slog.DiscardHandler))
		}()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "TLS certificate") {
				t.Errorf("%s: run = %v, want an error about the certificate", name, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: krm-foyer runs without a certificate", name)
		}
	}
}

// shutdownFixture is a server as run starts it, on a local port, and what it logs.
type shutdownFixture struct {
	url         string
	srv         *http.Server
	endRequests context.CancelFunc
	logger      *slog.Logger
	logs        logBuffer
}

func serveForShutdown(t *testing.T, h http.Handler) *shutdownFixture {
	t.Helper()
	f := &shutdownFixture{}
	f.logger = slog.New(slog.NewTextHandler(&f.logs, nil))
	f.srv, f.endRequests = newServer("", h, f.logger)
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = f.srv.Serve(ln) }()
	t.Cleanup(func() { _ = f.srv.Close() })
	f.url = "http://" + ln.Addr().String()
	return f
}

func (f *shutdownFixture) shutdown(drain, timeout time.Duration) {
	shutdown(f.srv, f.endRequests, drain, timeout, f.logger)
}

// logBuffer is a strings.Builder that handlers on several goroutines may write to.
type logBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func get(url string) (*http.Response, error) {
	// Not the test's context: the server, not the client, is what ends these requests.
	r, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	return http.DefaultClient.Do(r)
}

// A stream never finishes by itself, so shutting down must end it: a rollout with
// a browser connected stops after the drain, cleanly, rather than waiting out the
// whole timeout and cutting the connection.
func TestShutdownEndsOpenStreams(t *testing.T) {
	opened, ended := make(chan struct{}), make(chan struct{})
	f := serveForShutdown(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(opened)
		<-r.Context().Done()
		close(ended)
	}))
	resp, err := get(f.url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	<-opened

	start := time.Now()
	f.shutdown(100*time.Millisecond, 5*time.Second)
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("shutdown took %v with a stream open", took)
	}
	select {
	case <-ended:
	default:
		t.Error("the stream's request context was not ended")
	}
	if !strings.Contains(f.logs.String(), "shut down cleanly") {
		t.Errorf("shutdown was not clean:\n%s", f.logs.String())
	}
}

// A request in flight that finishes within the drain is not cut short: only what
// is still open after it is ended.
func TestShutdownLetsRequestsInFlightFinish(t *testing.T) {
	started := make(chan struct{})
	f := serveForShutdown(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-time.After(300 * time.Millisecond):
			_, _ = io.WriteString(w, "done")
		case <-r.Context().Done():
		}
	}))
	got := make(chan string, 1)
	go func() {
		resp, err := get(f.url)
		if err != nil {
			got <- err.Error()
			return
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		got <- string(b)
	}()
	<-started
	f.shutdown(2*time.Second, 5*time.Second)
	if body := <-got; body != "done" {
		t.Errorf("the request in flight got %q, want it to finish", body)
	}
}
