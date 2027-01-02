package auth

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/session"
)

// uses is an API server that asks about a token of who, of client.
func (h *harness) uses(who person, client string, issued time.Time) session.Standing {
	h.t.Helper()
	return h.sessions.Token(h.t.Context(), session.Token{Issuer: who.issuer, Subject: who.subject, Client: client, ID: "secret of " + client, Issued: issued})
}

// K4: the page and the JSON show the programs beside browsers, each person theirs alone, and
// nothing that names a token. K1 as the page tells it.
func TestThePageShowsOtherPrograms(t *testing.T) {
	h, valkey := newTokensHarness(t, time.Hour)
	alice, bob := person{h.issuer.URL, "alice"}, person{h.issuer.URL, "bob"}
	since := h.clock.Now()
	if err := valkey.Set("foyer:tokens-since", fmt.Sprint(since.Add(-time.Hour).Unix())); err != nil {
		t.Fatal(err)
	}
	here, other := h.as(alice, firefox), h.as(bob, firefox)
	if body := here.listed().body; !strings.Contains(body, `"clients":[]`) {
		t.Errorf("with no other programs the list is %s", body)
	}
	if page := here.page().body; strings.Contains(page, "Other programs</h2>") || !strings.Contains(page, "are signed out of Kubernetes too") {
		t.Errorf("with no other programs the page is\n%s", page)
	}
	for _, client := range []string{"kubectl", "<b>odd</b>", ""} {
		if got := h.uses(alice, client, since); got != session.TokenOpen {
			t.Fatalf("the token of %q is %d", client, got)
		}
	}
	h.clock.Advance(time.Minute)
	for deadline := time.Now().Add(5 * time.Second); len(here.list().Clients) < 3; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the list is %+v", here.list().Clients)
		}
	}
	for _, c := range here.list().Clients {
		if !c.SignedInAt.Equal(since) || !c.LastUsedAt.Equal(since) {
			t.Errorf("%+v, want it signed in and last used at %v", c, since)
		}
	}
	page := here.page().body
	for _, want := range []string{"Other programs</h2>", "<strong>kubectl</strong>", "<strong>&lt;b&gt;odd&lt;/b&gt;</strong>", "<strong>Unnamed program</strong>"} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %q:\n%s", want, page)
		}
	}
	var raw struct {
		Clients []map[string]any `json:"clients"`
	}
	body := here.listed().body
	if err := json.Unmarshal([]byte(body), &raw); err != nil || len(raw.Clients) != 3 || len(raw.Clients[0]) != 3 {
		t.Errorf("%v: %s", err, body)
	}
	for _, text := range []string{page, body} {
		if strings.Contains(text, "secret of") {
			t.Errorf("it names a token:\n%s", text)
		}
	}
	if got := other.list().Clients; len(got) != 0 {
		t.Errorf("somebody else sees %+v", got)
	}

	if resp := here.signOut("everywhere", here.csrf()); resp.code != http.StatusOK || !strings.Contains(resp.body, "kubectl oidc-login clean") {
		t.Errorf("signing out everywhere: %d\n%s", resp.code, resp.body)
	}
	if got := h.uses(alice, "kubectl", since); got != session.TokenEnded {
		t.Errorf("after signing out everywhere, kubectl's token is %d", got)
	}
	if got := h.as(alice, firefox).list().Clients; got == nil || len(got) != 0 {
		t.Errorf("after signing out everywhere the list is %+v", got)
	}
}

// Where no API server asks, nobody knows of other programs, and the pages say that they go on.
func TestWithoutAWebhookOtherProgramsGoOn(t *testing.T) {
	h, _ := newRecordedHarness(t)
	b := h.as(person{h.issuer.URL, "alice"}, firefox)
	if body := b.listed().body; strings.Contains(body, "clients") {
		t.Errorf("the list speaks of clients: %s", body)
	}
	if page := b.page().body; !strings.Contains(page, "go on: this site cannot end theirs") || strings.Contains(page, "signed out of Kubernetes") {
		t.Errorf("the page:\n%s", page)
	}
	if resp := b.signOut("everywhere", b.csrf()); !strings.Contains(resp.body, "go on until their token expires") || strings.Contains(resp.body, "clean") {
		t.Errorf("signing out everywhere:\n%s", resp.body)
	}
}

// With the webhook on, nobody signs in with a token that signing out could not end: they would
// believe that it had ended. The log says what is wrong with it, and shows nothing of it.
func TestALoginWhoseTokenCannotBeEnded(t *testing.T) {
	const warning = "nobody signs in with this ID token"
	// go-oidc is content with such a token, and no API server is.
	notInTime := func(claims map[string]any) { claims["iat"] = "1.7988e9" }

	h, _ := newTokensHarness(t, time.Hour)
	h.issuer.tamper = notInTime
	assertLoginError(t, h.browser().login(alice, "/"), http.StatusBadGateway, "id-token-invalid")
	logs := h.logs.String()
	if !strings.Contains(logs, warning) || !strings.Contains(logs, "iat") {
		t.Errorf("the log does not say why:\n%s", logs)
	}
	for _, secret := range append(h.issuer.idTokens, alice, "sub-", "1.7988e9") {
		if strings.Contains(logs, secret) {
			t.Errorf("%q is in the log:\n%s", secret, logs)
		}
	}
	h.issuer.tamper = nil
	b := h.browser()
	b.login(alice, "/")
	if code, _ := b.session(); code != http.StatusOK {
		t.Errorf("a login with a good token: %d", code)
	}

	without, _ := newRecordedHarness(t)
	without.issuer.tamper = notInTime
	b = without.browser()
	b.login(alice, "/")
	if code, _ := b.session(); code != http.StatusOK || strings.Contains(without.logs.String(), warning) {
		t.Errorf("without the webhook: %d, and the log is\n%s", code, without.logs.String())
	}
}
