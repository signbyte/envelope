package envelope

import (
	"path/filepath"
	"strings"
	"testing"
)

// A secret file that is named but missing must stop the start. Left alone, the
// empty address would silently select the in-memory store in production.
func TestAMissingDatabaseAddressFileStopsTheStart(t *testing.T) {
	// The file is missing on purpose: the start is not to wait for it.
	t.Setenv("SECRET_FILE_WAIT", "0")
	t.Setenv("ENVELOPE_STORE_DSN_FILE", filepath.Join(t.TempDir(), "absent"))

	err := boundForFileSecrets(t).Validate(nil)
	if err == nil || !strings.Contains(err.Error(), "ENVELOPE_STORE_DSN_FILE") {
		t.Fatalf("Validate = %v, want an error naming ENVELOPE_STORE_DSN_FILE", err)
	}
}
