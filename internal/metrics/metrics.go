// Package metrics keeps krm-foyer's Prometheus metrics. Every instrument here has a
// place in the code that records it, and docs/bounds.md, "Metrics", says what each
// means. Names, labels and buckets are an interface people build alerts on: a test
// pins them.
//
// Labels take values from fixed sets only (a bound, a cause, an interruption reason),
// never from a request: under /k8s a path names namespaces and objects.
package metrics

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics records what krm-foyer does. Its methods do nothing on a nil *Metrics, so
// a package under test can leave it out.
type Metrics struct {
	registry      *prometheus.Registry
	interruptions *prometheus.CounterVec
	cutShort      *prometheus.CounterVec
	boundLimit    *prometheus.GaugeVec
	boundUsage    *prometheus.HistogramVec
	boundReached  *prometheus.CounterVec
	inFlight      prometheus.Gauge
	streamsOpen   prometheus.Gauge
	upstream      *prometheus.GaugeVec
	subscriptions prometheus.Gauge
	overflows     prometheus.Counter
	accessChecks  *prometheus.CounterVec
	checkSeconds  *prometheus.HistogramVec
	subjects      *prometheus.CounterVec
	certExpiry    *prometheus.GaugeVec
	unknownKeys   *prometheus.CounterVec
	storeAsked    *prometheus.CounterVec
	storeSeconds  prometheus.Histogram
	storeUp       *prometheus.GaugeVec
	storeWrites   *prometheus.GaugeVec
	logoutsWait   *prometheus.GaugeVec
	logoutsLost   *prometheus.CounterVec
	tokenAnswers  *prometheus.CounterVec
	tokenSeconds  prometheus.Histogram
	webhookExpiry *prometheus.GaugeVec
	recheckCalls  *prometheus.CounterVec
	recheckTold   *prometheus.CounterVec
	recheckHears  *prometheus.GaugeVec
	calledChecks  *prometheus.CounterVec
	recheckExpiry *prometheus.GaugeVec
}

// The bounds, as the bound label of the krm_foyer_bound_* metrics names them.
const (
	BoundResponseDuration          = "response_duration"
	BoundSessionConcurrentRequests = "session_concurrent_requests"
	BoundConcurrentRequests        = "concurrent_requests"
	// BoundSessionRequestRate has a limit only: the rate a session's burst refills
	// at. Usage and refusals are counted against the burst.
	BoundSessionRequestRate  = "session_request_rate"
	BoundSessionRequestBurst = "session_request_burst"
	BoundResponseBytes       = "response_bytes"
	// BoundSessionStreams and BoundStreams are how many streams one session, and
	// this replica, may have open: counted apart from requests through /k8s.
	BoundSessionStreams = "session_streams"
	BoundStreams        = "streams"
)

// The causes of krm_foyer_responses_cut_short_total: why krm-foyer cut a response
// short. A bound that cuts responses short is a cause under its own name.
const (
	CauseSessionEnded = "session_ended"
	// CauseSessionUnknown: the session store could not say for too long whether it goes on.
	CauseSessionUnknown = "session_unknown"
	// CauseAccessEnded: the API server no longer lets the user read what it holds.
	CauseAccessEnded = "access_ended"
	// CauseAccessUnknown: the API server could not say whether they still may.
	CauseAccessUnknown = "access_unknown"
)

// Whose identity an upstream watch is opened with, as the identity label of
// krm_foyer_upstream_watches_open names it.
const (
	// IdentityUser is a watch opened with the signed-in user's own token, for one
	// stream.
	IdentityUser = "user"
	// IdentityShared is a shared watch, opened once with the shared-watch identity
	// and read by every stream of its scope.
	IdentityShared = "shared"
)

// Where an access decision about an open answer came from, and what it was: the source
// and result labels of krm_foyer_access_checks_total. Its identity label is whose identity
// asked: the user's own (a SelfSubjectAccessReview), or the shared-watch identity's (the
// SubjectAccessReviews about a shared stream's user).
const (
	SourceAPIServer = "api_server"
	SourceCache     = "cache"
	ResultAllowed   = "allowed"
	ResultDenied    = "denied"
	ResultError     = "error"
)

// What a SelfSubjectReview that resolves a subscriber's Kubernetes identity came to:
// the result label of krm_foyer_subject_reviews_total.
const (
	SubjectResolved = "resolved"
	SubjectRefused  = "refused"
	SubjectError    = "error"
)

// Which cookie named a key this process does not have: the cookie label of
// krm_foyer_unknown_key_cookies_total.
const (
	CookieSession = "session"
	CookieLogin   = "login"
)

