package envelope

import (
	"os"
	"strings"
	"testing"

	"azugo.io/azugo/server"
	"github.com/go-quicktest/qt"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// The pseudonym key is a secret: it comes from the environment or from a file the
// secret store's agent writes (AUDIT_SUBJECT_PSEUDONYM_KEY_FILE).
func TestThePseudonymKeyIsReadFromTheEnvironmentOrAFile(t *testing.T) {
	t.Run("file", func(t *testing.T) {
		t.Setenv("AUDIT_SUBJECT_PSEUDONYM_KEY_FILE", secretFile(t, "a-made-key-for-one-test\n"))

		if got := boundForFileSecrets(t).PseudonymKey; got != "a-made-key-for-one-test" {
			t.Fatalf("pseudonym key = %q, want the file's content", got)
		}
	})

	t.Run("environment", func(t *testing.T) {
		t.Setenv("AUDIT_SUBJECT_PSEUDONYM_KEY", "a-made-key-from-the-environment")

		if got := boundForFileSecrets(t).PseudonymKey; got != "a-made-key-from-the-environment" {
			t.Fatalf("pseudonym key = %q, want the environment value", got)
		}
	})
}

// startEnv is the environment a start needs, with no pseudonym key in it.
func startEnv(t *testing.T) {
	t.Helper()

	t.Setenv("METRICS_ENABLED", "false")
	t.Setenv("SERVICE_NAME", "envelope")
	t.Setenv("ENVIRONMENT", "development")
	t.Setenv("AUTH_ISSUER_URL", "http://localhost:8080")
	t.Setenv("SERVICE_AUDIENCE", "svc:envelope")
	t.Setenv("AUDIT_SUBJECT_PSEUDONYM_KEY", "")
	t.Setenv("AUDIT_SUBJECT_PSEUDONYM_KEY_FILE", "")
}

// A key that was meant to be there and is not stops the start, so the service is
// started again once the file is written, rather than running on and naming nobody.
func TestAPseudonymKeyFileThatGivesNothingStopsTheStart(t *testing.T) {
	for name, path := range map[string]func(*testing.T) string{
		"missing": func(t *testing.T) string { return t.TempDir() + string(os.PathSeparator) + "not-written" },
		"empty":   func(t *testing.T) string { return secretFile(t, "\n") },
	} {
		t.Run(name, func(t *testing.T) {
			startEnv(t)
			// The file gives nothing on purpose: the start is not to wait for it.
			t.Setenv("SECRET_FILE_WAIT", "0")
			t.Setenv("AUDIT_SUBJECT_PSEUDONYM_KEY_FILE", path(t))

			_, err := New(nil, "0.0.0-test")

			qt.Assert(t, qt.IsNotNil(err))
			qt.Check(t, qt.StringContains(err.Error(), "AUDIT_SUBJECT_PSEUDONYM_KEY_FILE"))
		})
	}
}

// With no key named at all the service starts, and says once what goes unnamed.
func TestAStartWithoutAPseudonymKeyWarnsOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		key      string
		warnings int
	}{
		"no key": {key: "", warnings: 1},
		"a key":  {key: "a-made-key-from-the-environment", warnings: 0},
	} {
		t.Run(name, func(t *testing.T) {
			startEnv(t)
			t.Setenv("AUDIT_SUBJECT_PSEUDONYM_KEY", tc.key)

			config := NewConfiguration()
			a, err := server.New(nil, server.Options{AppName: "envelope", AppVer: "0.0.0-test", Configuration: config})
			qt.Assert(t, qt.IsNil(err))

			// The logger is replaced before the service is wired, so that what the
			// wiring says is what is read here.
			core, logged := observer.New(zap.WarnLevel)
			qt.Assert(t, qt.IsNil(a.ReplaceLogger(zap.New(core))))
			qt.Assert(t, qt.IsNil((&App{App: a, config: config}).init()))

			warnings := 0
			for _, entry := range logged.All() {
				if strings.Contains(entry.Message, "AUDIT_SUBJECT_PSEUDONYM_KEY") {
					warnings++
				}
			}
			qt.Check(t, qt.Equals(warnings, tc.warnings))
		})
	}
}
