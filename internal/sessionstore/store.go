// Package sessionstore records open sessions in Valkey, so that every krm-foyer pod knows
// which sessions are still there. A session without a record has ended. The session itself
// stays sealed in the browser's cookie: nothing in the store signs anybody in, and a record
// written by somebody without the session keys does not open.
//
// A person has one index, and one record for each open session:
//
//	<prefix>:{<person>}:sessions          the handles of the open sessions, by when they end
//	<prefix>:{<person>}:session:<handle>  one Record, sealed for this name
//
// A session is open only if it is in the index and its record opens. So removing the index
// ends every session of a person, and whatever reads the store has to look at both.
//
// What it knows about tokens is beside them (tokens.go).
//
// All of it expires by itself. The braces put the keys of one person in one slot of a
// cluster, so that they can change in one step. docs/design.md, "Sessions in Valkey", is
// the contract.
package sessionstore

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"slices"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/logging"
	"github.com/redis/go-redis/v9/maintnotifications"
)

// ErrEnded means that the store answered, and the session is not open: it was ended, it
// expired, it never had a record, or what stands under its name is not a record krm-foyer
// wrote there. Any other error means that the store could not be asked.
var ErrEnded = errors.New("the session has ended")

// Person names whose session it is: a hash, so that the store holds no name. Somebody who
// knows a person's issuer and subject can compute it, and find how many sessions they have.
type Person string

// PersonOf is the Person with this issuer and subject. It depends on those two alone, so
// that anything that reads a verified token can find the person's sessions.
func PersonOf(issuer, subject string) Person {
	h := sha256.New()
	h.Write([]byte("krm-foyer person\x00"))
	// The length first, so that no other issuer and subject run together to the same text.
	_ = binary.Write(h, binary.BigEndian, uint64(len(issuer))) // a hash never fails to write
	h.Write([]byte(issuer))
	h.Write([]byte(subject))
	return Person(base64.RawURLEncoding.EncodeToString(h.Sum(nil)))
}

// ID names one session.
type ID struct {
	Person Person
	// Handle is the session's own opaque name (session.Session.Handle), never its ID.
	Handle string
	// Token is the session's token, for Record and End. It is zero if nobody asks about tokens.
	Token Token
}

// Record is what the store holds about an open session.
type Record struct {
	// Began and Ends are when the session began, and when it ends however busy it is.
	Began, Ends time.Time
	// Used is when a request last used the session, give or take a few minutes.
	Used time.Time
	// Device is the browser and the system, as DeviceOf names them.
	Device string
}

// Open is an open session, as List returns it.
type Open struct {
	Handle string
	Record
}

// Sealer seals and opens the records. session.Keys gives one.
type Sealer interface {
	Seal(plain []byte, context string) []byte
	Open(sealed []byte, context string) ([]byte, error)
}

// Config is what a Store needs.
type Config struct {
	// Address is the host and port of Valkey.
	Address string
	// Username and Password are krm-foyer's own user there. An empty Username is the
	// default user.
	Username, Password string
	// TLS is how the server is checked. Nil means a connection without TLS.
	TLS *tls.Config
	// KeyPrefix starts the name of every key.
	KeyPrefix string
	// Sealer seals the records.
	Sealer Sealer
	// TokenLifetime is how long the issuer's tokens last at most. With it the store also keeps
	// account of the tokens that were ended; zero keeps none. An older token is refused (AskToken).
	TokenLifetime time.Duration
	// Now is the clock. Nil means time.Now.
	Now func() time.Time
}

// Store is the sessions recorded in one Valkey. Its methods wait no longer than their
// context does, and can be called at the same time.
type Store struct {
	// asking is for Ask alone: a crowd that signs in or out does not keep it waiting. tokens is
	// for AskToken alone, client is for everything else, and fresh makes a new connection for each
	// call (first).
	asking, tokens, client, fresh *redis.Client
	prefix                        string
	sealer                        Sealer
	now                           func() time.Time
	lifetime                      time.Duration
}

// keyPrefix is what a key prefix may be. Braces would move the part of a name that
// decides its slot.
var keyPrefix = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)