// What the session store said about a session: the result label of
// krm_foyer_session_store_questions_total.
const (
	StoreOpen   = "open"
	StoreEnded  = "ended"
	StoreFailed = "failed"
	StoreBusy   = "busy"
)

// What the token webhook answered an API server: the result label of
// krm_foyer_token_webhook_answers_total. The first three are "no opinion", the others "denied".
const (
	// TokenNone: the question was not about a person's token.
	TokenNone = "no_token"
	TokenOpen = "open"
	// TokenPresumed: the store cannot be asked, and said "open" not long ago.
	TokenPresumed = "presumed"
	TokenEnded    = "ended"
	// TokenUnaccounted: from before the store's oldest entry, or older than any is kept.
	TokenUnaccounted = "unaccounted"
	// TokenUnknown: the store cannot be asked, and the token is not known here.
	TokenUnknown = "unknown"
	// TokenInvalid: the question could not be read.
	TokenInvalid = "invalid"
)

// What came of a call to check what is open now: the result label of
// krm_foyer_recheck_calls_total.
const (
	// CallTold: this pod checks, and the session store has the call for the others.
	CallTold = "told"
	// CallNotTold: this pod checks, and the others may not know.
	CallNotTold = "not_told"
	// CallAlone: this pod checks, and has no session store to tell others through.
	CallAlone = "alone"
	// CallInvalid: the call could not be read, or names no cluster that is served.
	CallInvalid = "invalid"
)

// What a pod did with what another one passed on: the result label of
// krm_foyer_recheck_messages_total.
const (
	MessageTaken   = "taken"
	MessageRefused = "refused"
)

