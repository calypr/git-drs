package push

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/calypr/git-drs/internal/testutils"
)

func TestReadRemoteSyncRefs(t *testing.T) {
	gotRemote, gotAck, err := readRemoteSyncRefsOutput(
		"1111111111111111111111111111111111111111\trefs/heads/main\n"+
			"2222222222222222222222222222222222222222\trefs/git-drs/synced/heads/main\n",
		"refs/heads/main",
		"refs/git-drs/synced/heads/main",
	)
	if err != nil {
		t.Fatal(err)
	}
	if gotRemote != "1111111111111111111111111111111111111111" || gotAck != "2222222222222222222222222222222222222222" {
		t.Fatalf("unexpected refs: remote=%s ack=%s", gotRemote, gotAck)
	}
}

func TestPushRefspecUsesCapturedTargetOID(t *testing.T) {
	state := syncRefState{LocalRef: "refs/heads/main", RemoteRef: "refs/heads/main", TargetOID: strings.Repeat("a", 40)}
	if got, want := pushRefspec(state), strings.Repeat("a", 40)+":refs/heads/main"; got != want {
		t.Fatalf("push refspec = %q, want %q", got, want)
	}
}

func TestPushRefspecPublishesCapturedCommitAfterBranchAdvances(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	remote := filepath.Join(t.TempDir(), "remote.git")
	runPushGit(t, "", "init", "--bare", remote)
	runPushGit(t, "", "init", repo)
	runPushGit(t, repo, "config", "user.email", "test@example.com")
	runPushGit(t, repo, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repo, "data.txt"), []byte("A"), 0o644); err != nil {
		t.Fatal(err)
	}
	runPushGit(t, repo, "add", "data.txt")
	runPushGit(t, repo, "commit", "-m", "A")
	captured := strings.TrimSpace(runPushGit(t, repo, "rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(repo, "data.txt"), []byte("B"), 0o644); err != nil {
		t.Fatal(err)
	}
	runPushGit(t, repo, "commit", "-am", "B")
	advanced := strings.TrimSpace(runPushGit(t, repo, "rev-parse", "HEAD"))
	if captured == advanced {
		t.Fatal("branch did not advance")
	}

	state := syncRefState{LocalRef: "refs/heads/main", RemoteRef: "refs/heads/main", TargetOID: captured}
	runPushGit(t, repo, "push", remote, pushRefspec(state))
	published := strings.TrimSpace(runPushGit(t, "", "--git-dir", remote, "rev-parse", "refs/heads/main"))
	if published != captured {
		t.Fatalf("published OID = %s, want captured OID %s (advanced branch is %s)", published, captured, advanced)
	}
}

func TestPublishSyncRefsRejectsStaleAcknowledgmentWithoutPublishingBranch(t *testing.T) {
	repo := testutils.SetupTestGitRepo(t)
	remote := t.TempDir()
	runPushGit(t, remote, "init", "--bare")
	runPushGit(t, repo, "-c", "core.hooksPath="+os.DevNull, "commit", "--allow-empty", "-m", "old")
	ackRef := "refs/git-drs/synced-v2/test/heads/main"
	oldOID := strings.TrimSpace(runPushGit(t, repo, "rev-parse", "HEAD"))
	runPushGit(t, repo, "push", "--no-verify", remote, "HEAD:"+ackRef)
	before := runPushGit(t, repo, "ls-remote", remote)
	runPushGit(t, repo, "-c", "core.hooksPath="+os.DevNull, "commit", "--allow-empty", "-m", "new")

	state := syncRefState{
		RemoteRef: "refs/heads/main",
		TargetOID: strings.TrimSpace(runPushGit(t, repo, "rev-parse", "HEAD")),
		AckRef:    ackRef,
	}
	if err := publishSyncRefs(t.Context(), remote, state, false); err == nil {
		t.Fatal("publication accepted a stale acknowledgment lease")
	}
	if after := runPushGit(t, repo, "ls-remote", remote); after != before {
		t.Fatalf("atomic rejection changed remote refs: %q", after)
	}

	runPushGit(t, remote, "config", "receive.advertiseAtomic", "false")
	state.AckOID = oldOID
	if err := publishSyncRefs(t.Context(), remote, state, false); err != nil {
		t.Fatalf("fallback publication failed: %v", err)
	}
	head, ack, err := readRemoteSyncRefs(t.Context(), remote, state.RemoteRef, state.AckRef)
	if err != nil || head != state.TargetOID || ack != state.TargetOID {
		t.Fatalf("fallback published branch %q and acknowledgment %q: %v", head, ack, err)
	}
}

func runPushGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return string(out)
}