const (
	// Questions is how many calls of Ask can be under way at once, and as many of AskToken, and
	// Writes how many of all others together, without one waiting for a connection of another. Each can have a second
	// attempt under way, and leave a first one behind that still waits for its answer.
	Questions, Writes = 32, 16
	// spare is how many connections there can be beyond that.
	spare = 8
	// idleFor is how long a connection is kept that nobody uses (first). Until then as many are
	// kept as can be in use: a new one costs a handshake, far more than a question does.
	idleFor = 5 * time.Second
	// maxRecord is how long a sealed record can be: several times what one is now, for what a
	// later version adds. Nothing longer is read from the store, whoever wrote it there.
	maxRecord = 1024
)

// New returns the Store for cfg. It does not connect yet: Check does.
func New(cfg Config) (*Store, error) {
	if cfg.Address == "" {
		return nil, errors.New("no address")
	}
	if !keyPrefix.MatchString(cfg.KeyPrefix) {
		return nil, fmt.Errorf("the key prefix must be 1 to 64 letters, digits, or any of _ . : -, got %q", cfg.KeyPrefix)
	}
	if cfg.Sealer == nil {
		return nil, errors.New("nothing to seal records with")
	}
	if cfg.TokenLifetime < 0 {
		return nil, fmt.Errorf("the lifetime of a token must not be negative, got %v", cfg.TokenLifetime)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	// The library writes its own lines to stderr. Whoever calls the Store reports its errors.
	logging.Disable()
	connect := func(connections, idle int, idleFor time.Duration) *redis.Client {
		return redis.NewClient(&redis.Options{
			Addr: cfg.Address, Username: cfg.Username, Password: cfg.Password, Dialer: dialer(cfg.TLS),
			// A context bounds every call, the wait for a connection included.
			ContextTimeoutEnabled: true,
			// A connection that is refused is an answer: with the library's five tries, whoever
			// finds out that Valkey is gone waits 0.4 seconds for it.
			DialerRetries: 1,
			PoolSize:      connections, MaxIdleConns: idle, ConnMaxIdleTime: idleFor, PipelinePoolSize: -1,
			// What is tried again, and how often, is for first and repeat to say.
			MaxRetries:     -1,
			ReadBufferSize: 4096, WriteBufferSize: 4096,
			// Two things the library does on a new connection that krm-foyer has no use for,
			// and that its user would need more commands for.
			DisableIdentity:          true,
			MaintNotificationsConfig: &maintnotifications.Config{Mode: maintnotifications.ModeDisabled},
		})
	}
	return &Store{
		asking: connect(2*Questions, Questions, idleFor),
		tokens: connect(2*Questions, Questions, idleFor),
		client: connect(2*Writes+spare, Writes, idleFor),
		fresh:  connect(2*Questions+Writes+spare, 1, 1),
		prefix: cfg.KeyPrefix, sealer: cfg.Sealer, now: now, lifetime: cfg.TokenLifetime,
	}, nil
}

// dialer connects as the library does by itself, but each time from a source port at random.
//
// LocalAddr is what does that, and it has to stay. Without it Linux takes one port after the
// other, and after an outage of Valkey some of them lead nowhere for up to two minutes: where a
// cluster does not refuse connections to a Service without a pod, its nodes remember those that
// were tried (conntrack), and a new one from the same port goes where the old one went. Both
// attempts at a login would then come from such ports.
func dialer(secure *tls.Config) func(ctx context.Context, network, addr string) (net.Conn, error) {
	d := &net.Dialer{
		LocalAddr: &net.TCPAddr{},
		// These are the library's own.
		Timeout:         5 * time.Second,
		KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: 30 * time.Second, Interval: 5 * time.Second, Count: 3},
	}
	if secure == nil {
		return d.DialContext
	}
	return (&tls.Dialer{NetDialer: d, Config: secure}).DialContext
}

// Close closes the connections.
func (s *Store) Close() error {
	return errors.Join(s.asking.Close(), s.tokens.Close(), s.client.Close(), s.fresh.Close())
}

