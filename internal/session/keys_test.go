package session

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

var purposes = []Purpose{SessionCookie, LoginCookie, PodNotice, SessionRecord}

// A cookie sealed by krm-foyer 0.6.0, before keys had purposes, is still the session it
// was: an upgrade signs nobody out. Changing a label or the format fails here, and takes
// two releases (docs/several-replicas.md).
func TestOpensACookieOfTheReleaseBefore(t *testing.T) {
	const key = "c2Vzc2lvbi1rZXktZm9yLWtybS1mb3llci10ZXN0cyE=" //nolint:gosec // a test key
	// Written by 0.6.0's own code: the cookie's value, the session's ID and its CSRF token.
	sealed, err := os.ReadFile("testdata/cookie-0.6.0.txt")
	if err != nil {
		t.Fatal(err)
	}
	was := strings.Fields(string(sealed))
	c := &clock{t: time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)}
	h := newHarnessWith(t, c, parseKeys(t, keyA, key), maxAge)
	s, err := h.lookup(presented(was[0]))
	if err != nil {
		t.Fatal(err)
	}
	if s.ID != was[1] || s.CSRFToken != was[2] ||
		s.IDToken != idToken || s.Subject != "alice-sub" || !s.Expires.Equal(c.Now().Add(maxAge)) {
		t.Fatalf("it opens as another session: %+v", s)
	}
}

// What is sealed for one purpose opens for that purpose alone, even in the same context.
func TestPurposesDoNotOpenEachOther(t *testing.T) {
	ks := parseKeys(t, keyA, keyB)
	plain := []byte("plain")
	for _, from := range purposes {
		sealed := ks.For(from).Seal(plain, "context")
		for _, to := range purposes {
			got, err := ks.For(to).Open(sealed, "context")
			if from == to {
				if err != nil || !bytes.Equal(got, plain) {
					t.Errorf("%s: %q, %v", from, got, err)
				}
				continue
			}
			if err == nil {
				t.Errorf("sealed as a %s, it opens as a %s", from, to)
			}
			// Nor with the key's ID of the other purpose written over its own.
			swapped := bytes.Clone(sealed)
			copy(swapped[1:], ks.For(to).keys[0].id[:])
			if _, err := ks.For(to).Open(swapped, "context"); !errors.Is(err, ErrNotSealed) {
				t.Errorf("a %s relabelled as a %s: %v", from, to, err)
			}
		}
	}
}

// Every purpose has a key and an ID of its own, from each configured key.
func TestDerivedKeysDiffer(t *testing.T) {
	ks := parseKeys(t, keyA, keyB)
	ids := map[[keyIDSize]byte]bool{}
	ciphertexts := map[string]bool{}
	for _, p := range purposes {
		for _, k := range ks.For(p).keys {
			ids[k.id] = true
			// The same nonce and plaintext: only the key can make these differ.
			sealed := k.aead.Seal(nil, make([]byte, k.aead.NonceSize()), make([]byte, 32), nil) //nolint:gosec // never opened
			ciphertexts[string(sealed)] = true
		}
	}
	if want := 2 * len(purposes); len(ids) != want || len(ciphertexts) != want {
		t.Fatalf("%d IDs and %d ciphers, want %d of each", len(ids), len(ciphertexts), want)
	}
}

func TestOpenSaysWhy(t *testing.T) {
	ours, theirs := parseKeys(t, keyA).For(LoginCookie), parseKeys(t, keyB).For(LoginCookie)
	sealed := ours.Seal([]byte("plain"), "a")
	tampered := bytes.Clone(sealed)
	tampered[len(tampered)-1] ^= 1
	otherVersion := bytes.Clone(sealed)
	otherVersion[0]++
	for name, tc := range map[string]struct {
		value   []byte
		context string
		want    error
	}{
		"as sealed":                  {sealed, "a", nil},
		"another context":            {sealed, "b", ErrNotSealed},
		"a key that is not here":     {theirs.Seal([]byte("plain"), "a"), "a", ErrUnknownKey},
		"changed":                    {tampered, "a", ErrNotSealed},
		"another version":            {otherVersion, "a", ErrNotSealed},
		"empty":                      {nil, "a", ErrNotSealed},
		"the version alone":          {sealed[:1], "a", ErrNotSealed},
		"no nonce":                   {sealed[:1+keyIDSize], "a", ErrNotSealed},
		"part of a nonce":            {sealed[:1+keyIDSize+5], "a", ErrNotSealed},
		"a nonce and nothing sealed": {sealed[:1+keyIDSize+12], "a", ErrNotSealed},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ours.Open(tc.value, tc.context); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// Every seal has a random nonce of its own. AES-GCM needs that: two values sealed with one
// key and one nonce show each other's content, and let a third be forged.
func TestNoncesDoNotRepeat(t *testing.T) {
	const seals = 1 << 12
	ks := parseKeys(t, keyA)
	for _, p := range purposes {
		seen := map[string]bool{}
		var varies [12]map[byte]bool
		for i := range varies {
			varies[i] = map[byte]bool{}
		}
		for range seals {
			nonce := ks.For(p).Seal([]byte("the same"), "context")[1+keyIDSize:][:len(varies)]
			seen[string(nonce)] = true
			for i, b := range nonce {
				varies[i][b] = true
			}
		}
		if len(seen) != seals {
			t.Errorf("%s: %d nonces for %d seals", p, len(seen), seals)
		}
		for i, values := range varies {
			if len(values) < 200 { // of 256: 4096 random bytes miss a handful at most
				t.Errorf("%s: byte %d of the nonce takes %d values", p, i, len(values))
			}
		}
	}
}
