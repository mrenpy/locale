// Package totp makes and checks the one-time codes of authenticator apps
// (RFC 6238, as Google Authenticator, Aegis and the like use it): six
// digits, a new one every 30 seconds, worked out from a secret the app took
// once from a QR code. It also makes recovery codes, for when the phone with
// the app is lost.
package totp

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"time"
)

const (
	Digits = 6  // in a code
	Period = 30 // seconds a code lasts
	skew   = 1  // periods either side of now a code is still taken for: clocks drift, people type slowly

	secretBytes   = 20 // 160 bits, as RFC 4226 recommends
	RecoveryCount = 10 // recovery codes made at once
	recoveryChars = 10 // letters and digits in one, 50 bits
)

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewSecret returns a fresh random secret, in base32 as apps take it: 32
// letters and digits.
func NewSecret() (string, error) {
	b := make([]byte, secretBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return b32.EncodeToString(b), nil
}

// ValidSecret says whether s is a secret NewSecret could have made: base32
// would also take a letter more, and drop its bits.
func ValidSecret(s string) bool {
	b, err := b32.DecodeString(s)
	return err == nil && len(b) == secretBytes && len(s) == b32.EncodedLen(secretBytes)
}

// Step is the period t falls in.
func Step(t time.Time) int64 { return t.Unix() / Period }

// Code is the code of a secret for the period t falls in.
func Code(secret string, t time.Time) (string, error) {
	key, err := b32.DecodeString(secret)
	if err != nil {
		return "", err
	}
	return code(key, Step(t)), nil
}

func code(key []byte, step int64) string {
	m := hmac.New(sha1.New, key)
	_ = binary.Write(m, binary.BigEndian, step)
	sum := m.Sum(nil)
	at := sum[len(sum)-1] & 0x0f
	n := binary.BigEndian.Uint32(sum[at:at+4]) & 0x7fffffff
	return fmt.Sprintf("%0*d", Digits, n%1000000)
}

// Check checks a code against a secret at time t. A code is taken only for
// a period after last — the latest period a code was taken for — so one
// seen over someone's shoulder, or sent twice, does not work again. It
// returns the period the code was for, to be kept as the new last.
func Check(secret, given string, t time.Time, last int64) (step int64, ok bool) {
	given = strings.TrimSpace(given)
	key, err := b32.DecodeString(secret)
	if err != nil || len(given) != Digits {
		return 0, false
	}
	now := Step(t)
	for s := now - skew; s <= now+skew; s++ {
		if s > last && hmac.Equal([]byte(code(key, s)), []byte(given)) {
			return s, true
		}
	}
	return 0, false
}

// LooksLikeCode says whether what someone typed is meant as a code from the
// app rather than a recovery code: digits only, spaces aside.
func LooksLikeCode(s string) bool {
	s = strings.ReplaceAll(strings.TrimSpace(s), " ", "")
	if len(s) != Digits {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// URI is the otpauth address an app takes a secret from, through a QR code
// or pasted: it names the site (issuer) and the account, so that the app
// can tell them apart.
func URI(issuer, account, secret string) string {
	v := url.Values{}
	v.Set("secret", secret)
	v.Set("issuer", issuer)
	v.Set("algorithm", "SHA1")
	v.Set("digits", fmt.Sprint(Digits))
	v.Set("period", fmt.Sprint(Period))
	label := url.PathEscape(issuer + ":" + account)
	return "otpauth://totp/" + label + "?" + v.Encode()
}

// ---------- recovery codes ----------

// recoveryAlphabet has no letters that look alike: no 0/o, 1/l/i.
const recoveryAlphabet = "abcdefghjkmnpqrstuvwxyz23456789"

// NewRecoveryCodes returns fresh recovery codes, written as people are shown
// them: "abcde-fghjk". Each works once, in place of a code from the app.
func NewRecoveryCodes() ([]string, error) {
	out := make([]string, RecoveryCount)
	b := make([]byte, recoveryChars)
	for i := range out {
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
		var c strings.Builder
		for j, x := range b {
			if j == recoveryChars/2 {
				c.WriteByte('-')
			}
			// 256 is not a multiple of the alphabet's 31 letters; the slight
			// lean towards the first few costs well under a bit of 50
			c.WriteByte(recoveryAlphabet[int(x)%len(recoveryAlphabet)])
		}
		out[i] = c.String()
	}
	return out, nil
}

// HashRecovery is how a recovery code is kept: only its hash is stored, so
// a copy of the database gives none away. The codes are random and long
// enough that a fast hash will do. Case, spaces and dashes do not matter.
func HashRecovery(code string) string {
	code = strings.ToLower(code)
	code = strings.NewReplacer(" ", "", "-", "", "\t", "").Replace(code)
	sum := sha256.Sum256([]byte("locale recovery code:" + code))
	return hex.EncodeToString(sum[:])
}