// recordKey and indexKey name what there is about sessions. Another kind of record about a
// person stands beside them: <prefix>:{<person>}:<kind>.
func (s *Store) recordKey(id ID) string {
	return s.personKey(id.Person) + "session:" + id.Handle
}

func (s *Store) indexKey(p Person) string {
	return s.personKey(p) + "sessions"
}

func (s *Store) personKey(p Person) string {
	return s.prefix + ":{" + string(p) + "}:"
}

// Record adds an open session, or replaces its record. The record removes itself at
// rec.Ends, and the index when the last session in it ends.
//
// It may be written twice: if the connection breaks before the answer comes, it is sent again
// (repeat). An EndAll can come between the two, and then the session is open after it. That is
// a login that was still going on, and nobody has its cookie before Record returns. It is never
// hidden: the record and its place in the index are written in one step.
//
// Once Record has succeeded, nothing of it is carried out any more. What was sent on a
// connection that broke can arrive minutes later, when the session may have ended already, and
// would bring it back. So each attempt first has the server watch the record, and waits for the
// answer: then the server drops the attempt if the record was written since, by another one.
func (s *Store) Record(ctx context.Context, id ID, rec Record) error {
	now := s.now()
	left := rec.Ends.Sub(now)
	if left <= 0 {
		return errors.New("the session ends before it can be recorded")
	}
	// Whole seconds, rounded up: a record never goes before its session.
	expire := (left + time.Second - 1).Truncate(time.Second)
	index, sealed := s.indexKey(id.Person), s.seal(id, rec)
	if len(sealed) > maxRecord {
		return fmt.Errorf("the record is %d bytes, at most %d", len(sealed), maxRecord)
	}
	record := func(tx redis.Pipeliner) {
		tx.Set(ctx, s.recordKey(id), sealed, expire)
		tx.ZAdd(ctx, index, redis.Z{Score: float64(rec.Ends.Unix()), Member: id.Handle})
		tx.ZRemRangeByScore(ctx, index, "-inf", "("+strconv.FormatInt(now.Unix(), 10))
		// The first sets an expiry on an index without one, the second moves it only later.
		tx.ExpireNX(ctx, index, expire)
		tx.ExpireGT(ctx, index, expire)
		if names := id.Token.names(); s.keepsTokens() && len(names) > 0 {
			s.addTokens(ctx, tx, s.openTokensKey(id.Person), id.Token.Expires, names...)
			// An EndAll that came between may have ended it: see above. And an issuer may give
			// out a token again that ended before.
			tx.ZRem(ctx, s.endedTokensKey(id.Person), names)
		}
	}
	err := s.write(ctx, s.recordKey(id), only(record))
	if wrongType(err) {
		// Somebody else wrote something there, over the index or a set of tokens. No session of
		// this person is open while there is no index, so a new one takes nothing away, and without
		// one they could not sign in until it expires, if it does. Of two logins that find it at
		// the same moment, one can end the other's session.
		err = s.write(ctx, s.recordKey(id), only(func(tx redis.Pipeliner) { tx.Del(ctx, misplacedKeys(err)...); record(tx) }))
	}
	return err
}

// Ask returns the record of a session that is open, and ErrEnded for one that is not. A
// session is open only if both its record and its place in the index are there, so
// whichever of them gets lost, the session ends.
func (s *Store) Ask(ctx context.Context, id ID) (Record, error) {
	return first(ctx, s.asking, s.fresh, func(ctx context.Context, c *redis.Client) (Record, error) {
		pipe := c.Pipeline()
		get, place := s.read(ctx, pipe, id), pipe.ZScore(ctx, s.indexKey(id.Person), id.Handle)
		_, _ = pipe.Exec(ctx) // each answer has its own error
		sealed, err := get.Bytes()
		if err := answer(err); err != nil {
			return Record{}, err
		}
		if err := answer(place.Err()); err != nil {
			return Record{}, err
		}
		return s.open(id, sealed)
	})
}

// read asks for a record, and for no more than one can be. What is longer is cut off, and
// then does not open. One that is not there is empty, and does not open either.
func (s *Store) read(ctx context.Context, pipe redis.Pipeliner, id ID) *redis.StringCmd {
	return pipe.GetRange(ctx, s.recordKey(id), 0, maxRecord-1)
}

