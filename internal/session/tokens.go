package session

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ConfigButler/krm-foyer/internal/sessionstore"
)

// Token is a person's token, as the API server describes it when it asks about one.
type Token struct {
	// Issuer and Subject say whose it is, as its issuer does.
	Issuer, Subject string
	// Client is who it was issued to, and ID its jti. Each is empty if the API server did not
	// say.
	Client, ID string
	// Issued is its iat.
	Issued time.Time
}

// Standing is what is known about a token. The zero Standing is that nothing is.
type Standing int

const (
	// TokenUnknown is that the store cannot be asked, and that this process does not know the
	// token well enough to go on without it. It may be another answer in a moment.
	TokenUnknown Standing = iota
	// TokenOpen is that nobody ended it, as far as the store knows.
	TokenOpen
	// TokenPresumed is that the store cannot be asked, and said that it is open not long ago.
	TokenPresumed
	// TokenEnded is that its person signed out.
	TokenEnded
	// TokenUnaccounted is that the store cannot know whether it was ended: it is from before the
	// store's oldest entry, or older than any entry is kept. That does not change, so its person
	// has to sign in again.
	TokenUnaccounted
)

// tokenKey names a token that is asked about.
type tokenKey struct {
	person sessionstore.Person
	name   string
}

// knownToken is what this process knows about one token.
type knownToken struct {
	// expires is when nobody has to know anything about it any more.
	expires time.Time
	// ended is that it was ended in this process, or that the store once said so. It stays.
	ended bool
	// seen is when the latest question was asked that the store answered with "open".
	seen time.Time
	// written is when this process last wrote that it was used.
	written  time.Time
	question line[Standing]
}

const (
	// maxTokens is how many tokens are remembered. Each is asked about all the same: without
	// being remembered it is unknown as soon as the store cannot be asked.
	maxTokens = 20000
	// tokenSlack is how long a token is remembered after any clock says that it expired.
	tokenSlack = time.Minute
)

// Token says how t stands, before ctx ends. It is for an API server that asks. A token that it
// says is open, and that no open session has, goes into the list of its person's clients.
func (m *Manager) Token(ctx context.Context, t Token) Standing {
	if !m.EndsTokens() {
		return TokenUnknown
	}
	key := tokenKey{sessionstore.PersonOf(t.Issuer, t.Subject), sessionstore.NameToken(t.ID, t.Client, t.Issued)}
	return m.records.token(ctx, key, t.Issued, &t.Client)
}

// SignedOut reports whether s has ended, or its token has: then the API server refuses whatever
// s asks, and the user has to sign in again. It is for who got a refusal that may be that, and
// false also if it cannot be found out.
func (m *Manager) SignedOut(ctx context.Context, s Session) bool {
	rs := m.records
	if rs == nil {
		return false
	}
	if errors.Is(rs.request(ctx, s), ErrNoSession) {
		return true
	}
	token := rs.withToken(s).Token
	if token == (sessionstore.Token{}) {
		return false
	}
	standing := rs.token(ctx, tokenKey{recordID(s).Person, cmp.Or(token.ByID, token.ByTime)}, time.Unix(token.Issued, 0), nil)
	return standing == TokenEnded || standing == TokenUnaccounted
}

// EndsTokens reports whether the end of a session ends its token at the API server too.
func (m *Manager) EndsTokens() bool { return m.records != nil && m.records.lifetime > 0 }

// Clients returns with what else s's person is signed in at the API servers: the tokens in use
// that no session of krm-foyer has, the latest used first, at most twenty. It answers
// ErrUnavailable when the store cannot be asked. asked is false if no API server asks about
// tokens, and then nobody knows.
func (m *Manager) Clients(s Session) (clients []sessionstore.Client, asked bool, err error) {
	if !m.EndsTokens() {
		return nil, false, nil
	}
	rs := m.records
	rs.mu.Lock()
	l := join(rs, &rs.known(s).clients, rs.writing, func() ([]sessionstore.Client, error) {
		ctx, cancel := context.WithTimeout(context.Background(), askTimeout)
		defer cancel()
		return rs.store.Clients(ctx, recordID(s).Person)
	})
	rs.mu.Unlock()
	if !l.wait(patience) || l.err != nil {
		rs.mu.Lock()
		defer rs.mu.Unlock()
		rs.look()
		return nil, true, ErrUnavailable
	}
	return l.answer, true, nil
}

