package session

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// KeySize is the length of a session key: 32 random bytes, written in standard
// base64, one key per line. `head -c 32 /dev/urandom | base64` makes one.
const KeySize = 32

// MaxKeys bounds the keys a deployment configures: the one that seals new cookies and
// those that only still open them while a rotation is under way. Every key is tried
// by its ID, never by trial decryption, but an unbounded list would be a list nobody
// prunes, and a key nobody prunes keeps its cookies usable.
const MaxKeys = 4

// keyIDSize is how much of a key's ID a sealed value carries, so the right key opens it.
const keyIDSize = 8

// sealVersion is the format of a sealed value. A value of another version does not open.
const sealVersion = 1

// Purpose is what a key derived from a session key is for. Each purpose has keys of its
// own, so a value sealed for one never opens as another.
type Purpose string

const (
	// SessionCookie seals sessions into the browser's cookie.
	SessionCookie Purpose = "session cookie"
	// LoginCookie seals a login in progress into the browser that started it.
	LoginCookie Purpose = "login cookie"
	// SessionRecord seals what the session store holds about a session.
	SessionRecord Purpose = "session record"
	// RecheckMessage seals what one pod tells the others about a call to check what is open.
	RecheckMessage Purpose = "recheck message"
)

// Keys are the session keys of a deployment, as keys derived from them for each Purpose.
// The first configured key seals everything new; every key opens what was sealed with it.
// Only krm-foyer holds them: whoever has a key can read the tokens in every cookie it
// sealed, and make cookies of their own.
type Keys struct {
	sealers map[Purpose]*Sealer
}

// For returns what seals and opens values for purpose.
func (ks *Keys) For(purpose Purpose) *Sealer {
	s := ks.sealers[purpose]
	if s == nil {
		panic(fmt.Sprintf("session: no keys for purpose %q", purpose)) // not one of the constants above
	}
	return s
}

// Sealer seals and opens values for one Purpose (AES-256-GCM).
type Sealer struct {
	purpose Purpose
	// keys are derived from the configured keys, in their order: the first seals.
	keys []key
}

type key struct {
	id   [keyIDSize]byte
	aead cipher.AEAD
}

// Why a value does not open.
var (
	// ErrUnknownKey means the value has the shape of a sealed one, and names a key that
	// is not configured. Nothing vouches for that name: anyone can write one.
	ErrUnknownKey = errors.New("sealed with a key that is not configured")
	// ErrNotSealed means the value is not one this Sealer sealed for this context.
	ErrNotSealed = errors.New("not a sealed value")
)

// Seal encrypts and authenticates plain: the format's version, the ID of the key, a
// random nonce and the ciphertext. context is authenticated with it and not in it: only
// an Open with the same context succeeds.
func (s *Sealer) Seal(plain []byte, context string) []byte {
	k := s.keys[0]
	header := append([]byte{sealVersion}, k.id[:]...)
	nonce := make([]byte, k.aead.NonceSize())
	_, _ = rand.Read(nonce) // never fails; it panics if the system has no randomness
	return k.aead.Seal(append(header, nonce...), nonce, plain, s.additionalData(context, header))
}

// Open returns what Seal sealed for context with any configured key, or ErrUnknownKey or
// ErrNotSealed.
func (s *Sealer) Open(sealed []byte, context string) ([]byte, error) {
	if len(sealed) < 1+keyIDSize || sealed[0] != sealVersion {
		return nil, ErrNotSealed
	}
	header, rest := sealed[:1+keyIDSize], sealed[1+keyIDSize:]
	k, ok := s.byID(header[1:])
	if !ok {
		return nil, ErrUnknownKey
	}
	n := k.aead.NonceSize()
	if len(rest) < n {
		return nil, ErrNotSealed
	}
	plain, err := k.aead.Open(nil, rest[:n], rest[n:], s.additionalData(context, header))
	if err != nil {
		return nil, ErrNotSealed
	}
	return plain, nil
}

// additionalData binds a ciphertext to what it is: its purpose, its context, such as the
// name of the cookie that holds it, and its version and key. The header has a fixed
// length, so no two of these run together.
func (s *Sealer) additionalData(context string, header []byte) []byte {
	return append([]byte("krm-foyer "+string(s.purpose)+"\x00"+context+"\x00"), header...)
}

// byID is the key with this ID, if one is configured.
func (s *Sealer) byID(id []byte) (key, bool) {
	for _, k := range s.keys {
		if bytes.Equal(k.id[:], id) {
			return k, true
		}
	}
	return key{}, false
}

// ParseKeys reads keys from text: one per line, in standard base64, each KeySize
// bytes, the first the one that seals. Blank lines are ignored; anything else that is
// not a key is an error, as is no key, a repeated key, or more than MaxKeys. A bad
// key never falls back to another: krm-foyer does not start without the keys it was
// given.
func ParseKeys(text []byte) (*Keys, error) {
	ks := Keys{sealers: map[Purpose]*Sealer{}}
	for _, p := range []Purpose{SessionCookie, LoginCookie, SessionRecord, RecheckMessage} {
		ks.sealers[p] = &Sealer{purpose: p}
	}
	seen := map[[KeySize]byte]bool{}
	for n, line := range strings.Split(string(text), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		raw, err := base64.StdEncoding.Strict().DecodeString(line)
		if err != nil || len(raw) != KeySize {
			// Not the line itself: it is meant to be a secret.
			return nil, fmt.Errorf("line %d is not %d bytes in standard base64", n+1, KeySize)
		}
		secret := [KeySize]byte(raw)
		if seen[secret] {
			return nil, fmt.Errorf("line %d repeats a key", n+1)
		}
		seen[secret] = true
		for _, s := range ks.sealers {
			k, err := deriveKey(raw, s.purpose)
			if err != nil {
				return nil, err
			}
			s.keys = append(s.keys, k)
		}
	}
	switch {
	case len(seen) == 0:
		return nil, errors.New("no session key")
	case len(seen) > MaxKeys:
		return nil, fmt.Errorf("%d session keys, at most %d: remove the keys whose cookies have expired", len(seen), MaxKeys)
	}
	return &ks, nil
}

// deriveKey derives the cipher and the ID that a configured key has for purpose. Neither
// is the key itself, and the ID, which every sealed value carries in the clear, is derived
// apart from the cipher's key. The labels are part of the format: with another label, what
// is sealed already no longer opens.
func deriveKey(secret []byte, purpose Purpose) (key, error) {
	enc, err := hkdf.Key(sha256.New, secret, nil, "krm-foyer "+string(purpose)+" v1 encryption", 32)
	if err != nil {
		return key{}, err
	}
	id, err := hkdf.Key(sha256.New, secret, nil, "krm-foyer "+string(purpose)+" v1 key id", keyIDSize)
	if err != nil {
		return key{}, err
	}
	block, err := aes.NewCipher(enc)
	if err != nil {
		return key{}, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return key{}, err
	}
	return key{id: [keyIDSize]byte(id), aead: aead}, nil
}
