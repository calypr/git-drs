package filter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/calypr/git-drs/pkg/git"
	"github.com/calypr/git-drs/pkg/lfs/cache"
	gitpointer "github.com/calypr/git-drs/pkg/lfs/pointer"
)

func TestSmudgeContentPassthroughNonPointer(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var out bytes.Buffer

	err := SmudgeContent(context.Background(), "README.md", bytes.NewBufferString("plain-bytes\n"), &out, logger, nil)
	if err != nil {
		t.Fatalf("SmudgeContent returned error: %v", err)
	}
	if got := out.String(); got != "plain-bytes\n" {
		t.Fatalf("unexpected output: got %q", got)
	}
}

func TestSmudgeContentStreamsLargeNonPointer(t *testing.T) {
	const payloadSize = 32 << 20
	got := &countingHashWriter{hash: sha256.New()}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	err := SmudgeContent(context.Background(), "large.bin", &repeatingReader{remaining: payloadSize, value: 'x'}, got, nil, nil)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("SmudgeContent: %v", err)
	}
	if got.count != payloadSize {
		t.Fatalf("passthrough size = %d, want %d", got.count, payloadSize)
	}
	wantHash := sha256.New()
	chunk := bytes.Repeat([]byte{'x'}, 32*1024)
	for remaining := payloadSize; remaining > 0; {
		n := len(chunk)
		if n > remaining {
			n = remaining
		}
		_, _ = wantHash.Write(chunk[:n])
		remaining -= n
	}
	if !bytes.Equal(got.hash.Sum(nil), wantHash.Sum(nil)) {
		t.Fatal("passthrough checksum differs from input")
	}
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("smudged %d-byte nonpointer with %d allocated bytes", payloadSize, allocated)
	if allocated >= payloadSize/2 {
		t.Fatalf("allocated %d bytes for %d-byte passthrough, want less than %d", allocated, payloadSize, payloadSize/2)
	}
}

type repeatingReader struct {
	remaining int
	value     byte
}

func (r *repeatingReader) Read(dst []byte) (int, error) {
	if r.remaining == 0 {
		return 0, io.EOF
	}
	n := len(dst)
	if n > r.remaining {
		n = r.remaining
	}
	for i := 0; i < n; i++ {
		dst[i] = r.value
	}
	r.remaining -= n
	return n, nil
}