// token says how the token stands that has key, and was issued then. client is who it was issued
// to, if the question shows that it is in use.
func (rs *records) token(ctx context.Context, key tokenKey, issued time.Time, client *string) Standing {
	came := time.Now()
	rs.mu.Lock()
	rs.sweep()
	k := rs.knownToken(key, issued.Add(rs.lifetime))
	if decided, standing := rs.tokenWithoutAsking(k); decided {
		rs.mu.Unlock()
		return standing
	}
	// As with a request: the question begins after this came, so that no answer is from before a
	// sign-out that is complete by now.
	q := join(rs, &k.question, rs.askingTokens, func() (Standing, error) { return rs.askToken(key, k, issued, client), nil })
	rs.mu.Unlock()
	select {
	case <-q.done:
		return q.answer
	case <-ctx.Done():
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.answered.After(came) && !k.ended {
		// The store is well, and too many want to know at once. That the token was open a moment
		// ago does not count then: a crowd would keep one open that ended elsewhere.
		return TokenUnknown
	}
	return rs.tokenWithoutStore(k)
}

// askToken asks the store about a token.
func (rs *records) askToken(key tokenKey, k *knownToken, issued time.Time, client *string) Standing {
	rs.mu.Lock()
	decided, standing := rs.tokenWithoutAsking(k)
	rs.mu.Unlock()
	if decided { // meanwhile
		return standing
	}
	asked, start := rs.now(), time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), askTimeout)
	defer cancel()
	said, err := rs.store.AskToken(ctx, key.person, key.name, issued)
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if err == nil {
		rs.answers(start)
	}
	switch {
	case k.ended: // perhaps while the store was asked
		return TokenEnded
	case err != nil:
		rs.failed(err, start)
		return rs.tokenWithoutStore(k)
	case said.Ended:
		k.ended = true
		return TokenEnded
	case said.Unaccounted:
		k.seen = time.Time{}
		return TokenUnaccounted
	}
	if start.After(rs.everywhere[key.person]) { // as for a session: see saw
		k.seen = asked
	}
	if client != nil && !said.Session && asked.Sub(k.written) >= usedEvery {
		select {
		case rs.writing <- struct{}{}:
			k.written = asked
			go rs.sawClient(key, sessionstore.Client{Name: key.name, Client: *client, Issued: issued, Used: asked})
		default: // no turn is free, and a later question writes it
		}
	}
	return TokenOpen
}

// tokenWithoutAsking decides about a token when there is nothing to ask, or nobody. rs.mu is held.
func (rs *records) tokenWithoutAsking(k *knownToken) (decided bool, _ Standing) {
	if k.ended || rs.down {
		return true, rs.tokenWithoutStore(k)
	}
	return false, TokenUnknown
}

// tokenWithoutStore decides about a token while the store cannot be asked. rs.mu is held.
func (rs *records) tokenWithoutStore(k *knownToken) Standing {
	switch {
	case k.ended:
		return TokenEnded
	case !k.seen.IsZero() && rs.now().Sub(k.seen) < storeGrace:
		return TokenPresumed
	}
	return TokenUnknown
}

// sawClient writes that a token is in use, and gives its write turn back. It does not matter if
// that fails: it is written again, and it is only for the list. Nobody waits for it.
func (rs *records) sawClient(key tokenKey, saw sessionstore.Client) {
	defer func() { <-rs.writing }()
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	if err := rs.store.SawToken(ctx, key.person, saw); err != nil {
		rs.mu.Lock()
		defer rs.mu.Unlock()
		rs.unwritten(err)
	}
}

// knownToken is what is known about a token, which may last until expires. rs.mu is held.
func (rs *records) knownToken(key tokenKey, expires time.Time) *knownToken {
	k := rs.tokens[key]
	if k == nil {
		k = &knownToken{expires: expires.Add(tokenSlack)}
		if len(rs.tokens) < maxTokens {
			rs.tokens[key] = k
		}
	}
	return k
}

