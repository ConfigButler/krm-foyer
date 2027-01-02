package sessionstore

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// What the store knows about tokens, for the API servers that ask whether one was ended
// (docs/design.md, "Ended tokens at the API server"). All of it is there only with a
// Config.TokenLifetime. A token has a name here, which is a hash (NameToken).
//
//	<prefix>:{<person>}:tokens-open    names of the tokens of open sessions, by when they expire
//	<prefix>:{<person>}:tokens-seen    names of the tokens that an API server asked about, likewise
//	<prefix>:{<person>}:tokens-ended   names of the ended tokens, likewise
//	<prefix>:{<person>}:tokens-upto    a time T: what was issued until then has ended
//	<prefix>:{<person>}:clients        what the seen ones are used with, sealed for this name
//	<prefix>:tokens-since              when this account of them began
//
// T is a time of krm-foyer's clock, and compared with one of the issuer's. So it is set
// clockMargin ahead: then it ends a token from just before also if the issuer's clock is that
// much ahead. That T would also end the token of somebody who signs in right after signing out.
// So a token in tokens-open goes before T: krm-foyer got it from the issuer itself, after every
// sign-out that took it away from there. One in tokens-ended has ended whatever else is there.

const (
	// clockMargin is how far the issuer's clock and krm-foyer's may be apart.
	clockMargin = 5 * time.Second
	// nameSlack is how long the name of a token stays after it expired by krm-foyer's clock. By
	// the API server's it may not have yet.
	nameSlack = time.Minute
	// maxSeen is how many names there are in tokens-seen at most: those issued last. T ends the
	// others.
	maxSeen = 1000
)

// Token is the names of a token of a session, and its times in Unix seconds. The zero Token
// is none.
type Token struct {
	// ByID is its name by its jti, and ByTime by who it was issued to and when. An API server
	// that passes the jti on asks for the first, and any other for the second. ByID is empty for
	// a token without jti.
	ByID, ByTime    string
	Issued, Expires int64
}

// names are the names the token has.
func (t Token) names() []string {
	return slices.DeleteFunc([]string{t.ByID, t.ByTime}, func(name string) bool { return name == "" })
}

