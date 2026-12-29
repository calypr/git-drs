package lfs

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	gitpointer "github.com/calypr/git-drs/pkg/gitrepo/pointer"

	"github.com/calypr/git-drs/pkg/logger"
	drsapi "github.com/calypr/syfon/apigen/drs"
)

func TestReachablePointersPreserveRepositoryRootWhitespace(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo ")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitTestCommand(t, repo, "init", "-q")
	gitTestCommand(t, repo, "config", "user.email", "test@example.com")
	gitTestCommand(t, repo, "config", "user.name", "test")
	if err := os.WriteFile(filepath.Join(repo, "data.bin"), []byte("version https://git-lfs.github.com/spec/v1\noid sha256:"+strings.Repeat("a", 64)+"\nsize 12\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitTestCommand(t, repo, "add", "data.bin")
	gitTestCommand(t, repo, "commit", "-qm", "add pointer")

	files, err := GetReachablePointerFilesForRefInRepository(context.Background(), repo, "HEAD", logger.NewNoOpLogger())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := files["data.bin"]; !ok {
		t.Fatalf("pointer missing from repository with trailing space: %+v", files)
	}
}

func TestGetLfsFilesForRefsPreservesNewlinePath(t *testing.T) {
	repo := t.TempDir()
	gitTestCommand(t, repo, "init", "-q")
	gitTestCommand(t, repo, "config", "user.email", "test@example.com")
	gitTestCommand(t, repo, "config", "user.name", "test")
	for i, name := range []string{"normal.bin", "line\nbreak.bin"} {
		id := strings.Repeat("a", 64)
		if i == 1 {
			id = strings.Repeat("b", 64)
		}
		pointer := "version https://git-lfs.github.com/spec/v1\noid sha256:" + id + "\nsize 12\n"
		if err := os.WriteFile(filepath.Join(repo, name), []byte(pointer), 0o644); err != nil {
			t.Fatal(err)
		}
		gitTestCommand(t, repo, "add", name)
	}
	gitTestCommand(t, repo, "commit", "-qm", "add pointers")
	gitTestCommand(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD")
	t.Chdir(repo)

	files, err := GetLfsFilesForRefs([]string{"refs/remotes/origin/main"}, logger.NewNoOpLogger())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"normal.bin", "line\nbreak.bin"} {
		if _, ok := files[name]; !ok {
			t.Fatalf("missing %q from ref pointer inventory: %+v", name, files)
		}
	}
}

func TestCreateDRSPointerPreservesExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reference")
	const original = "existing user data\n"
	if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	obj := &drsapi.DrsObject{Size: 42}
	if err := CreateDRSPointer(obj, path, "drs://example.org/object-1"); err == nil {
		t.Fatal("existing destination was overwritten")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != original {
		t.Fatalf("existing file changed: %q", got)
	}
	if err := CreateDRSPointer(obj, filepath.Join(filepath.Dir(path), "new-reference"), "drs://example.org/object-1"); err != nil {
		t.Fatalf("new destination rejected: %v", err)
	}
}

func TestParsePlaceholderPointer(t *testing.T) {
	oid := strings.Repeat("a", 64)
	pointer, ok := gitpointer.Parse("version https://git-lfs.github.com/spec/v1\next-0-gitdrsplaceholder sha256:" + oid + "\noid sha256:" + oid + "\nsize 7\n")
	if !ok || !pointer.Placeholder || pointer.Oid != oid {
		t.Fatalf("pointer = %+v, ok = %v", pointer, ok)
	}
}

func TestAddReachablePlaceholdersKeepsUnchangedPlaceholderPaths(t *testing.T) {
	repo := t.TempDir()
	gitTestCommand(t, repo, "init", "-q")
	gitTestCommand(t, repo, "config", "user.email", "test@example.com")
	gitTestCommand(t, repo, "config", "user.name", "test")
	oid := strings.Repeat("a", 64)
	pointer := "version https://git-lfs.github.com/spec/v1\r\noid sha256:" + oid + "\r\nsize 7\r\n"
	for path, content := range map[string]string{
		"placeholder with spaces.bin": pointer + "  " + gitpointer.PlaceholderMarker + oid + "\r\n",
		"ordinary.bin":                pointer,
		"mismatched.bin":              pointer + gitpointer.PlaceholderMarker + strings.Repeat("b", 64) + "\r\n",
		"readme.txt":                  "example: " + gitpointer.PlaceholderMarker + oid,
	} {
		if err := os.WriteFile(filepath.Join(repo, path), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitTestCommand(t, repo, "add", ".")
	gitTestCommand(t, repo, "commit", "-qm", "add pointers")
	t.Chdir(repo)

	files := map[string]LfsFileInfo{"already selected.bin": {Oid: strings.Repeat("c", 64)}}
	if err := AddReachablePlaceholders(context.Background(), "HEAD", files); err != nil {
		t.Fatal(err)
	}
	placeholder := files["placeholder with spaces.bin"]
	if len(files) != 2 || !placeholder.Placeholder || placeholder.Oid != oid || placeholder.Size != 7 || files["already selected.bin"].Oid == "" {
		t.Fatalf("unexpected push inventory: %+v", files)
	}
}

func TestParseLFSPointerRejectsUnknownSHA256Version(t *testing.T) {
	oid := strings.Repeat("a", 64)
	if _, ok := gitpointer.Parse("version https://example.invalid/spec/v1\noid sha256:" + oid + "\nsize 7\n"); ok {
		t.Fatal("parseLFSPointer accepted a SHA-256 pointer with an unknown version")
	}
}

func TestGetReachablePointerFilesForRefHandlesSpacesAndIgnoresNonPointers(t *testing.T) {
	repo := t.TempDir()
	runGitCmdTest(t, repo, "init")
	runGitCmdTest(t, repo, "config", "user.email", "test@example.com")
	runGitCmdTest(t, repo, "config", "user.name", "Test User")
	runGitCmdTest(t, repo, "checkout", "-b", "main")

	oid := "997312a8a4f826fd4e4ef2d572badacea37a3dc79e87336a97a4c0f82ef25f14"
	spacePath := "data/BigMHC Training and Evaluation Data/el_test.csv"
	writePointerFile(t, filepath.Join(repo, filepath.FromSlash(spacePath)), oid, "102550733")
	if err := os.WriteFile(filepath.Join(repo, "data", "regular.txt"), []byte("regular content"), 0o644); err != nil {
		t.Fatalf("write regular file: %v", err)
	}
	malformedPath := filepath.Join(repo, "data", "malformed.dat")
	if err := os.WriteFile(malformedPath, []byte("version https://git-lfs.github.com/spec/v1\noid sha256:not-a-sha\nsize 10\n"), 0o644); err != nil {
		t.Fatalf("write malformed pointer: %v", err)
	}
	runGitCmdTest(t, repo, "add", ".")
	runGitCmdTest(t, repo, "commit", "-m", "commit reachable files")

	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(cwd)
	})
	if err := os.Chdir(repo); err != nil {
		t.Fatalf("chdir repo: %v", err)
	}

	files, err := GetReachablePointerFilesForRef("HEAD", logger.NewNoOpLogger())
	if err != nil {
		t.Fatalf("GetReachablePointerFilesForRef error: %v", err)
	}
	info, ok := files[spacePath]
	if !ok {
		t.Fatalf("missing pointer file with spaces in reachable result: %+v", files)
	}
	if info.Oid != oid || info.Size != 102550733 || !info.IsPointer {
		t.Fatalf("unexpected pointer info: %+v", info)
	}
	if _, ok := files["data/regular.txt"]; ok {
		t.Fatalf("regular file should not be included: %+v", files)
	}
	if _, ok := files["data/malformed.dat"]; ok {
		t.Fatalf("malformed pointer should not be included: %+v", files)
	}
}

func TestGetTrackedLfsFiles_IncludesHydratedTrackedFileUsingIndexPointer(t *testing.T) {
	repo := t.TempDir()
	runGitCmdTest(t, repo, "init")
	runGitCmdTest(t, repo, "config", "user.email", "test@example.com")
	runGitCmdTest(t, repo, "config", "user.name", "Test User")
	runGitCmdTest(t, repo, "config", "filter.drs.clean", "cat")
	runGitCmdTest(t, repo, "config", "filter.drs.smudge", "cat")
	runGitCmdTest(t, repo, "config", "filter.drs.process", "cat")
	runGitCmdTest(t, repo, "config", "filter.drs.required", "false")

	attrPath := filepath.Join(repo, ".gitattributes")
	if err := os.WriteFile(attrPath, []byte("*.dat filter=drs diff=drs merge=drs -text\n"), 0o644); err != nil {
		t.Fatalf("write .gitattributes: %v", err)
	}

	oid := "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	pointerPath := filepath.Join(repo, "data", "hydrated.dat")
	writePointerFile(t, pointerPath, oid, "321")

	runGitCmdTest(t, repo, "add", ".")
	runGitCmdTest(t, repo, "commit", "-m", "commit tracked pointer")

	if err := os.WriteFile(pointerPath, []byte("localized payload"), 0o644); err != nil {
		t.Fatalf("hydrate tracked file: %v", err)
	}

	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(repo); err != nil {
		t.Fatalf("chdir repo: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(oldWD)
	})

	logger := logger.NewNoOpLogger()
	files, err := GetTrackedLfsFiles(logger)
	if err != nil {
		t.Fatalf("GetTrackedLfsFiles error: %v", err)
	}

	info, ok := files["data/hydrated.dat"]
	if !ok {
		t.Fatalf("expected hydrated tracked file in inventory")
	}
	if info.Oid != oid || info.Size != 321 {
		t.Fatalf("unexpected hydrated tracked info: %+v", info)
	}
	if info.IsPointer {
		t.Fatalf("expected hydrated tracked file to be marked non-pointer in worktree inventory")
	}
}

func TestGetTrackedLfsFileAtReadsHydratedLiteralPath(t *testing.T) {
	repo := t.TempDir()
	runGitCmdTest(t, repo, "init", "-q")
	path := "data/file[1].bin"
	otherPath := "data/file1.bin"
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.bin filter=drs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wantedOID := strings.Repeat("a", 64)
	otherOID := strings.Repeat("b", 64)
	writePointerFile(t, filepath.Join(repo, filepath.FromSlash(path)), wantedOID, "321")
	writePointerFile(t, filepath.Join(repo, filepath.FromSlash(otherPath)), otherOID, "654")
	runGitCmdTest(t, repo, "add", "--", ".")
	if err := os.WriteFile(filepath.Join(repo, filepath.FromSlash(path)), []byte("hydrated payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	info, found, err := GetTrackedLfsFileAt(context.Background(), repo, path)
	if err != nil {
		t.Fatalf("GetTrackedLfsFileAt: %v", err)
	}
	if !found {
		t.Fatal("expected tracked path to be found")
	}
	if info.Name != path || info.Oid != wantedOID || info.Size != 321 || info.IsPointer {
		t.Fatalf("tracked file = %+v", info)
	}

	info, found, err = GetTrackedLfsFileAt(context.Background(), repo, "data/missing.bin")
	if err != nil {
		t.Fatalf("GetTrackedLfsFileAt missing path: %v", err)
	}
	if found {
		t.Fatalf("missing path unexpectedly returned %+v", info)
	}
}

func TestTrackedLfsInventoryBatchesHydratedIndexMissesAndPreservesPaths(t *testing.T) {
	repo := t.TempDir()
	gitTestCommand(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.bin filter=drs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	paths := []string{"data/file[1].bin", "data/file1.bin", "data/line\nbreak.bin", "data/ leading.bin"}
	for i := 0; i < 96; i++ {
		paths = append(paths, fmt.Sprintf("data/regular-%03d.bin", i))
	}
	wantOIDs := make(map[string]string, len(paths))
	for i, path := range paths {
		oid := fmt.Sprintf("%064x", i+1)
		writePointerFile(t, filepath.Join(repo, filepath.FromSlash(path)), oid, "7")
		gitTestCommand(t, repo, "add", "--", path)
		if err := os.WriteFile(filepath.Join(repo, filepath.FromSlash(path)), []byte("hydrated payload"), 0o644); err != nil {
			t.Fatal(err)
		}
		wantOIDs[path] = oid
	}
	tracePath := filepath.Join(t.TempDir(), "git-trace.log")
	t.Setenv("GIT_TRACE", tracePath)

	files, err := GetTrackedLfsFilesInDirectory(context.Background(), repo, "data", true)
	if err != nil {
		t.Fatalf("GetTrackedLfsFilesInDirectory: %v", err)
	}
	if len(files) != len(paths) {
		t.Fatalf("inventory contains %d files, want %d", len(files), len(paths))
	}
	for path, oid := range wantOIDs {
		if info, ok := files[path]; !ok || info.Oid != oid || info.IsPointer {
			t.Fatalf("hydrated path %q missing or incorrect: %+v", path, info)
		}
	}
	trace, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatalf("read git trace: %v", err)
	}
	if strings.Contains(string(trace), "built-in: git show :") {
		t.Fatalf("bulk inventory forked git show per index miss:\n%s", trace)
	}
	if got := strings.Count(string(trace), "built-in: git cat-file"); got != 2 {
		t.Fatalf("index pointer reads used %d cat-file processes, want 2 batched processes", got)
	}
}

func TestReadIndexPointersIgnoresUnmergedStages(t *testing.T) {
	repo := t.TempDir()
	gitTestCommand(t, repo, "init", "-q")
	content := []byte("version https://git-lfs.github.com/spec/v1\noid sha256:" + strings.Repeat("a", 64) + "\nsize 7\n")
	hashCommand := exec.Command("git", "hash-object", "-w", "--stdin")
	hashCommand.Dir = repo
	hashCommand.Stdin = strings.NewReader(string(content))
	blobOID, err := hashCommand.Output()
	if err != nil {
		t.Fatal(err)
	}
	var indexInput strings.Builder
	for stage := 1; stage <= 3; stage++ {
		fmt.Fprintf(&indexInput, "100644 %s %d\tconflict.bin\n", strings.TrimSpace(string(blobOID)), stage)
	}
	updateIndex := exec.Command("git", "update-index", "--index-info")
	updateIndex.Dir = repo
	updateIndex.Stdin = strings.NewReader(indexInput.String())
	if output, err := updateIndex.CombinedOutput(); err != nil {
		t.Fatalf("git update-index --index-info: %v\n%s", err, output)
	}

	files, err := ReadIndexPointers(context.Background(), repo, []string{"conflict.bin"})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 0 {
		t.Fatalf("unmerged index stages produced pointer inventory: %+v", files)
	}
}

func TestGetTrackedLfsFilesPreservesLeadingSpaceInPath(t *testing.T) {
	repo := t.TempDir()
	runGitCmdTest(t, repo, "init")
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.dat filter=drs\n"), 0o644); err != nil {
		t.Fatalf("write attributes: %v", err)
	}
	path := " lead.dat"
	oid := strings.Repeat("a", 64)
	writePointerFile(t, filepath.Join(repo, path), oid, "4")
	runGitCmdTest(t, repo, "add", "--", ".gitattributes", path)

	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(repo); err != nil {
		t.Fatalf("chdir repo: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWD) })

	files, err := GetTrackedLfsFiles(logger.NewNoOpLogger())
	if err != nil {
		t.Fatalf("GetTrackedLfsFiles: %v", err)
	}
	if info, ok := files[path]; !ok || info.Oid != oid {
		t.Fatalf("tracked path %q missing or incorrect: %+v", path, files)
	}
}

func writePointerFile(t *testing.T, path, oid, size string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir pointer dir: %v", err)
	}
	content := "version https://git-lfs.github.com/spec/v1\n" +
		"oid sha256:" + oid + "\n" +
		"size " + size + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write pointer file: %v", err)
	}
}

func runGitCmdTest(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
}

func TestIsLFSTracked(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found in PATH")
	}

	repo := t.TempDir()
	mustRun(t, repo, "git", "init")

	attr := []byte("*.dat filter=drs diff=drs merge=drs -text\n")
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), attr, 0o644); err != nil {
		t.Fatalf("write .gitattributes: %v", err)
	}

	tracked := filepath.Join(repo, "data", "file.dat")
	untracked := filepath.Join(repo, "data", "file.txt")
	if err := os.MkdirAll(filepath.Dir(tracked), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(tracked, []byte("x"), 0o644); err != nil {
		t.Fatalf("write tracked file: %v", err)
	}
	if err := os.WriteFile(untracked, []byte("y"), 0o644); err != nil {
		t.Fatalf("write untracked file: %v", err)
	}

	oldwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(repo); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldwd) })

	got, err := IsLFSTracked("data/file.dat")
	if err != nil {
		t.Fatalf("IsLFSTracked tracked: %v", err)
	}
	if !got {
		t.Fatalf("expected data/file.dat to be LFS tracked")
	}

	got, err = IsLFSTracked("data/file.txt")
	if err != nil {
		t.Fatalf("IsLFSTracked untracked: %v", err)
	}
	if got {
		t.Fatalf("expected data/file.txt to NOT be LFS tracked")
	}
}