// answer tells an answer that means "not there" from a question that failed. A value of
// another type is not a record of ours, so it is not there either.
func answer(err error) error {
	if errors.Is(err, redis.Nil) || wrongType(err) {
		return ErrEnded
	}
	return err
}

// wrongType is that there is something under this name that krm-foyer did not write.
func wrongType(err error) bool { return redis.HasErrorPrefix(err, "WRONGTYPE") }

// Used replaces the record of a session that is still open, to say when it was last used.
// It never brings one back that has ended, and never makes one last longer.
func (s *Store) Used(ctx context.Context, id ID, rec Record) error {
	_, err := first(ctx, s.client, s.fresh, func(ctx context.Context, c *redis.Client) (struct{}, error) {
		err := c.SetArgs(ctx, s.recordKey(id), s.seal(id, rec), redis.SetArgs{Mode: "XX", KeepTTL: true}).Err()
		return struct{}{}, answer(err)
	})
	return err
}

// End ends one session. Ending one that is not open is no error.
func (s *Store) End(ctx context.Context, id ID) error {
	names, ended := id.Token.names(), s.endedTokensKey(id.Person)
	fill := func(tx redis.Pipeliner) *redis.IntCmd {
		record := tx.Del(ctx, s.recordKey(id))
		tx.ZRem(ctx, s.indexKey(id.Person), id.Handle)
		if s.keepsTokens() && len(names) > 0 {
			s.addTokens(ctx, tx, ended, id.Token.Expires, names...)
			tx.ZRem(ctx, s.openTokensKey(id.Person), names)
		}
		s.forgetOpenTokens(ctx, tx, id.Person)
		return record
	}
	if err := s.disownTokens(ctx); err != nil {
		return err
	}
	record, err := step(ctx, s, fill)
	if keys := misplacedKeys(err); slices.Contains(keys, ended) {
		// What is there is not ours, and the token has to end.
		record, err = step(ctx, s, func(tx redis.Pipeliner) *redis.IntCmd { tx.Del(ctx, ended); return fill(tx) })
	}
	if wrongType(err) {
		// What is there is no index, so the session has no place in one, or no set of open tokens.
		// Its record is gone: a command that fails takes nothing back of the others in its step.
		return record.Err()
	}
	return err
}

// step does everything fill asks for, or nothing, and returns what fill did. It may run twice,
// also at the same time, and once more later than step returns (first): so it is for what does no
// harm then, which ending sessions does not.
func step[T any](ctx context.Context, s *Store, fill func(tx redis.Pipeliner) T) (T, error) {
	return first(ctx, s.client, s.fresh, func(ctx context.Context, c *redis.Client) (filled T, err error) {
		commands, err := c.TxPipelined(ctx, func(tx redis.Pipeliner) error { filled = fill(tx); return nil })
		return filled, why(commands, err)
	})
}

// write has do look at what there is, and then do everything it fills in, or nothing, and
// nothing if key was written since the attempt began. Two attempts may ask for that to be
// watched, and only the one that is answered first ever sends the rest.
func (s *Store) write(ctx context.Context, key string, do func(c *redis.Tx, fill func(func(redis.Pipeliner)) error) error) error {
	var chosen atomic.Pointer[redis.Client]
	_, err := first(ctx, s.client, s.fresh, func(ctx context.Context, c *redis.Client) (struct{}, error) {
		return struct{}{}, c.Watch(ctx, func(tx *redis.Tx) error {
			if !chosen.CompareAndSwap(nil, c) && chosen.Load() != c {
				return errNotChosen
			}
			return do(tx, func(fill func(redis.Pipeliner)) error {
				commands, err := tx.TxPipelined(ctx, func(tx redis.Pipeliner) error { fill(tx); return nil })
				return why(commands, err)
			})
		}, key)
	})
	return err
}

