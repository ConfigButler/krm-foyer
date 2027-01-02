package sessionstore_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2/server"

	"github.com/ConfigButler/krm-foyer/internal/sessionstore"
)

// Whatever happens before and after, a token that a confirmed sign-out ended is never good again.
// Here people sign in and out at random, at pods with the webhook and without it, while the
// issuer's clock is off by up to the margin, steps fail, and a pod begins its account in the middle
// of a sign-out.
func TestNoEndedTokenComesBack(t *testing.T) {
	// The same histories each time.
	r := rand.New(rand.NewPCG(7, 0)) //nolint:gosec // not for a secret
	f := newFixture(t)
	with, without := f.store(func(c *sessionstore.Config) { c.TokenLifetime = lifetime }), f.store()
	begin := func() {
		if err := with.BeginTokens(context.Background()); err != nil {
			t.Error(err)
		}
	}
	type issued struct {
		sessionstore.ID // without a Handle it is kubectl's
		ended           bool
	}
	var open, ended, failed, between int // so that it is seen to try something
	for run := range 200 {
		f.server.FlushAll()
		begin()
		off := time.Duration(r.IntN(11)-5) * time.Second
		var tokens []*issued
		var history []string
		for i := range 14 {
			s, pod := with, "with the webhook"
			if r.IntN(2) == 0 {
				s, pod = without, "without it"
			}
			trouble, busy := r.IntN(5), false
			f.server.Server().SetPreHook(func(c *server.Peer, command string, args ...string) bool {
				switch {
				case busy:
				case trouble == 1 && command == "MULTI":
					between++
					busy = true
					begin()
					busy = false
				case trouble == 2 && command == "EXEC":
					failed++
					c.WriteError("EXECABORT")
					c.Flush()
					c.Close() // or this connection would still be in the step, which is not carried out
					return true
				case trouble == 3 && command == "DEL" && slices.Contains(args, prefix+":tokens-since"):
					failed++
					c.WriteError("NOPERM")
					return true
				}
				return false
			})
			did := "nothing"
			tok := token(fmt.Sprint(i), "krm-foyer", f.now.Add(off))
			tok.Expires = f.now.Add(off + lifetime).Unix()
			id := sessionstore.ID{Person: jane, Handle: fmt.Sprint(i), Token: tok}
			var err error
			switch r.IntN(8) {
			case 0, 1:
				did = "sign-in"
				if err = s.Record(t.Context(), id, f.record(8*time.Hour)); err == nil {
					tokens = append(tokens, &issued{ID: id})
				}
			case 2, 3:
				did, id.Handle = "kubectl", ""
				tokens = append(tokens, &issued{ID: id})
				if r.IntN(2) == 0 {
					did = "kubectl, seen"
					err = with.SawToken(t.Context(), jane, sessionstore.Client{Name: tok.ByID, Client: "kubectl", Issued: time.Unix(tok.Issued, 0), Used: f.now})
				}
			case 4:
				for n, k := range tokens {
					if k.Handle != "" && !k.ended && r.IntN(2) == 0 {
						did = fmt.Sprint("sign-out of ", n)
						err = s.End(t.Context(), k.ID)
						k.ended = err == nil
						break
					}
				}
			case 5:
				did = "sign-out everywhere"
				if _, err = s.EndAll(t.Context(), jane); err == nil {
					for _, k := range tokens {
						k.ended = true
					}
				}
			case 6:
				did = "begin"
				begin()
			case 7:
				d := []time.Duration{time.Second, 3 * time.Second, 11 * time.Second, time.Hour, 23 * time.Hour}[r.IntN(5)]
				did = fmt.Sprint("wait ", d)
				f.wait(d)
			}
			f.server.Server().SetPreHook(nil)
			history = append(history, fmt.Sprintf("%s %s, at a pod %s, trouble %d: %v", f.now.Format(time.DateTime), did, pod, trouble, err))

			for n, k := range tokens {
				if f.now.Add(off).Unix() >= k.Token.Expires {
					continue
				}
				got, err := with.AskToken(t.Context(), jane, k.Token.ByID, time.Unix(k.Token.Issued, 0))
				if err != nil {
					t.Fatal(err)
				}
				good := !got.Ended && !got.Unaccounted
				if good && k.ended {
					t.Fatalf("history %d, the issuer's clock off by %v: token %d has ended, and is good again\n%s", run, off, n, strings.Join(history, "\n"))
				}
				if good {
					open++
				}
				if k.ended {
					ended++
				}
			}
		}
	}
	t.Logf("%d answers about open tokens, %d about ended ones, %d failures, %d times a pod began in between", open, ended, failed, between)
	if min(open, ended, failed, between) < 100 {
		t.Error("that is too little to show anything")
	}
}