// New returns metrics on a registry of their own, with the Go runtime's and the
// process's beside them.
func New() *Metrics {
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		interruptions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "krm_foyer_interruptions_total",
			Help: "Answers krm-foyer gave instead of the API server's, by the reason in the Krm-Foyer-Interruption header.",
		}, []string{"reason"}),
		cutShort: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "krm_foyer_responses_cut_short_total",
			Help: "Responses krm-foyer cut short, by why: aborted towards the browser and cancelled at the API server.",
		}, []string{"cause"}),
		boundLimit: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "krm_foyer_bound_limit",
			Help: "The configured limit of each bound, in its own unit: seconds, bytes, requests, or requests a second.",
		}, []string{"bound"}),
		boundUsage: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "krm_foyer_bound_usage_ratio",
			Help: "How much of its bound each request or response let through used, from 0 to 1. " +
				"1 means the whole bound was used, not that anything was refused.",
			Buckets: []float64{0.1, 0.25, 0.5, 0.75, 0.9, 1},
		}, []string{"bound"}),
		boundReached: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "krm_foyer_bound_reached_total",
			Help: "Requests refused, and responses cut short, because a bound was reached.",
		}, []string{"bound"}),
		inFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "krm_foyer_requests_in_flight",
			Help: "Requests through /k8s open now, watches included.",
		}),
		streamsOpen: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "krm_foyer_streams_open",
			Help: "Streams through /stream open now.",
		}),
		upstream: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "krm_foyer_upstream_watches_open",
			Help: "Watches open at the API server now, by whose identity opened them: a user's, for one stream, " +
				"or the shared-watch identity's, for every stream of a scope.",
		}, []string{"identity"}),
		subscriptions: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "krm_foyer_shared_subscriptions_open",
			Help: "Streams reading from a shared watch now. Divided by the shared upstream watches, the reuse of each.",
		}),
		overflows: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "krm_foyer_shared_overflows_total",
			Help: "Times a stream fell so far behind its shared watch that it was given a fresh snapshot from the cache.",
		}),
		accessChecks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "krm_foyer_access_checks_total",
			Help: "Decisions whether a user may still read what they have open, by whose identity asked (the user's own, or the " +
				"shared-watch identity), where they came from (the API server, or a recent decision) and what they were.",
		}, []string{"identity", "source", "result"}),
		checkSeconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "krm_foyer_access_check_duration_seconds",
			Help:    "How long an access decision took that asked the API server, with one review or two, by whose identity asked.",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
		}, []string{"identity"}),
		subjects: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "krm_foyer_subject_reviews_total",
			Help: "SelfSubjectReviews that resolved who a user is to Kubernetes before a shared stream, by result.",
		}, []string{"result"}),
		// A vector without labels, so that there is no sample until a certificate is served:
		// a 0 would read as one that expired in 1970.
		certExpiry: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "krm_foyer_tls_certificate_expiry_timestamp_seconds",
			Help: "When the certificate krm-foyer serves TLS with expires, in seconds since 1970. Absent when it serves plain HTTP.",
		}, nil),
		unknownKeys: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "krm_foyer_unknown_key_cookies_total",
			Help: "Cookies that name a key this krm-foyer does not have, by which cookie: a session, or a login in progress. " +
				"Anyone can send one; a steady rate means pods with different session keys, or a key removed early.",
		}, []string{"cookie"}),
		storeAsked: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "krm_foyer_session_store_questions_total",
			Help: "Times krm-foyer asked the session store whether a session is still open, by result: open, ended, " +
				"failed when there was no answer, or busy when a request or an open answer gave up waiting while it was up.",
		}, []string{"result"}),
		storeSeconds: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "krm_foyer_session_store_question_duration_seconds",
			Help:    "How long such a question took, answered or not. Every request waits for one.",
			Buckets: []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1},
		}),
		// Without labels, like the certificate's: no sample without a store.
		storeUp: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "krm_foyer_session_store_reachable",
			Help: "1 when the session store answered last, 0 when it did not. Absent without a session store.",
		}, nil),
		storeWrites: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "krm_foyer_session_store_writable",
			Help: "1 when the session store takes writes, 0 since it did not take one: then nobody can sign in, and logouts wait. " +
				"Absent without a session store.",
		}, nil),
		logoutsWait: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "krm_foyer_logouts_waiting",
			Help: "Logouts that the session store could not be told of yet. Until it is, other pods accept a copy of those " +
				"cookies. Absent without a session store.",
		}, nil),
		logoutsLost: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "krm_foyer_logouts_lost_total",
			Help: "Logouts that were still waiting when krm-foyer stopped: a copy of those cookies works until its session " +
				"expires. It counts in the last moment of a pod, so a scrape can miss it; the log has it too.",
		}, nil),
		tokenAnswers: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "krm_foyer_token_webhook_answers_total",
			Help: "Answers to an API server that asked whether a token was ended, by result. No opinion: no_token, open, or " +
				"presumed while the session store cannot be asked. Denied: ended, unaccounted, unknown, or invalid.",
		}, []string{"result"}),
		tokenSeconds: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "krm_foyer_token_webhook_answer_duration_seconds",
			Help:    "How long such an answer took. The request at the API server waits for it.",
			Buckets: []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1},
		}),
		webhookExpiry: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "krm_foyer_token_webhook_certificate_expiry_timestamp_seconds",
			Help: "When the certificate of the token webhook expires, in seconds since 1970. Absent without the webhook.",
		}, nil),
		recheckCalls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "krm_foyer_recheck_calls_total",
			Help: "Calls to check what somebody has open now, by result: told when the other pods were told too, not_told when " +
				"they may not know, alone without a session store to tell them through, or invalid when nothing was checked.",
		}, []string{"result"}),
		recheckTold: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "krm_foyer_recheck_messages_total",
			Help: "Messages with such calls from other pods, by result: taken, or refused because no pod of this deployment sent " +
				"them, or not just now. Several calls can be in one.",
		}, []string{"result"}),
		recheckHears: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "krm_foyer_recheck_listening",
			Help: "1 when this pod hears of the calls to other pods, 0 when it does not. It checks everything it has open once it " +
				"does again. Absent without a session store, or if nobody can call.",
		}, nil),
		calledChecks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "krm_foyer_recheck_called_checks_total",
			Help: "Checks of an open answer because of a call, by result. Each was also counted in krm_foyer_access_checks_total. " +
				"Denied is an answer that ended because of it.",
		}, []string{"result"}),
		recheckExpiry: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "krm_foyer_recheck_certificate_expiry_timestamp_seconds",
			Help: "When the certificate expires that such calls are taken with, in seconds since 1970. Absent if nobody can call.",
		}, nil),
	}
	m.registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.interruptions,
		m.cutShort,
		m.boundLimit,
		m.boundUsage,
		m.boundReached,
		m.inFlight,
		m.streamsOpen,
		m.upstream,
		m.subscriptions,
		m.overflows,
		m.accessChecks,
		m.checkSeconds,
		m.subjects,
		m.certExpiry,
		m.unknownKeys,
		m.storeAsked,
		m.storeSeconds,
		m.storeUp,
		m.storeWrites,
		m.logoutsWait,
		m.logoutsLost,
		m.tokenAnswers,
		m.tokenSeconds,
		m.webhookExpiry,
		m.recheckCalls,
		m.recheckTold,
		m.recheckHears,
		m.calledChecks,
		m.recheckExpiry,
	)
	// Every cause is there from the start, so a dashboard shows a zero rather than
	// no data.
	for _, cause := range []string{CauseSessionEnded, CauseSessionUnknown, CauseAccessEnded, CauseAccessUnknown, BoundResponseDuration, BoundResponseBytes} {
		m.cutShort.WithLabelValues(cause)
	}
	for _, identity := range []string{IdentityUser, IdentityShared} {
		m.upstream.WithLabelValues(identity)
		m.checkSeconds.WithLabelValues(identity)
		for _, source := range []string{SourceAPIServer, SourceCache} {
			for _, result := range []string{ResultAllowed, ResultDenied, ResultError} {
				if source == SourceCache && result == ResultError {
					continue // an error is never kept
				}
				m.accessChecks.WithLabelValues(identity, source, result)
			}
		}
	}
	for _, result := range []string{SubjectResolved, SubjectRefused, SubjectError} {
		m.subjects.WithLabelValues(result)
	}
	for _, cookie := range []string{CookieSession, CookieLogin} {
		m.unknownKeys.WithLabelValues(cookie)
	}
	for _, result := range []string{StoreOpen, StoreEnded, StoreFailed, StoreBusy} {
		m.storeAsked.WithLabelValues(result)
	}
	for _, result := range []string{TokenNone, TokenOpen, TokenPresumed, TokenEnded, TokenUnaccounted, TokenUnknown, TokenInvalid} {
		m.tokenAnswers.WithLabelValues(result)
	}
	for _, result := range []string{CallTold, CallNotTold, CallAlone, CallInvalid} {
		m.recheckCalls.WithLabelValues(result)
	}
	for _, result := range []string{MessageTaken, MessageRefused} {
		m.recheckTold.WithLabelValues(result)
	}
	for _, result := range []string{ResultAllowed, ResultDenied, ResultError} {
		m.calledChecks.WithLabelValues(result)
	}
	return m
}

