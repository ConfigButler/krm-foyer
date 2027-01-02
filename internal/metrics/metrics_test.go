package metrics

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// scrape returns what Prometheus would read from m.
func scrape(t *testing.T, m *Metrics) string {
	t.Helper()
	w := httptest.NewRecorder()
	m.Handler().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	body, _ := io.ReadAll(w.Result().Body)
	if w.Code != http.StatusOK {
		t.Fatalf("scrape: %d\n%s", w.Code, body)
	}
	return string(body)
}

// Names, types and labels are what alerts are written against, so they are pinned
// as scraped. A change here is a breaking change, and docs/bounds.md says so.
func TestNamesAsScraped(t *testing.T) {
	m := New()
	m.Interruption("Unauthorized")
	m.Interruption("Unauthorized")
	m.Interruption("BadRequest")
	got := scrape(t, m)
	// Every cause is there before anything was cut short, and every cookie before one came.
	for _, want := range []string{
		"# TYPE krm_foyer_responses_cut_short_total counter",
		`krm_foyer_responses_cut_short_total{cause="session_ended"} 0`,
		`krm_foyer_responses_cut_short_total{cause="session_unknown"} 0`,
		"# TYPE krm_foyer_unknown_key_cookies_total counter",
		`krm_foyer_unknown_key_cookies_total{cookie="session"} 0`,
		`krm_foyer_unknown_key_cookies_total{cookie="login"} 0`,
		`krm_foyer_session_store_questions_total{result="open"} 0`,
		`krm_foyer_session_store_questions_total{result="ended"} 0`,
		`krm_foyer_session_store_questions_total{result="failed"} 0`,
		"# TYPE krm_foyer_recheck_calls_total counter",
		`krm_foyer_recheck_calls_total{result="told"} 0`,
		`krm_foyer_recheck_calls_total{result="not_told"} 0`,
		`krm_foyer_recheck_calls_total{result="alone"} 0`,
		`krm_foyer_recheck_calls_total{result="invalid"} 0`,
		"# TYPE krm_foyer_recheck_messages_total counter",
		`krm_foyer_recheck_messages_total{result="taken"} 0`,
		`krm_foyer_recheck_messages_total{result="refused"} 0`,
		"# TYPE krm_foyer_recheck_called_checks_total counter",
		`krm_foyer_recheck_called_checks_total{result="allowed"} 0`,
		`krm_foyer_recheck_called_checks_total{result="denied"} 0`,
		`krm_foyer_recheck_called_checks_total{result="error"} 0`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("scrape lacks %q", want)
		}
	}
	// A 0 would say that it is down, or that nothing waits, where there is none.
	for _, absent := range []string{"krm_foyer_session_store_reachable", "krm_foyer_logouts_waiting", "krm_foyer_logouts_lost_total",
		"krm_foyer_recheck_listening", "krm_foyer_recheck_certificate_expiry_timestamp_seconds"} {
		if strings.Contains(got, absent) {
			t.Errorf("%s is there without a session store", absent)
		}
	}
	m.CutShort(CauseSessionEnded)
	m.StreamOpen()
	closed := m.StreamOpen()
	closed()
	m.UpstreamWatchOpened(IdentityUser)
	m.UpstreamWatchOpened(IdentityShared)
	m.UpstreamWatchClosed(IdentityShared)
	m.SharedSubscriptionOpened()
	m.SharedSubscriptionOpened()
	m.SharedSubscriptionOpened()
	m.SharedSubscriptionClosed()
	m.SharedOverflow()
	m.AccessCheck(IdentityUser, SourceAPIServer, ResultAllowed, 0.02)
	m.AccessCheck(IdentityUser, SourceCache, ResultAllowed, 0)
	m.AccessCheck(IdentityUser, SourceCache, ResultAllowed, 0)
	m.AccessCheck(IdentityUser, SourceAPIServer, ResultDenied, 0.03)
	m.AccessCheck(IdentityShared, SourceAPIServer, ResultAllowed, 0.02)
	m.SubjectReview(SubjectResolved)
	m.StoreQuestion(StoreOpen, 0.0007)
	m.StoreQuestion(StoreOpen, 0.0007)
	m.StoreQuestion(StoreEnded, 0.0007)
	m.StoreQuestion(StoreFailed, 1)
	m.StoreReachable(true)
	m.LogoutsWaiting(3)
	m.LogoutsLost(2)
	m.TokenAnswer(TokenEnded, 0.0007)
	m.TokenAnswer(TokenOpen, 0.02)
	m.UnknownKeyCookie(CookieSession)
	m.UnknownKeyCookie(CookieSession)
	m.UnknownKeyCookie(CookieLogin)
	m.BoundLimit(BoundResponseDuration, 1800)
	m.BoundUsage(BoundResponseDuration, 0.2)
	m.BoundUsage(BoundResponseDuration, 3) // past the limit is all of it
	m.BoundReached(BoundResponseDuration)
	// Without a certificate of its own there is none to expire: a 0 would be an alert.
	if strings.Contains(got, "krm_foyer_tls_certificate") {
		t.Error("the scrape has a certificate's expiry before one is served")
	}
	if strings.Contains(got, "krm_foyer_token_webhook_certificate") {
		t.Error("the scrape has the expiry of a webhook's certificate without one")
	}
	m.TLSCertificateExpiry(time.Unix(1_800_000_000, 0))
	m.WebhookCertificateExpiry(time.Unix(1_900_000_000, 0))
	m.RecheckCall(CallTold)
	m.RecheckMessage(MessageTaken)
	m.CalledCheck(ResultDenied)
	m.RecheckListening(true)
	m.RecheckCertificateExpiry(time.Unix(1_700_000_000, 0))
	got = scrape(t, m)
	for _, want := range []string{
		"# TYPE krm_foyer_interruptions_total counter",
		`krm_foyer_interruptions_total{reason="Unauthorized"} 2`,
		`krm_foyer_interruptions_total{reason="BadRequest"} 1`,
		`krm_foyer_responses_cut_short_total{cause="session_ended"} 1`,
		`krm_foyer_responses_cut_short_total{cause="response_duration"} 0`,
		`krm_foyer_responses_cut_short_total{cause="access_ended"} 0`,
		`krm_foyer_responses_cut_short_total{cause="access_unknown"} 0`,
		"# TYPE krm_foyer_bound_limit gauge",
		`krm_foyer_bound_limit{bound="response_duration"} 1800`,
		"# TYPE krm_foyer_bound_usage_ratio histogram",
		`krm_foyer_bound_usage_ratio_bucket{bound="response_duration",le="0.25"} 1`,
		`krm_foyer_bound_usage_ratio_bucket{bound="response_duration",le="0.9"} 1`,
		`krm_foyer_bound_usage_ratio_bucket{bound="response_duration",le="1"} 2`,
		`krm_foyer_bound_usage_ratio_sum{bound="response_duration"} 1.2`,
		"# TYPE krm_foyer_streams_open gauge",
		"krm_foyer_streams_open 1",
		"# TYPE krm_foyer_upstream_watches_open gauge",
		`krm_foyer_upstream_watches_open{identity="user"} 1`,
		`krm_foyer_upstream_watches_open{identity="shared"} 0`,
		"# TYPE krm_foyer_shared_subscriptions_open gauge",
		"krm_foyer_shared_subscriptions_open 2",
		"# TYPE krm_foyer_shared_overflows_total counter",
		"krm_foyer_shared_overflows_total 1",
		"# TYPE krm_foyer_access_checks_total counter",
		`krm_foyer_access_checks_total{identity="user",result="allowed",source="api_server"} 1`,
		`krm_foyer_access_checks_total{identity="user",result="allowed",source="cache"} 2`,
		`krm_foyer_access_checks_total{identity="user",result="denied",source="api_server"} 1`,
		`krm_foyer_access_checks_total{identity="user",result="error",source="api_server"} 0`,
		`krm_foyer_access_checks_total{identity="shared",result="allowed",source="api_server"} 1`,
		`krm_foyer_access_checks_total{identity="shared",result="denied",source="cache"} 0`,
		"# TYPE krm_foyer_access_check_duration_seconds histogram",
		`krm_foyer_access_check_duration_seconds_bucket{identity="user",le="0.025"} 1`,
		`krm_foyer_access_check_duration_seconds_count{identity="user"} 2`,
		"# TYPE krm_foyer_subject_reviews_total counter",
		`krm_foyer_subject_reviews_total{result="resolved"} 1`,
		`krm_foyer_subject_reviews_total{result="refused"} 0`,
		"# TYPE krm_foyer_session_store_questions_total counter",
		`krm_foyer_session_store_questions_total{result="open"} 2`,
		`krm_foyer_session_store_questions_total{result="ended"} 1`,
		`krm_foyer_session_store_questions_total{result="failed"} 1`,
		"# TYPE krm_foyer_session_store_question_duration_seconds histogram",
		`krm_foyer_session_store_question_duration_seconds_bucket{le="0.001"} 3`,
		"krm_foyer_session_store_question_duration_seconds_count 4",
		"# TYPE krm_foyer_session_store_reachable gauge",
		"krm_foyer_session_store_reachable 1",
		"# TYPE krm_foyer_logouts_waiting gauge",
		"krm_foyer_logouts_waiting 3",
		"# TYPE krm_foyer_logouts_lost_total counter",
		"krm_foyer_logouts_lost_total 2",
		"# TYPE krm_foyer_token_webhook_answers_total counter",
		`krm_foyer_token_webhook_answers_total{result="ended"} 1`,
		`krm_foyer_token_webhook_answers_total{result="open"} 1`,
		`krm_foyer_token_webhook_answers_total{result="no_token"} 0`,
		`krm_foyer_token_webhook_answers_total{result="presumed"} 0`,
		`krm_foyer_token_webhook_answers_total{result="unaccounted"} 0`,
		`krm_foyer_token_webhook_answers_total{result="unknown"} 0`,
		`krm_foyer_token_webhook_answers_total{result="invalid"} 0`,
		"# TYPE krm_foyer_token_webhook_answer_duration_seconds histogram",
		`krm_foyer_token_webhook_answer_duration_seconds_bucket{le="0.001"} 1`,
		"# TYPE krm_foyer_token_webhook_certificate_expiry_timestamp_seconds gauge",
		"krm_foyer_token_webhook_certificate_expiry_timestamp_seconds 1.9e+09",
		`krm_foyer_recheck_calls_total{result="told"} 1`,
		`krm_foyer_recheck_messages_total{result="taken"} 1`,
		`krm_foyer_recheck_called_checks_total{result="denied"} 1`,
		"# TYPE krm_foyer_recheck_listening gauge",
		"krm_foyer_recheck_listening 1",
		"# TYPE krm_foyer_recheck_certificate_expiry_timestamp_seconds gauge",
		"krm_foyer_recheck_certificate_expiry_timestamp_seconds 1.7e+09",
		"# TYPE krm_foyer_tls_certificate_expiry_timestamp_seconds gauge",
		"krm_foyer_tls_certificate_expiry_timestamp_seconds 1.8e+09",
		`krm_foyer_unknown_key_cookies_total{cookie="session"} 2`,
		`krm_foyer_unknown_key_cookies_total{cookie="login"} 1`,
		"# TYPE krm_foyer_bound_reached_total counter",
		`krm_foyer_bound_reached_total{bound="response_duration"} 1`,
		// The Go runtime's and the process's come along: a leaked response shows
		// as goroutines that never go away.
		"# TYPE go_goroutines gauge",
		"# TYPE process_open_fds gauge",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("scrape lacks %q", want)
		}
	}
}

