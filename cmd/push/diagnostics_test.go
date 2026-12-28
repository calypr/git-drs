package push

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/calypr/git-drs/internal/drslog"
)

func TestPushArgumentErrorIsLoggedAtBoundary(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "git-drs.log")
	if _, err := drslog.NewLogger(logPath, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = drslog.Close() })

	err := Cmd.Args(Cmd, []string{"origin", "private-extra-value"})
	if err == nil {
		t.Fatal("Cmd.Args accepted more than one remote argument")
	}

	content, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	log := string(content)
	for _, want := range []string{"invalid push arguments", "stage=\"validate arguments\"", "received=2", "maximum=1"} {
		if !strings.Contains(log, want) {
			t.Errorf("argument diagnostic missing %q in:\n%s", want, log)
		}
	}
	if strings.Contains(log, "private-extra-value") {
		t.Fatal("invalid argument value was written to logs")
	}
}

func TestRedactGitPushOutputRemovesAuthentication(t *testing.T) {
	input := "fatal: unable to access 'https://git-user:git-password@example.test/repo?access_token=query-secret': Authorization: Bearer bearer-secret"
	got := redactGitPushOutput(input)
	for _, secret := range []string{"git-user", "git-password", "query-secret", "bearer-secret"} {
		if strings.Contains(got, secret) {
			t.Errorf("redacted Git output retained %q: %s", secret, got)
		}
	}
	for _, want := range []string{"fatal: unable to access", "example.test/repo", "Authorization: Bearer [REDACTED]"} {
		if !strings.Contains(got, want) {
			t.Errorf("redacted Git output lost diagnostic %q: %s", want, got)
		}
	}
}