// endToken notes that the token of a session has ended. rs.mu is held.
func (rs *records) endToken(id sessionstore.ID) {
	for _, name := range []string{id.Token.ByID, id.Token.ByTime} {
		if name != "" {
			// However many are remembered: there is a session for each of these.
			key := tokenKey{id.Person, name}
			k := rs.knownToken(key, time.Unix(id.Token.Expires, 0))
			k.ended, rs.tokens[key] = true, k
		}
	}
}

// openToken notes that a session began with this token. One that ended here before is then in
// use again: an issuer may give out the same one twice. rs.mu is held.
func (rs *records) openToken(id sessionstore.ID) {
	for _, name := range []string{id.Token.ByID, id.Token.ByTime} {
		delete(rs.tokens, tokenKey{id.Person, name})
	}
}

// withToken is recordID with the names of the token, if API servers ask about tokens. One that
// cannot be named has none: then s began without the webhook (Start), so no API server lets
// anybody in with it, as the store knows nothing of that time.
func (rs *records) withToken(s Session) sessionstore.ID {
	id := recordID(s)
	if rs.lifetime > 0 {
		id.Token, _ = tokenOf(s)
	}
	return id
}

// lasts is when there is nothing left to end of a session: it has expired, and so has its token.
func (rs *records) lasts(s Session, id sessionstore.ID) time.Time {
	if expires := time.Unix(id.Token.Expires, 0); id.Token.Expires > 0 && expires.After(s.Expires) {
		return expires
	}
	return s.Expires
}

// tokenOf names the ID token of s, as an API server does that is configured as
// docs/token-webhook.md says: testdata/tokens.json has what one answers. So it takes a claim by its
// exact name, where encoding/json into a struct takes a JTI for the jti, and a time also as a
// string, as CEL's int() does. The error says why it cannot be named, and nothing that is in it.
func tokenOf(s Session) (sessionstore.Token, error) {
	parts := strings.Split(s.IDToken, ".")
	if len(parts) != 3 {
		return sessionstore.Token{}, errors.New("it is no JWT")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	var claims map[string]any
	if err != nil || json.Unmarshal(raw, &claims) != nil {
		return sessionstore.Token{}, errors.New("its claims cannot be read")
	}
	if claims["iss"] != any(s.Issuer) || claims["sub"] != any(s.Subject) {
		return sessionstore.Token{}, errors.New("its iss and sub are not those that it was checked by, which may be there in other letters")
	}
	issued, expires := seconds(claims["iat"]), seconds(claims["exp"])
	if issued == 0 || expires == 0 {
		return sessionstore.Token{}, errors.New("its iat or its exp is no time in seconds, or missing")
	}
	azp, has := claims["azp"]
	t := sessionstore.Token{Issued: issued, Expires: expires}
	t.ByTime = sessionstore.NameToken("", clientOf(azp, has, claims["aud"]), time.Unix(issued, 0))
	if id, _ := claims["jti"].(string); id != "" {
		t.ByID = sessionstore.NameToken(id, "", time.Time{})
	}
	return t, nil
}

// canEnd returns why signing out could not end the token of s, which begins now, or nil.
func canEnd(s Session) error {
	t, err := tokenOf(s)
	if err == nil && t.Expires != s.TokenExpiry.Unix() {
		err = errors.New("its exp is not the one that it was checked by, which may be there in other letters")
	}
	return err
}

// seconds is a time in a token: a number, of which a fraction does not count, or a whole number in
// a string. It is 0 for anything else.
func seconds(claim any) int64 {
	switch claim := claim.(type) {
	case float64:
		if claim >= 1 && claim < 1<<53 {
			return int64(claim)
		}
	case string:
		if n, err := strconv.ParseInt(claim, 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// clientOf is who a token was issued to: its azp, if it has one, and that is one of its audiences,
// and without azp its only audience.
func clientOf(azp any, has bool, aud any) string {
	var audiences []any
	switch aud := aud.(type) {
	case []any:
		audiences = aud
	case string:
		audiences = []any{aud}
	}
	if !has && len(audiences) == 1 {
		azp = audiences[0]
	}
	if client, ok := azp.(string); ok && slices.Contains(audiences, azp) {
		return client
	}
	return ""
}