// A package under test may leave its metrics out.
func TestNilRecordsNothing(t *testing.T) {
	var m *Metrics
	m.Interruption("Unauthorized")
	m.CutShort(CauseSessionEnded)
	m.BoundLimit(BoundResponseDuration, 1)
	m.BoundUsage(BoundResponseDuration, 1)
	m.BoundReached(BoundResponseDuration)
	m.StreamOpen()()
	m.UpstreamWatchOpened(IdentityUser)
	m.UpstreamWatchClosed(IdentityUser)
	m.SharedSubscriptionOpened()
	m.SharedSubscriptionClosed()
	m.SharedOverflow()
	m.AccessCheck(IdentityUser, SourceAPIServer, ResultAllowed, 1)
	m.SubjectReview(SubjectResolved)
	m.TLSCertificateExpiry(time.Unix(1, 0))
	m.UnknownKeyCookie(CookieSession)
	m.StoreQuestion(StoreOpen, 1)
	m.StoreReachable(true)
	m.LogoutsWaiting(1)
	m.LogoutsLost(1)
	m.TokenAnswer(TokenOpen, 1)
	m.WebhookCertificateExpiry(time.Unix(1, 0))
	m.RecheckCall(CallTold)
	m.RecheckMessage(MessageTaken)
	m.RecheckListening(true)
	m.CalledCheck(ResultDenied)
	m.RecheckCertificateExpiry(time.Unix(1, 0))
}
