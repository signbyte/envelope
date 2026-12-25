package audit

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/gmb-lib/go-authbyte/identitycode"
)

// Pseudonymizer turns a person's identity code into a stable, non-reversible
// reference for the access records (HMAC-SHA256 under the deployment's key). The
// services that name people share the key and the spelling they hash, so one person
// has one reference in all their records.
type Pseudonymizer struct {
	key []byte
}

// NewPseudonymizer returns a Pseudonymizer over a copy of key (must be non-empty).
func NewPseudonymizer(key []byte) (*Pseudonymizer, error) {
	if len(key) == 0 {
		return nil, errors.New("audit: empty pseudonym key")
	}
	k := make([]byte, len(key))
	copy(k, key)

	return &Pseudonymizer{key: k}, nil
}

// Ref returns the pseudonymous data-subject reference for an identity code, or ""
// when there is no code or no Pseudonymizer. The code is hashed in its canonical
// spelling; one that has none is hashed trimmed and upper-cased.
func (p *Pseudonymizer) Ref(code string) string {
	if p == nil {
		return ""
	}
	spelled, err := identitycode.Canonical(code, "")
	if err != nil {
		spelled = strings.ToUpper(strings.TrimSpace(code))
	}
	if spelled == "" {
		return ""
	}
	mac := hmac.New(sha256.New, p.key)
	_, _ = mac.Write([]byte(spelled))

	return "psn:" + hex.EncodeToString(mac.Sum(nil))
}
