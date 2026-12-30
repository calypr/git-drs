package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

const identityPayload = "git-drs identity payload\n"

// newIdentityRepo creates a repository with one LFS-tracked path, its pointer
// committed, the payload present in the object cache, and the working file
// hydrated with a private copy of those bytes. It mirrors the fixture used by
// the dedup command tests.
func newIdentityRepo(t *testing.T, mode os.FileMode) (repo, objectsRoot, oid string) {
	t.Helper()
	repo = t.TempDir()
	runGitCmd(t, repo, "init", "-q")
	runGitCmd(t, repo, "config", "user.email", "test@example.com")
	runGitCmd(t, repo, "config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.dat filter=drs diff=drs merge=drs -text\n"), 0o644); err != nil {
		t.Fatalf("write .gitattributes: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "data"), 0o755); err != nil {
		t.Fatalf("mkdir data: %v", err)
	}

	sum := sha256.Sum256([]byte(identityPayload))
	oid = hex.EncodeToString(sum[:])
	pointer := fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", oid, len(identityPayload))
	if err := os.WriteFile(filepath.Join(repo, "data", "clone.dat"), []byte(pointer), 0o644); err != nil {
		t.Fatalf("write pointer: %v", err)
	}
	runGitCmd(t, repo, "add", "--", ".")
	runGitCmd(t, repo, "commit", "-qm", "tracked payload")

	objectsRoot = filepath.Join(repo, ".git", "lfs", "objects")
	objectDir := filepath.Join(objectsRoot, oid[:2], oid[2:4])
	if err := os.MkdirAll(objectDir, 0o755); err != nil {
		t.Fatalf("mkdir object dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(objectDir, oid), []byte(identityPayload), 0o644); err != nil {
		t.Fatalf("write object: %v", err)
	}

	hydrated := filepath.Join(repo, "data", "clone.dat")
	if err := os.WriteFile(hydrated, []byte(identityPayload), 0o600); err != nil {
		t.Fatalf("hydrate working file: %v", err)
	}
	if err := os.Chmod(hydrated, mode); err != nil {
		t.Fatalf("chmod working file: %v", err)
	}
	return repo, filepath.Join(repo, ".git", "lfs", "objects"), oid
}

func runGitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = dir
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestClonedFromDetectsCloneAndRejectsCopies(t *testing.T) {
	repo, objectsRoot, oid := newIdentityRepo(t, 0o644)
	objectPath := filepath.Join(objectsRoot, oid[:2], oid[2:4], oid)
	workingPath := filepath.Join(repo, "data", "clone.dat")

	workingInfo, err := os.Lstat(workingPath)
	if err != nil {
		t.Fatalf("stat working file: %v", err)
	}
	objectInfo, err := os.Stat(objectPath)
	if err != nil {
		t.Fatalf("stat cache object: %v", err)
	}

	// Before cloning the working file is a private copy, never the object.
	shared, err := ClonedFrom(workingPath, objectPath, workingInfo, objectInfo)
	if err != nil {
		t.Fatalf("ClonedFrom: %v", err)
	}
	if shared {
		t.Fatal("private working copy reported as a clone")
	}

	// Clone the working file; the identity check must recognise the clone
	// even though it has a distinct inode.
	staged := filepath.Join(repo, "data", "staged.dat")
	if err := CloneFile(staged, objectPath, workingInfo.Mode()); err != nil {
		t.Skipf("test volume does not support file cloning: %v", err)
	}
	os.Rename(staged, workingPath)

	workingInfo, err = os.Lstat(workingPath)
	if err != nil {
		t.Fatalf("stat working file after clone: %v", err)
	}
	shared, err = ClonedFrom(workingPath, objectPath, workingInfo, objectInfo)
	if err != nil {
		t.Fatalf("ClonedFrom after clone: %v", err)
	}
	if !shared {
		t.Fatal("copy-on-write clone not recognised as sharing the object's blocks")
	}

	// A byte-identical private copy must not be reported as a clone.
	privatePath := filepath.Join(repo, "data", "private-copy.dat")
	if err := os.WriteFile(privatePath, []byte(identityPayload), 0o644); err != nil {
		t.Fatalf("write private copy: %v", err)
	}
	privateInfo, err := os.Lstat(privatePath)
	if err != nil {
		t.Fatalf("stat private copy: %v", err)
	}
	shared, err = ClonedFrom(privatePath, objectPath, privateInfo, objectInfo)
	if err != nil {
		t.Fatalf("ClonedFrom: %v", err)
	}
	if shared {
		t.Fatal("private byte copy reported as a clone")
	}

	// Size mismatches short-circuit before any block query.
	tinyInfo := &fakeFileInfo{size: objectInfo.Size() + 1}
	if shared, err := ClonedFrom(workingPath, objectPath, tinyInfo, objectInfo); err != nil || shared {
		t.Fatalf("ClonedFrom with mismatched size = %v, %v", shared, err)
	}
}

// fakeFileInfo carries only the size and regular-file mode the identity
// checks need.
type fakeFileInfo struct{ size int64 }

func (f *fakeFileInfo) Name() string       { return "fake" }
func (f *fakeFileInfo) Size() int64        { return f.size }
func (f *fakeFileInfo) Mode() os.FileMode  { return 0o644 }
func (f *fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f *fakeFileInfo) IsDir() bool        { return false }
func (f *fakeFileInfo) Sys() any           { return nil }
