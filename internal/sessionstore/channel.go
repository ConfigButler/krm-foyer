package sessionstore

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/redis/go-redis/v9"
)

// Channel is the one way in which pods tell each other something: what one publishes, the others
// hear if they listen at that moment, and nobody hears later. So it is only for what a pod can do
// without: here, that somebody asked to check what is open (docs/live-access.md). Valkey keeps
// nothing of it. A Store that has no use for it needs no right to it either.
type Channel struct {
	store *Store
	name  string
}

const (
	// askEvery is how often a listener that hears nothing asks Valkey whether it is still there,
	// and Silence after how long without a word its connection counts as lost: when Valkey's node
	// is gone, or the network dropped the connection, nothing else says so.
	askEvery = time.Second
	Silence  = 3 * time.Second
	// maxMessage is how long a message can be. Whoever may publish can write a longer one.
	maxMessage = 256 << 10
)

// Channel is the channel <prefix>:<name>.
func (s *Store) Channel(name string) *Channel {
	return &Channel{store: s, name: s.prefix + ":" + name}
}

// Name is the whole name of the channel, which is another one for each key prefix.
func (c *Channel) Name() string { return c.name }

// Publish has Valkey pass message on to whoever listens now. It may do so twice. Without an
// error, Valkey did it.
func (c *Channel) Publish(ctx context.Context, message []byte) error {
	if len(message) > maxMessage {
		return fmt.Errorf("the message is %d bytes, at most %d", len(message), maxMessage)
	}
	_, err := first(ctx, c.store.client, c.store.fresh, func(ctx context.Context, conn *redis.Client) (struct{}, error) {
		return struct{}{}, conn.Publish(ctx, c.name, message).Err()
	})
	return err
}

// Listen gives every message to heard, one at a time, until ctx ends or the connection is lost,
// and returns why. It calls listening each time Valkey confirms that it will send what is
// published from then on: what came before that was not heard.
func (c *Channel) Listen(ctx context.Context, listening func(), heard func(message []byte)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// On a connection of its own, from a source port at random like all of them (dialer).
	sub := c.store.client.Subscribe(ctx, c.name)
	defer func() { _ = sub.Close() }()
	last := time.Now()
	for {
		got, err := sub.ReceiveTimeout(ctx, askEvery)
		var late net.Error
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.As(err, &late) && late.Timeout():
			if time.Since(last) >= Silence {
				return fmt.Errorf("nothing was heard for %v", Silence)
			}
			if err := sub.Ping(ctx); err != nil {
				return err
			}
			continue
		case err != nil:
			return err
		}
		last = time.Now()
		switch got := got.(type) {
		case *redis.Subscription:
			// Also if the library connected again by itself.
			listening()
		case *redis.Message:
			if len(got.Payload) <= maxMessage {
				heard([]byte(got.Payload))
			}
		}
	}
}