func TestSmudgeContentUsesCacheWhenPresent(t *testing.T) {
	repo := setupSmudgeTestRepo(t)
	oid := checksumForTestContent("cached-content")
	cachePath := mustObjectPath(t, oid)
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		t.Fatalf("mkdir cache dir: %v", err)
	}
	if err := os.WriteFile(cachePath, []byte("cached-content"), 0o644); err != nil {
		t.Fatalf("write cache file: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var out bytes.Buffer

	err := SmudgeContent(context.Background(), filepath.Join(repo, "data.txt"), bytes.NewBufferString(pointerForOID(oid, 14)), &out, logger, nil)
	if err != nil {
		t.Fatalf("SmudgeContent returned error: %v", err)
	}
	if got := out.String(); got != "cached-content" {
		t.Fatalf("cache hit output = %q, want cached payload", got)
	}
}

func TestSmudgeContentDownloadsWhenCacheMiss(t *testing.T) {
	oid := checksumForTestContent("downloaded-bytes")
	setupSmudgeTestRepo(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var out bytes.Buffer
	called := 0

	err := SmudgeContent(context.Background(), "file.bin", bytes.NewBufferString(pointerForOID(oid, 16)), &out, logger, func(ctx context.Context, gotOID, cachePath string) error {
		called++
		if gotOID != oid {
			return errors.New("unexpected oid")
		}
		if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
			return err
		}
		return os.WriteFile(cachePath, []byte("downloaded-bytes"), 0o644)
	})
	if err != nil {
		t.Fatalf("SmudgeContent returned error: %v", err)
	}
	if called != 1 {
		t.Fatalf("expected downloader to be called once, got %d", called)
	}
	if got := out.String(); got != "downloaded-bytes" {
		t.Fatalf("unexpected output: got %q", got)
	}
}

func TestSmudgeRejectsConflictingPointerChecksumBeforeDownloading(t *testing.T) {
	oid := strings.Repeat("a", 64)
	ptr := pointerForOID(oid, 7) + "\nsha256 " + strings.Repeat("b", 64) + "\n"
	root := t.TempDir()
	var out bytes.Buffer
	err := SmudgeContentWithObjectsRoot(t.Context(), root, "file.bin", strings.NewReader(ptr), &out, nil,
		func(context.Context, string, string) error {
			t.Fatal("attempted to download a pointer with conflicting checksums")
			return nil
		})
	if err == nil || !strings.Contains(err.Error(), "conflicts with SHA-256 object ID") || out.Len() != 0 {
		t.Fatalf("smudge output = %q, error = %v; want pointer validation error", out.String(), err)
	}
}

func TestSmudgeLeavesPreallocatedUnfinishedObjectAsPointer(t *testing.T) {
	const ptr = "version https://calypr.github.io/spec/v1\noid drs://example.invalid/file\nsize 7\n"
	root := t.TempDir()
	path, err := cache.ObjectPath(root, "drs://example.invalid/file")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, 7), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".syfon-download.json", []byte(`{"identity":"fixture","size":7,"complete":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := SmudgeContentWithObjectsRoot(t.Context(), root, "file.bin", strings.NewReader(ptr), &out, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != ptr {
		t.Fatalf("smudge accepted incomplete cached bytes: %q", got)
	}
}

func TestSmudgeRecoversStageAfterWriterReleasesLock(t *testing.T) {
	t.Setenv("GIT_DRS_SKIP_SMUDGE", "false")
	t.Setenv("GIT_LFS_SKIP_SMUDGE", "")
	const payload = "verified payload"
	root := t.TempDir()
	oid := checksumForTestContent(payload)
	path, err := cache.ObjectPath(root, oid)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := cache.LockDownload(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := os.WriteFile(cache.StagePath(path), []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	ptr := gitpointer.FormatLFS(oid, int64(len(payload)))
	err = SmudgeCheckout(t.Context(), root, "file.bin", strings.NewReader(ptr), &out, nil,
		func(context.Context) (SmudgeDownloadFunc, error) {
			if err := lock.Close(); err != nil {
				return nil, err
			}
			return func(context.Context, string, string) error {
				return errors.New("smudge attempted to download a complete stage")
			}, nil
		})
	if err != nil || out.String() != payload {
		t.Fatalf("smudge = %q, %v; want %q", &out, err, payload)
	}
}

func TestSmudgeRecoversVerifiedCacheWithoutDownloader(t *testing.T) {
	const payload = "payload"
	for _, tc := range []struct {
		name   string
		staged bool
		bytes  string
		want   string
	}{
		{name: "completed stage", staged: true, bytes: payload, want: payload},
		{name: "stale checkpoint", bytes: payload, want: payload},
		{name: "same-size corrupt stage", staged: true, bytes: "corrupt"},
		{name: "same-size corrupt canonical file", bytes: "corrupt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			oid := checksumForTestContent(payload)
			path, err := cache.ObjectPath(root, oid)
			if err != nil {
				t.Fatal(err)
			}
			target := path
			if tc.staged {
				target = cache.StagePath(path)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, []byte(tc.bytes), 0o600); err != nil {
				t.Fatal(err)
			}
			checkpoint := fmt.Sprintf(`{"identity":"git-drs:sha256:%s","size":%d,"complete":%t}`, oid, len(payload), tc.staged)
			if err := os.WriteFile(target+".syfon-download.json", []byte(checkpoint), 0o600); err != nil {
				t.Fatal(err)
			}
			ptr := gitpointer.FormatLFS(oid, int64(len(payload)))
			want := tc.want
			if want == "" {
				want = ptr
			}

			var out bytes.Buffer
			err = SmudgeContentWithObjectsRoot(t.Context(), root, "file.bin", strings.NewReader(ptr), &out, nil, nil)
			if err != nil || out.String() != want {
				t.Fatalf("smudge = %q, %v; want %q", &out, err, want)
			}
		})
	}
}

func TestSmudgeRetainsInterruptedDownloadOutsideCanonicalCache(t *testing.T) {
	const payload = "interrupted payload"
	oid := checksumForTestContent(payload)
	pointer := pointerForOID(oid, int64(len(payload)))
	root := t.TempDir()
	cachePath, err := cache.ObjectPath(root, oid)
	if err != nil {
		t.Fatal(err)
	}

	interrupt := func(_ context.Context, _ string, destination string) error {
		if err := os.WriteFile(destination, []byte(payload[:4]), 0o600); err != nil {
			return err
		}
		return context.Canceled
	}
	var out bytes.Buffer
	if err := SmudgeContentWithObjectsRoot(t.Context(), root, "file.bin", strings.NewReader(pointer), &out, nil, interrupt); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted smudge = %v", err)
	}
	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("incomplete download published in cache: %v", err)
	}
	resume := func(_ context.Context, _ string, destination string) error {
		got, err := os.ReadFile(destination)
		if err != nil || string(got) != payload[:4] {
			return fmt.Errorf("partial bytes unavailable: %q, %v", got, err)
		}
		return os.WriteFile(destination, []byte(payload), 0o600)
	}
	if err := SmudgeContentWithObjectsRoot(t.Context(), root, "file.bin", strings.NewReader(pointer), &out, nil, resume); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(cachePath); err != nil || string(got) != payload || out.String() != payload {
		t.Fatalf("published cache = %q, output = %q, error = %v", got, out.String(), err)
	}
}

func TestSmudgeCancelsWhileWaitingForCacheLock(t *testing.T) {
	const payload = "payload"
	pointer := pointerForOID(checksumForTestContent(payload), int64(len(payload)))
	root := t.TempDir()
	started, release := make(chan struct{}), make(chan struct{})
	owner := make(chan error, 1)
	go func() {
		owner <- SmudgeContentWithObjectsRoot(t.Context(), root, "file.bin", strings.NewReader(pointer), io.Discard, nil,
			func(_ context.Context, _, _ string) error {
				close(started)
				<-release
				return io.ErrUnexpectedEOF
			})
	}()
	defer func() {
		close(release)
		<-owner
	}()
	select {
	case <-started:
	case err := <-owner:
		owner <- err
		t.Fatalf("first smudge returned before acquiring the lock: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	waiter := make(chan error, 1)
	go func() {
		waiter <- SmudgeContentWithObjectsRoot(ctx, root, "file.bin", strings.NewReader(pointer), io.Discard, nil,
			func(context.Context, string, string) error { return errors.New("second smudge started a download") })
	}()
	select {
	case err := <-waiter:
		t.Fatalf("second smudge returned before cancellation: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-waiter:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("second smudge returned %v, want cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("second smudge is still waiting for the cache lock")
	}
}

func TestSmudgeContentReplacesCorruptCache(t *testing.T) {
	const payload = "correct-payload"
	oid := checksumForTestContent(payload)
	objectsRoot := filepath.Join(t.TempDir(), "objects")
	cachePath, err := cache.ObjectPath(objectsRoot, oid)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, []byte("xxxxxxxxxxxxxxx"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	called := false
	err = SmudgeContentWithObjectsRoot(t.Context(), objectsRoot, "file.bin", strings.NewReader(pointerForOID(oid, int64(len(payload)))), &out, slog.New(slog.NewTextHandler(io.Discard, nil)), func(_ context.Context, _ string, destination string) error {
		called = true
		if _, err := os.Stat(destination); !os.IsNotExist(err) {
			return fmt.Errorf("corrupt cache still exists before download: %v", err)
		}
		return os.WriteFile(destination, []byte(payload), 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	if !called || out.String() != payload {
		t.Fatalf("corrupt cache was not replaced: called=%v output=%q", called, out.String())
	}
}

func TestSmudgeContentHydratesPlaceholderPointer(t *testing.T) {
	const payload = "real payload"
	placeholder := checksumForTestContent("provider metadata")
	pointer := fmt.Sprintf("version https://git-lfs.github.com/spec/v1\next-0-gitdrsplaceholder sha256:%s\noid sha256:%s\nsize %d\n", placeholder, placeholder, len(payload))
	objectsRoot := filepath.Join(t.TempDir(), "objects")
	var output bytes.Buffer
	if err := SmudgeContentWithObjectsRoot(t.Context(), objectsRoot, "file.bin", strings.NewReader(pointer), &output, nil, func(_ context.Context, _ string, destination string) error {
		return os.WriteFile(destination, []byte(payload), 0o644)
	}); err != nil {
		t.Fatal(err)
	}
	if output.String() != payload {
		t.Fatalf("smudged payload = %q, want %q", output.String(), payload)
	}
}

func TestSmudgeContentHydratesPointerLargerThanTwoKiB(t *testing.T) {
	const payload = "cached payload"
	oid := checksumForTestContent(payload)
	objectsRoot := filepath.Join(t.TempDir(), "objects")
	cachePath, err := cache.ObjectPath(objectsRoot, oid)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, []byte(payload), 0o644); err != nil {
		t.Fatal(err)
	}

	pointer := fmt.Sprintf("version https://git-lfs.github.com/spec/v1\next-1-test %s\noid sha256:%s\nsize %d\n", strings.Repeat("x", 3*1024), oid, len(payload))
	if len(pointer) <= 2*1024 {
		t.Fatalf("test pointer size = %d, want more than 2 KiB", len(pointer))
	}
	if _, _, ok := gitpointer.Identity([]byte(pointer)); !ok {
		t.Fatal("test pointer is not accepted by the LFS pointer parser")
	}

	var output bytes.Buffer
	err = SmudgeContentWithObjectsRoot(t.Context(), objectsRoot, "file.bin", strings.NewReader(pointer), &output, nil, func(context.Context, string, string) error {
		return errors.New("cache hit should not download")
	})
	if err != nil {
		t.Fatalf("SmudgeContentWithObjectsRoot: %v", err)
	}
	if output.String() != payload {
		t.Fatalf("smudged output = %q, want cached payload %q", output.String(), payload)
	}
}

func checksumForTestContent(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func setupSmudgeTestRepo(t *testing.T) string {
	t.Helper()

	repo := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = repo
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}

	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(repo); err != nil {
		t.Fatalf("chdir repo: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(cwd)
	})

	return repo
}

func mustObjectPath(t *testing.T, oid string) string {
	t.Helper()
	path, err := cache.ObjectPath(git.LFSObjectsPath, oid)
	if err != nil {
		t.Fatalf("ObjectPath: %v", err)
	}
	return path
}

func pointerForOID(oid string, size int64) string {
	return fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", oid, size)
}