// only is a write that looks at nothing first.
func only(what func(redis.Pipeliner)) func(*redis.Tx, func(func(redis.Pipeliner)) error) error {
	return func(_ *redis.Tx, fill func(func(redis.Pipeliner)) error) error { return fill(what) }
}

// errNotChosen is that another attempt does what this one would do.
var errNotChosen = errors.New("another attempt was answered first")

// why is the error that says why a step did not happen, or not all of it.
func why(commands []redis.Cmder, err error) error {
	const aborted = "EXECABORT"
	if redis.HasErrorPrefix(err, aborted) {
		// One of the commands was refused before that, such as with a NOPERM.
		for _, c := range commands {
			if why := c.Err(); why != nil && !redis.HasErrorPrefix(why, aborted) {
				return why
			}
		}
	}
	var keys []string
	for _, c := range commands {
		if args := c.Args(); wrongType(c.Err()) && len(args) > 1 {
			if key, ok := args[1].(string); ok && !slices.Contains(keys, key) {
				keys = append(keys, key)
			}
		}
	}
	if len(keys) > 0 {
		return &misplaced{error: err, keys: keys}
	}
	return err
}

// misplaced is an error of a step whose commands found something else under these keys than
// what krm-foyer keeps there. The other commands were carried out.
type misplaced struct {
	error
	keys []string
}

func (m *misplaced) Unwrap() error { return m.error }

// misplacedKeys are the keys that err is about, if it is a misplaced.
func misplacedKeys(err error) []string {
	var m *misplaced
	if errors.As(err, &m) {
		return m.keys
	}
	return nil
}

// first does something with a usual connection. If no answer comes in half the time there is, it
// does it with a fresh one too, and takes the answer that comes first. When Valkey's node is lost
// or another takes over, the idle connections lead nowhere, and nothing says so: there can be
// many, and each would cost a login, or have a question pass for a Valkey that is down. A Valkey
// that is only slow still has all the time. Connections that were idle for idleFor are not used
// again, so hardly anybody waits for one that leads nowhere.
//
// Giving up on a connection takes nothing back that was sent on it. The network can hold it for
// minutes, and then Valkey carries it out.
func first[T any](ctx context.Context, usual, fresh *redis.Client, do func(context.Context, *redis.Client) (T, error)) (T, error) {
	type result struct {
		value T
		err   error
	}
	results := make(chan result, 2)
	start := func(c *redis.Client) {
		go func() {
			value, err := repeat(ctx, c, do)
			results <- result{value, err}
		}()
	}
	var silent <-chan time.Time
	if deadline, ok := ctx.Deadline(); ok {
		half := time.NewTimer(time.Until(deadline) / 2)
		defer half.Stop()
		silent = half.C
	}
	start(usual)
	var failed []result
	for under := 1; under > 0; {
		select {
		case <-silent:
			start(fresh)
			under++
		case r := <-results:
			under--
			if r.err == nil || errors.Is(r.err, ErrEnded) {
				return r.value, r.err
			}
			// Also if it was refused: a server that takes no more connections, or no longer this
			// password, refuses the fresh one, and may still answer on the usual one.
			if !errors.Is(r.err, errNotChosen) {
				failed = append(failed, r)
			}
		}
	}
	return failed[0].value, failed[0].err
}

// repeat does something again if the connection turned out to be broken, or if an earlier
// attempt at the same step came between. A restart of Valkey breaks every connection that was
// idle, and over TLS each is found out only when it is used. So it tries more often than there
// are idle connections.
func repeat[T any](ctx context.Context, c *redis.Client, do func(context.Context, *redis.Client) (T, error)) (value T, err error) {
	for range Questions + 2 {
		value, err = do(ctx, c)
		if !slices.ContainsFunc([]error{io.EOF, io.ErrUnexpectedEOF, syscall.ECONNRESET, syscall.EPIPE, redis.TxFailedErr},
			func(again error) bool { return errors.Is(err, again) }) {
			break
		}
	}
	return value, err
}

// batch is how many keys one command names.
const batch = 500

