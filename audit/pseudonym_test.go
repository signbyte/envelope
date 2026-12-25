package audit

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/go-quicktest/qt"
)

// The services that name a person in access records must name them alike: the same
// made key, the same made code in both its spellings and the one expected value are
// tested in each of them.
func TestOnePersonOnePseudonym(t *testing.T) {
	const key = "a-made-key-for-one-test"
	asStored := "PNOLV-" + strings.Repeat("1", 11)
	asOnACard := "PNOLV-" + strings.Repeat("1", 6) + "-" + strings.Repeat("1", 5)

	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write([]byte(asStored))
	want := "psn:" + hex.EncodeToString(mac.Sum(nil))

	p, err := NewPseudonymizer([]byte(key))
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(p.Ref(asStored), want))
	qt.Check(t, qt.Equals(p.Ref(asOnACard), want))
}

// A value with no canonical spelling is hashed trimmed and upper-cased; nothing and
// no pseudonymizer give no reference.
func TestRefWithoutACanonicalSpelling(t *testing.T) {
	p, err := NewPseudonymizer([]byte("a-made-key-for-one-test"))
	qt.Assert(t, qt.IsNil(err))

	qt.Check(t, qt.Equals(p.Ref("  abc-1 "), p.Ref("ABC-1")))
	qt.Check(t, qt.Equals(p.Ref("   "), ""))
	qt.Check(t, qt.Equals(p.Ref(""), ""))

	var none *Pseudonymizer
	qt.Check(t, qt.Equals(none.Ref("abc-1"), ""))

	_, err = NewPseudonymizer(nil)
	qt.Check(t, qt.IsNotNil(err))
}