// Handler serves the metrics in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

// Interruption counts one answer krm-foyer gave instead of the API server's.
func (m *Metrics) Interruption(reason string) {
	if m == nil {
		return
	}
	m.interruptions.WithLabelValues(reason).Inc()
}

// CutShort counts one response krm-foyer cut short, and why.
func (m *Metrics) CutShort(cause string) {
	if m == nil {
		return
	}
	m.cutShort.WithLabelValues(cause).Inc()
}

// BoundLimit records the configured limit of a bound, and starts its count of
// refusals at zero.
func (m *Metrics) BoundLimit(bound string, limit float64) {
	if m == nil {
		return
	}
	m.boundLimit.WithLabelValues(bound).Set(limit)
	m.boundReached.WithLabelValues(bound)
}

// BoundUsage records how much of its bound one request or response used, as a
// fraction of the limit. Past the limit counts as all of it.
func (m *Metrics) BoundUsage(bound string, ratio float64) {
	if m == nil {
		return
	}
	m.boundUsage.WithLabelValues(bound).Observe(min(ratio, 1))
}

// BoundReached counts one request refused, or one response cut short, by a bound.
func (m *Metrics) BoundReached(bound string) {
	if m == nil {
		return
	}
	m.boundReached.WithLabelValues(bound).Inc()
}

// InFlight counts a request through /k8s in flight; done counts it out again.
func (m *Metrics) InFlight() (done func()) {
	if m == nil {
		return func() {}
	}
	m.inFlight.Inc()
	return m.inFlight.Dec
}

// StreamOpen counts a stream through /stream open; done counts it out again.
func (m *Metrics) StreamOpen() (done func()) {
	if m == nil {
		return func() {}
	}
	m.streamsOpen.Inc()
	return m.streamsOpen.Dec
}

// UpstreamWatchOpened counts a watch opened at the API server with identity (see
// IdentityUser), and UpstreamWatchClosed one that was stopped.
func (m *Metrics) UpstreamWatchOpened(identity string) {
	if m == nil {
		return
	}
	m.upstream.WithLabelValues(identity).Inc()
}

// UpstreamWatchClosed: see UpstreamWatchOpened.
func (m *Metrics) UpstreamWatchClosed(identity string) {
	if m == nil {
		return
	}
	m.upstream.WithLabelValues(identity).Dec()
}

// SharedSubscriptionOpened counts a stream that started reading from a shared watch,
// and SharedSubscriptionClosed one that stopped.
func (m *Metrics) SharedSubscriptionOpened() {
	if m == nil {
		return
	}
	m.subscriptions.Inc()
}

// SharedSubscriptionClosed: see SharedSubscriptionOpened.
func (m *Metrics) SharedSubscriptionClosed() {
	if m == nil {
		return
	}
	m.subscriptions.Dec()
}

