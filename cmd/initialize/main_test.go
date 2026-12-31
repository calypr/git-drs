package initialize

import (
	"testing"
)

func TestInitRun_Error(t *testing.T) {
	// Not in a git repo
	t.Chdir(t.TempDir())

	err := Cmd.RunE(Cmd, []string{})
	if err == nil {
		t.Errorf("expected error when not in git repo")
	}
}
func TestInitCmdArgs(t *testing.T) {
	err := Cmd.Args(Cmd, []string{})
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	err = Cmd.Args(Cmd, []string{"extra"})
	if err == nil {
		t.Errorf("expected error for extra args")
	}
}