// EndAll ends every session of a person in one step, however many there are, and returns
// their handles. A login that is recorded after that step is a new session, and stays. The
// handles are missing if the step ran twice, or if what was there is no index.
//
// With a TokenLifetime it also ends every token of the person: those it knows by name, and
// whatever was issued until now. Without one it ends no token, and makes sure that no other
// krm-foyer says it knows of every sign-out (disownTokens). So does End.
//
// An error means that it is not known whether it happened: only the answer may be lost.
// Ending them again is always right, and then succeeds.
func (s *Store) EndAll(ctx context.Context, p Person) ([]string, error) {
	index := s.indexKey(p)
	type ending struct {
		members *redis.StringSliceCmd
		removed *redis.IntCmd
	}
	if err := s.disownTokens(ctx); err != nil {
		return nil, err
	}
	did, err := step(ctx, s, func(tx redis.Pipeliner) ending {
		e := ending{tx.ZRange(ctx, index, 0, -1), tx.Del(ctx, index)}
		if s.keepsTokens() {
			s.endTokens(ctx, tx, p, false)
		}
		s.forgetOpenTokens(ctx, tx, p)
		return e
	})
	handles := did.members.Val()
	if keys := misplacedKeys(err); len(keys) > 0 {
		err = did.removed.Err() // what was no index is gone
		if slices.ContainsFunc(keys, func(key string) bool { return key != index }) {
			_, err = step(ctx, s, func(tx redis.Pipeliner) struct{} { s.endTokens(ctx, tx, p, true); return struct{}{} })
		}
	}
	if err != nil {
		return nil, err
	}
	// That was the step: without a place in the index, none of them is open. Their records
	// mean nothing now, and would expire. So it is no failure if this does not remove them.
	pipe := s.client.Pipeline()
	for some := range slices.Chunk(handles, batch) {
		keys := make([]string, len(some))
		for i, h := range some {
			keys[i] = s.recordKey(ID{Person: p, Handle: h})
		}
		pipe.Del(ctx, keys...)
	}
	if pipe.Len() > 0 {
		_, _ = pipe.Exec(ctx)
	}
	return handles, nil
}

// List returns a person's open sessions, at most limit of them, and how many there are in
// all. The one that ends last comes first: that is the latest login, unless the lifetime
// of a session was changed meanwhile.
func (s *Store) List(ctx context.Context, p Person, limit int) (open []Open, total int, err error) {
	index, now := s.indexKey(p), s.now()
	type page struct {
		handles []string
		count   int64
	}
	found, err := first(ctx, s.client, s.fresh, func(ctx context.Context, c *redis.Client) (page, error) {
		pipe := c.Pipeline()
		members := pipe.ZRangeArgs(ctx, redis.ZRangeArgs{Key: index, Start: 0, Stop: limit - 1, Rev: true})
		count := pipe.ZCount(ctx, index, "("+strconv.FormatInt(now.Unix(), 10), "+inf")
		_, err := pipe.Exec(ctx)
		return page{members.Val(), count.Val()}, answer(err)
	})
	if errors.Is(err, ErrEnded) {
		return nil, 0, nil // no index, so no sessions
	}
	if err != nil {
		return nil, 0, err
	}
	handles := found.handles
	if len(handles) == 0 {
		return nil, 0, nil
	}
	gets, _ := first(ctx, s.client, s.fresh, func(ctx context.Context, c *redis.Client) ([]*redis.StringCmd, error) {
		pipe := c.Pipeline()
		gets := make([]*redis.StringCmd, len(handles))
		for i, h := range handles {
			gets[i] = s.read(ctx, pipe, ID{Person: p, Handle: h})
		}
		_, err := pipe.Exec(ctx)
		return gets, err // each answer has its own, too
	})
	total = int(found.count)
	for i, h := range handles {
		sealed, err := gets[i].Bytes()
		err = answer(err)
		var rec Record
		if err == nil {
			rec, err = s.open(ID{Person: p, Handle: h}, sealed)
		}
		switch {
		case err != nil && !errors.Is(err, ErrEnded):
			return nil, 0, err
		case err == nil && now.Before(rec.Ends):
			open = append(open, Open{Handle: h, Record: rec})
		case err != nil:
			total-- // in the index, and not a session all the same
		}
	}
	return open, max(total, len(open)), nil
}

