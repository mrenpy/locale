package totp

import (
	"encoding/base32"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The codes are those of RFC 6238 (its SHA-1 vectors, the last six digits
// of the eight there): the same an authenticator app shows.
func TestCodesAreThoseOfTheRFC(t *testing.T) {
	secret := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString([]byte("12345678901234567890"))
	for _, c := range []struct {
		unix int64
		want string
	}{
		{59, "287082"},
		{1111111109, "081804"},
		{1111111111, "050471"},
		{1234567890, "005924"},
		{2000000000, "279037"},
		{20000000000, "353130"},
	} {
		got, err := Code(secret, time.Unix(c.unix, 0))
		if err != nil || got != c.want {
			t.Errorf("at %d: %q, %v; want %q", c.unix, got, err, c.want)
		}
	}
}

// A code is taken for its own period and the ones either side, and only
// once: not again, and not for a period before one already used.
func TestACodeWorksOnce(t *testing.T) {
	secret, err := NewSecret()
	if err != nil || !ValidSecret(secret) || len(secret) != 32 {
		t.Fatalf("secret %q, %v", secret, err)
	}
	now := time.Unix(1_800_000_000, 0)
	code, _ := Code(secret, now)
	step, ok := Check(secret, code, now, 0)
	if !ok || step != Step(now) {
		t.Fatalf("the code of now: %d, %v", step, ok)
	}
	if _, ok := Check(secret, code, now, step); ok {
		t.Errorf("the same code taken twice")
	}
	// half a minute late, or early, is still fine; a minute and a half is not
	if _, ok := Check(secret, code, now.Add(Period*time.Second), 0); !ok {
		t.Errorf("a code from the period before refused")
	}
	if _, ok := Check(secret, code, now.Add(-Period*time.Second), 0); !ok {
		t.Errorf("a code from the period after refused")
	}
	if _, ok := Check(secret, code, now.Add(3*Period*time.Second), 0); ok {
		t.Errorf("a code from three periods ago taken")
	}
	// a later code once used, an earlier one is not taken
	later, _ := Code(secret, now.Add(Period*time.Second))
	if step, ok := Check(secret, later, now, 0); !ok || step != Step(now)+1 {
		t.Fatalf("the next period's code: %d, %v", step, ok)
	}
	if _, ok := Check(secret, code, now, Step(now)+1); ok {
		t.Errorf("an earlier code taken after a later one")
	}
	for _, bad := range []string{"", "12345", "1234567", "abcdef", strings.Repeat("0", 6)} {
		if _, ok := Check(secret, bad, now, 0); ok && bad != code {
			t.Errorf("%q taken", bad)
		}
	}
	if _, ok := Check("not base32!", code, now, 0); ok {
		t.Errorf("a broken secret checked a code")
	}
	if ValidSecret("ABC") || ValidSecret(secret+"A") {
		t.Errorf("a short or long secret taken for valid")
	}
}

// The address an app takes the secret from names the site and the account.
func TestURINamesSiteAndAccount(t *testing.T) {
	u, err := url.Parse(URI("locale (example.com)", "ann", "JBSWY3DPEHPK3PXP"))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Scheme != "otpauth" || u.Host != "totp" || u.Path != "/locale (example.com):ann" ||
		q.Get("secret") != "JBSWY3DPEHPK3PXP" || q.Get("issuer") != "locale (example.com)" || q.Get("digits") != "6" || q.Get("period") != "30" {
		t.Errorf("URI: %s", u)
	}
}

// Recovery codes are random, easy to type, and kept as a hash that does
// not care how they were typed.
func TestRecoveryCodes(t *testing.T) {
	codes, err := NewRecoveryCodes()
	if err != nil || len(codes) != RecoveryCount {
		t.Fatalf("%q, %v", codes, err)
	}
	seen := map[string]bool{}
	for _, c := range codes {
		if len(c) != recoveryChars+1 || c[recoveryChars/2] != '-' || strings.ContainsAny(c, "0o1li") || seen[c] {
			t.Errorf("recovery code %q", c)
		}
		seen[c] = true
		if LooksLikeCode(c) {
			t.Errorf("%q taken for an app's code", c)
		}
	}
	c := codes[0]
	if HashRecovery(c) != HashRecovery(" "+strings.ToUpper(strings.ReplaceAll(c, "-", " "))+" ") {
		t.Errorf("the hash cares how the code was typed")
	}
	if HashRecovery(codes[0]) == HashRecovery(codes[1]) {
		t.Errorf("two codes, one hash")
	}
	if !LooksLikeCode(" 123 456 ") || LooksLikeCode("12345a") {
		t.Errorf("LooksLikeCode")
	}
}