// NameToken names a token: by its jti, or if that is empty by the client it was issued to and
// when. Two tokens without jti that one client gets in the same second have one name.
func NameToken(jti, client string, issued time.Time) string {
	h := sha256.New()
	if jti != "" {
		h.Write([]byte("krm-foyer token by id\x00" + jti))
	} else {
		h.Write([]byte("krm-foyer token by time\x00"))
		_ = binary.Write(h, binary.BigEndian, issued.Unix()) // a hash never fails to write
		h.Write([]byte(client))
	}
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

// TokenStanding is what the store says about a token.
type TokenStanding struct {
	// Ended is that its person ended it.
	Ended bool
	// Unaccounted is that the store cannot know whether it was ended.
	Unaccounted bool
	// Session is that an open session has it. Otherwise another client does.
	Session bool
}

// Client is a token that an API server asked about, as it is shown to its person.
type Client struct {
	// Name is the token's, as NameToken gives it.
	Name string
	// Client is who the token was issued to, such as kubectl.
	Client string
	// Issued and Used are when it was issued, and last used, give or take a few minutes.
	Issued, Used time.Time
}

const (
	// maxClients is how many Clients are kept of a person: the latest used.
	maxClients = 20
	// maxClientName is how much of a client's name is kept.
	maxClientName = 64
	// maxClientsRecord is how long their sealed record can be.
	maxClientsRecord = 8192
	// upToMember is the one member of tokens-upto. T is its score, which a later write only
	// raises (ZADD GT): a sign-out that arrives late does not take back a newer one.
	upToMember = "t"
)

func (s *Store) openTokensKey(p Person) string  { return s.personKey(p) + "tokens-open" }
func (s *Store) seenTokensKey(p Person) string  { return s.personKey(p) + "tokens-seen" }
func (s *Store) endedTokensKey(p Person) string { return s.personKey(p) + "tokens-ended" }
func (s *Store) upToKey(p Person) string        { return s.personKey(p) + "tokens-upto" }
func (s *Store) clientsKey(p Person) string     { return s.personKey(p) + "clients" }
func (s *Store) sinceKey() string               { return s.prefix + ":tokens-since" }

// keepsTokens is that the store keeps account of tokens.
func (s *Store) keepsTokens() bool { return s.lifetime > 0 }

// until is when a token that was issued then is refused for its age, whatever its own expiry.
// So nothing that ended it has to be kept for longer.
func (s *Store) until(issued time.Time) time.Time { return issued.Add(s.lifetime + clockMargin) }

// keepFor is how long the key has to be there that says "ended up to now": every token until
// then has expired, or is refused for its age.
func (s *Store) keepFor() time.Duration { return s.lifetime + 4*clockMargin }

// addTokens has tx add names to a set of tokens that expire then, and drop those that expired.
func (s *Store) addTokens(ctx context.Context, tx redis.Pipeliner, key string, expires int64, names ...string) {
	now := s.now()
	members := make([]redis.Z, len(names))
	for i, name := range names {
		members[i] = redis.Z{Score: float64(expires), Member: name}
	}
	tx.ZAdd(ctx, key, members...)
	dropExpired(ctx, tx, key, now)
	last(ctx, tx, key, max(time.Unix(expires, 0).Sub(now), 0)+nameSlack)
}

// dropExpired has tx remove the names of tokens that expired so long ago that no clock says
// otherwise.
func dropExpired(ctx context.Context, tx redis.Pipeliner, key string, now time.Time) {
	tx.ZRemRangeByScore(ctx, key, "-inf", "("+strconv.FormatInt(now.Add(-nameSlack).Unix(), 10))
}

// last has tx keep key for at least that long.
func last(ctx context.Context, tx redis.Pipeliner, key string, d time.Duration) {
	d = d.Truncate(time.Second) + time.Second
	// The first sets an expiry on a key without one, the second moves it only later.
	tx.ExpireNX(ctx, key, d)
	tx.ExpireGT(ctx, key, d)
}

// AskToken says how a token stands that has this name, and was issued then.
func (s *Store) AskToken(ctx context.Context, p Person, name string, issued time.Time) (TokenStanding, error) {
	return first(ctx, s.tokens, s.fresh, func(ctx context.Context, c *redis.Client) (TokenStanding, error) {
		pipe := c.Pipeline()
		standing := s.standing(ctx, pipe, p, name, issued)
		_, _ = pipe.Exec(ctx) // each answer has its own error
		return standing()
	})
}

// standing has pipe ask how a token stands. It returns what reads the answers once they are there.
func (s *Store) standing(ctx context.Context, pipe redis.Pipeliner, p Person, name string, issued time.Time) func() (TokenStanding, error) {
	ended, open := pipe.ZScore(ctx, s.endedTokensKey(p), name), pipe.ZScore(ctx, s.openTokensKey(p), name)
	upTo, since := pipe.ZScore(ctx, s.upToKey(p), upToMember), pipe.GetRange(ctx, s.sinceKey(), 0, 19)
	return func() (TokenStanding, error) {
		for _, err := range []error{ended.Err(), open.Err(), upTo.Err(), since.Err()} {
			if err := answer(err); err != nil && !errors.Is(err, ErrEnded) {
				return TokenStanding{}, err
			}
		}
		began, sinceErr := strconv.ParseInt(since.Val(), 10, 64)
		now := s.now()
		switch {
		case ended.Err() == nil:
			return TokenStanding{Ended: true}, nil
		case wrongType(ended.Err()):
			// Somebody else wrote something there, over what had ended.
			return TokenStanding{Unaccounted: true}, nil
		case issued.After(now.Add(s.lifetime)):
			// No clock is that far ahead, and endTokens does not keep a name for that long.
			return TokenStanding{Unaccounted: true}, nil
		case open.Err() == nil && open.Val() > float64(now.Unix()):
			return TokenStanding{Session: true}, nil
		case wrongType(upTo.Err()):
			return TokenStanding{Unaccounted: true}, nil
		case upTo.Err() == nil && float64(issued.Unix()) <= upTo.Val():
			return TokenStanding{Ended: true}, nil
		case sinceErr != nil || issued.Unix() <= began || !now.Before(s.until(issued)):
			return TokenStanding{Unaccounted: true}, nil
		}
		return TokenStanding{}, nil
	}
}

// BeginTokens has the store say since when it keeps account of tokens, if it does not yet: at
// first, and when it lost its data. What was issued before that is unaccounted for.
func (s *Store) BeginTokens(ctx context.Context) error {
	if !s.keepsTokens() {
		return nil
	}
	_, err := first(ctx, s.client, s.fresh, func(ctx context.Context, c *redis.Client) (struct{}, error) {
		since, err := c.GetRange(ctx, s.sinceKey(), 0, 19).Result()
		if _, no := strconv.ParseInt(since, 10, 64); err == nil && no == nil {
			return struct{}{}, nil
		}
		if err != nil && !wrongType(err) {
			return struct{}{}, err
		}
		now := strconv.FormatInt(s.now().Add(clockMargin).Unix(), 10)
		if err == nil && since == "" {
			// Of two pods at once, one is first.
			err = c.SetArgs(ctx, s.sinceKey(), now, redis.SetArgs{Mode: "NX"}).Err()
			if errors.Is(err, redis.Nil) {
				err = nil
			}
			return struct{}{}, err
		}
		return struct{}{}, c.Set(ctx, s.sinceKey(), now, 0).Err() // over what is no time
	})
	return err
}

// disownTokens says that nobody knows any more which tokens were ended, if this Store does not: a
// sign-out is about to end sessions, and not their tokens. Then every token of before is
// unaccounted for, also where another krm-foyer keeps account of them, now or after this one. If
// it fails, the sign-out has not happened.
//
// It is no part of the step that ends the sessions, because its key is nobody's, and so in another
// slot than a person's. It comes before that step: whatever is lost between the two, no session
// has ended whose token counts as good. A krm-foyer that keeps account may begin again between
// them (BeginTokens). It does so clockMargin ahead of its clock, and a whole sign-out takes two
// seconds at most. So every token from before the sign-out began is unaccounted for all the same,
// with an issuer whose clock is ahead by the whole margin, and one that somebody got while it went
// on is too, if that clock is ahead by no more than the rest of it.
func (s *Store) disownTokens(ctx context.Context) error {
	if s.keepsTokens() {
		return nil
	}
	_, err := first(ctx, s.client, s.fresh, func(ctx context.Context, c *redis.Client) (struct{}, error) {
		return struct{}{}, c.Del(ctx, s.sinceKey()).Err()
	})
	return err
}

// forgetOpenTokens has tx take the tokens of p's open sessions out of the account, for the same
// reason: one that is there goes before everything else (standing). Only with both gone is a token
// unaccounted for.
func (s *Store) forgetOpenTokens(ctx context.Context, tx redis.Pipeliner, p Person) {
	if !s.keepsTokens() {
		tx.Del(ctx, s.openTokensKey(p))
	}
}

// sawClient is a Client as it is sealed.
type sawClient struct {
	Name   string `json:"n"`
	Client string `json:"c,omitempty"`
	Issued int64  `json:"iat"`
	Used   int64  `json:"used"`
}

// SawToken records that a token is in use that no session has. It is written again every few
// minutes, and says nothing about whether the token may be used: one that ended stays ended.
func (s *Store) SawToken(ctx context.Context, p Person, saw Client) error {
	key := s.clientsKey(p)
	put := func(rubbish ...string) error {
		return s.write(ctx, key, func(c *redis.Tx, fill func(func(redis.Pipeliner)) error) error {
			sealed, err := c.GetRange(ctx, key, 0, maxClientsRecord-1).Bytes()
			if err != nil && !wrongType(err) {
				return err
			}
			clients := slices.DeleteFunc(s.openClients(p, sealed), func(c sawClient) bool { return c.Name == saw.Name })
			clients = append(clients, sawClient{Name: saw.Name, Client: cut(saw.Client, maxClientName), Issued: saw.Issued.Unix(), Used: saw.Used.Unix()})
			slices.SortFunc(clients, func(a, b sawClient) int { return int(b.Used - a.Used) })
			plain, err := json.Marshal(clients[:min(len(clients), maxClients)])
			if err != nil {
				return err
			}
			return fill(func(tx redis.Pipeliner) {
				if len(rubbish) > 0 {
					tx.Del(ctx, rubbish...)
				}
				tx.Set(ctx, key, s.sealer.Seal(plain, key), s.keepFor())
				s.addTokens(ctx, tx, s.seenTokensKey(p), s.until(saw.Issued).Unix(), saw.Name)
				tx.ZRemRangeByRank(ctx, s.seenTokensKey(p), 0, -maxSeen-1)
			})
		})
	}
	err := put()
	if wrongType(err) {
		err = put(misplacedKeys(err)...)
	}
	return err
}

// cut returns at most n bytes of text, without half a character at the end.
func cut(text string, n int) string {
	if len(text) <= n {
		return text
	}
	for n > 0 && text[n]&0xC0 == 0x80 {
		n--
	}
	return text[:n]
}

// openClients returns what sealed holds, or nothing if it is not of krm-foyer.
func (s *Store) openClients(p Person, sealed []byte) []sawClient {
	plain, err := s.sealer.Open(sealed, s.clientsKey(p))
	if err != nil {
		return nil
	}
	var clients []sawClient
	if json.Unmarshal(plain, &clients) != nil {
		return nil
	}
	return clients
}

// Clients returns the tokens in use that no session has, the latest used first. What has ended is
// not among them.
func (s *Store) Clients(ctx context.Context, p Person) ([]Client, error) {
	sealed, err := first(ctx, s.client, s.fresh, func(ctx context.Context, c *redis.Client) ([]byte, error) {
		sealed, err := c.GetRange(ctx, s.clientsKey(p), 0, maxClientsRecord-1).Bytes()
		return sealed, answer(err)
	})
	if errors.Is(err, ErrEnded) {
		return nil, nil // there is no such record
	}
	if err != nil {
		return nil, err
	}
	clients := s.openClients(p, sealed)
	if len(clients) == 0 {
		return nil, nil
	}
	return first(ctx, s.client, s.fresh, func(ctx context.Context, c *redis.Client) (open []Client, err error) {
		pipe := c.Pipeline()
		standings := make([]func() (TokenStanding, error), len(clients))
		for i, c := range clients {
			standings[i] = s.standing(ctx, pipe, p, c.Name, time.Unix(c.Issued, 0))
		}
		_, _ = pipe.Exec(ctx) // each answer has its own error
		for i, c := range clients {
			standing, err := standings[i]()
			if err != nil {
				return nil, err
			}
			if standing == (TokenStanding{}) {
				open = append(open, Client{Name: c.Name, Client: c.Client, Issued: time.Unix(c.Issued, 0), Used: time.Unix(c.Used, 0)})
			}
		}
		return open, nil
	})
}

// endTokens has tx end every token of a person. It fails as a whole if something else stands
// under one of the names, and then rubbish has to go first.
func (s *Store) endTokens(ctx context.Context, tx redis.Pipeliner, p Person, rubbish bool) {
	ended, open, seen, upTo := s.endedTokensKey(p), s.openTokensKey(p), s.seenTokensKey(p), s.upToKey(p)
	now := s.now()
	if rubbish {
		// T ends whatever the other three named, but for what the issuer dated later than T.
		tx.Del(ctx, ended, open, seen, upTo)
	}
	tx.ZUnionStore(ctx, ended, &redis.ZStore{Keys: []string{ended, open, seen}, Aggregate: "MAX"})
	dropExpired(ctx, tx, ended, now)
	// Longer than T: what the issuer dated later than T ends by its name alone.
	last(ctx, tx, ended, s.keepFor()+s.lifetime)
	tx.Del(ctx, open, seen, s.clientsKey(p))
	tx.ZAddGT(ctx, upTo, redis.Z{Score: float64(now.Add(clockMargin).Unix()), Member: upToMember})
	last(ctx, tx, upTo, s.keepFor())
}