// Check does everything a Store does, on a person who does not exist, and returns what
// went wrong first. So a user who may not do one of them, a full server or a read-only
// replica is found out before krm-foyer serves, and not at the first logout.
//
// What it does with tokens goes on beside the rest, and so it takes hardly longer with them: ctx
// has to last for about twenty answers of Valkey, one after the other.
func (s *Store) Check(ctx context.Context) error {
	p := PersonOf("", rand.Text()) // an issuer is never empty
	now := s.now()
	rec := Record{Began: now, Ends: now.Add(time.Minute), Used: now}
	one, other := ID{Person: p, Handle: "one"}, ID{Person: p, Handle: "other"}
	type check struct {
		name string
		do   func() error
	}
	if s.keepsTokens() {
		one.Token = Token{ByTime: NameToken("", "check", now), Issued: now.Unix(), Expires: rec.Ends.Unix()}
	}
	run := func(checks ...check) error {
		for _, step := range checks {
			if err := step.do(); err != nil {
				return fmt.Errorf("could not %s: %w", step.name, err)
			}
		}
		return nil
	}
	tokens := make(chan error, 1)
	go func() {
		if !s.keepsTokens() {
			tokens <- nil
			return
		}
		tokens <- run(
			check{"say since when it knows of ended tokens", func() error { return s.BeginTokens(ctx) }},
			check{"record who uses a token", func() error {
				return s.SawToken(ctx, p, Client{Name: NameToken("seen", "", now), Client: "check", Issued: now, Used: now})
			}},
			check{"list who uses tokens", func() error { _, err := s.Clients(ctx, p); return err }},
			check{"ask about a token", func() error { _, err := s.AskToken(ctx, p, one.Token.ByTime, now); return err }},
		)
	}()
	err := run(
		check{"record a session", func() error { return s.Record(ctx, one, rec) }},
		check{"record another", func() error { return s.Record(ctx, other, rec) }},
		check{"read it", func() error { _, err := s.Ask(ctx, one); return err }},
		check{"change it", func() error { return s.Used(ctx, one, rec) }},
		check{"remove it", func() error { return s.End(ctx, one) }},
		check{"list sessions", func() error { _, _, err := s.List(ctx, p, 1); return err }},
	)
	if err := cmp.Or(err, <-tokens); err != nil {
		return err
	}
	if err := run(check{"remove all sessions", func() error { _, err := s.EndAll(ctx, p); return err }}); err != nil {
		return err
	}
	if s.keepsTokens() {
		// Nobody has these tokens. Their keys would go by themselves, after a day or so.
		s.client.Del(ctx, s.endedTokensKey(p), s.upToKey(p))
	}
	return nil
}

// content is a Record as it is sealed. Times are Unix seconds. A record of a newer
// krm-foyer may hold more, and still opens: pods of two versions share the store while one
// replaces the other.
type content struct {
	Began  int64  `json:"iat"`
	Ends   int64  `json:"exp"`
	Used   int64  `json:"used"`
	Device string `json:"device,omitempty"`
}

// seal seals rec for the name it is stored under, so it opens under no other.
func (s *Store) seal(id ID, rec Record) []byte {
	plain, err := json.Marshal(content{Began: rec.Began.Unix(), Ends: rec.Ends.Unix(), Used: rec.Used.Unix(), Device: rec.Device})
	if err != nil {
		panic(err) // three numbers and a string always marshal
	}
	return s.sealer.Seal(plain, s.recordKey(id))
}

// open returns what seal sealed for the same name, or ErrEnded.
func (s *Store) open(id ID, sealed []byte) (Record, error) {
	plain, err := s.sealer.Open(sealed, s.recordKey(id))
	if err != nil {
		return Record{}, ErrEnded
	}
	var c content
	if json.Unmarshal(plain, &c) != nil || c.Ends == 0 {
		return Record{}, ErrEnded
	}
	return Record{Began: time.Unix(c.Began, 0), Ends: time.Unix(c.Ends, 0), Used: time.Unix(c.Used, 0), Device: c.Device}, nil
}