// SharedOverflow counts a stream that fell behind its shared watch.
func (m *Metrics) SharedOverflow() {
	if m == nil {
		return
	}
	m.overflows.Inc()
}

// AccessCheck counts one access decision about an open answer, asked with identity, from
// source with result. One that asked the API server took seconds.
func (m *Metrics) AccessCheck(identity, source, result string, seconds float64) {
	if m == nil {
		return
	}
	m.accessChecks.WithLabelValues(identity, source, result).Inc()
	if source == SourceAPIServer {
		m.checkSeconds.WithLabelValues(identity).Observe(seconds)
	}
}

// SubjectReview counts one SelfSubjectReview, by result.
func (m *Metrics) SubjectReview(result string) {
	if m == nil {
		return
	}
	m.subjects.WithLabelValues(result).Inc()
}

// TLSCertificateExpiry records when the certificate now being served expires.
func (m *Metrics) TLSCertificateExpiry(at time.Time) {
	if m == nil {
		return
	}
	m.certExpiry.WithLabelValues().Set(float64(at.Unix()))
}

// UnknownKeyCookie counts one cookie that names a key this process does not have: see
// CookieSession.
func (m *Metrics) UnknownKeyCookie(cookie string) {
	if m == nil {
		return
	}
	m.unknownKeys.WithLabelValues(cookie).Inc()
}

// StoreQuestion counts one question to the session store, by result, and how long it took.
// One that was never asked (StoreBusy) took no time.
func (m *Metrics) StoreQuestion(result string, seconds float64) {
	if m == nil {
		return
	}
	m.storeAsked.WithLabelValues(result).Inc()
	if result != StoreBusy {
		m.storeSeconds.Observe(seconds)
	}
}

// StoreReachable records whether the session store answered last.
func (m *Metrics) StoreReachable(yes bool) {
	if m == nil {
		return
	}
	m.storeUp.WithLabelValues().Set(oneIf(yes))
}

// StoreWritable records whether the session store takes writes.
func (m *Metrics) StoreWritable(yes bool) {
	if m == nil {
		return
	}
	m.storeWrites.WithLabelValues().Set(oneIf(yes))
}

func oneIf(yes bool) float64 {
	if yes {
		return 1
	}
	return 0
}

// LogoutsWaiting records how many logouts the session store does not have yet.
func (m *Metrics) LogoutsWaiting(n int) {
	if m == nil {
		return
	}
	m.logoutsWait.WithLabelValues().Set(float64(n))
	m.logoutsLost.WithLabelValues()
}

// LogoutsLost counts the logouts that are given up when krm-foyer stops.
func (m *Metrics) LogoutsLost(n int) {
	if m == nil {
		return
	}
	m.logoutsLost.WithLabelValues().Add(float64(n))
}

// TokenAnswer counts one answer of the token webhook, which took seconds.
func (m *Metrics) TokenAnswer(result string, seconds float64) {
	if m == nil {
		return
	}
	m.tokenAnswers.WithLabelValues(result).Inc()
	m.tokenSeconds.Observe(seconds)
}

// WebhookCertificateExpiry records when the certificate the token webhook now serves expires.
func (m *Metrics) WebhookCertificateExpiry(at time.Time) {
	if m == nil {
		return
	}
	m.webhookExpiry.WithLabelValues().Set(float64(at.Unix()))
}

// RecheckCall counts one call to check what somebody has open now, by result.
func (m *Metrics) RecheckCall(result string) {
	if m == nil {
		return
	}
	m.recheckCalls.WithLabelValues(result).Inc()
}

// RecheckMessage counts one message from another pod about such calls, by result.
func (m *Metrics) RecheckMessage(result string) {
	if m == nil {
		return
	}
	m.recheckTold.WithLabelValues(result).Inc()
}

// RecheckListening records whether this pod hears of the calls to other pods.
func (m *Metrics) RecheckListening(yes bool) {
	if m == nil {
		return
	}
	m.recheckHears.WithLabelValues().Set(oneIf(yes))
}

// CalledCheck counts one check of an open answer because of a call, by result.
func (m *Metrics) CalledCheck(result string) {
	if m == nil {
		return
	}
	m.calledChecks.WithLabelValues(result).Inc()
}

// RecheckCertificateExpiry records when the certificate expires that such calls are taken with.
func (m *Metrics) RecheckCertificateExpiry(at time.Time) {
	if m == nil {
		return
	}
	m.recheckExpiry.WithLabelValues().Set(float64(at.Unix()))
}
