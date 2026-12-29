package filter

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// IndexPathsClean checks selected, ordinary tracked paths from the worktree root.
func IndexPathsClean(ctx context.Context, worktreeRoot string, paths []string) bool {
	batches := gitPathspecBatches(paths)
	args := []string{"ls-files", "-v", "-z"}
	if len(batches) == 1 {
		args = append(args, "--")
		args = append(args, batches[0]...)
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = worktreeRoot
	flags, err := cmd.Output()
	if err != nil {
		return false
	}
	wanted := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		wanted[path] = struct{}{}
	}
	listed := make(map[string]struct{}, len(paths))
	for _, entry := range strings.Split(strings.TrimSuffix(string(flags), "\x00"), "\x00") {
		if len(entry) < 3 {
			continue
		}
		path := entry[2:]
		if _, ok := wanted[path]; !ok {
			continue
		}
		if entry[:2] != "H " {
			return false
		}
		listed[path] = struct{}{}
	}
	if len(listed) != len(paths) {
		return false
	}
	for _, path := range paths {
		if _, ok := listed[path]; !ok {
			return false
		}
	}
	manifestPath, err := createIndexRefreshManifest(paths, nil)
	if err != nil {
		return false
	}
	defer os.Remove(manifestPath)
	for _, batch := range batches {
		args := append([]string{"diff-files", "--quiet", "--"}, batch...)
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = worktreeRoot
		cmd.Env = commandEnvWithOverrides(os.Environ(), map[string]string{
			IndexRefreshEnv:         "1",
			IndexRefreshReceiptsEnv: manifestPath,
		})
		if err := cmd.Run(); err != nil {
			return false
		}
	}
	return true
}

const (
	gitPathspecBatchByteLimit  = 16 << 10
	gitPathspecBatchCountLimit = 128
)

func gitPathspecBatches(paths []string) [][]string {
	var batches [][]string
	var batch []string
	bytesUsed := 0
	for _, path := range paths {
		if path == "" {
			continue
		}
		pathspec := ":(literal)" + path
		pathBytes := len(pathspec) + 1
		if len(batch) > 0 && (len(batch) >= gitPathspecBatchCountLimit || bytesUsed+pathBytes > gitPathspecBatchByteLimit) {
			batches = append(batches, batch)
			batch = nil
			bytesUsed = 0
		}
		batch = append(batch, pathspec)
		bytesUsed += pathBytes
	}
	if len(batch) > 0 {
		batches = append(batches, batch)
	}
	return batches
}

// RefreshIndex updates Git's stat data for paths hydrated from indexed pointers.
func RefreshIndex(ctx context.Context, worktreeRoot string, paths []string, receipts []IndexRefreshReceipt) error {
	receiptsByPath := make(map[string][]IndexRefreshReceipt, len(receipts))
	for _, receipt := range receipts {
		path := filepath.ToSlash(filepath.Clean(receipt.Path))
		receipt.Path = path
		receiptsByPath[path] = append(receiptsByPath[path], receipt)
	}
	// The clean filter reads the manifest for each file. Keep it bounded even
	// when a pull has hydrated thousands of paths.
	for batch := range slices.Chunk(paths, gitPathspecBatchCountLimit) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := refreshGitIndexBatch(ctx, worktreeRoot, batch, receiptsByPath); err != nil {
			return err
		}
	}
	return nil
}

func refreshGitIndexBatch(ctx context.Context, worktreeRoot string, paths []string, receiptsByPath map[string][]IndexRefreshReceipt) error {
	cmd := exec.CommandContext(ctx, "git", "add", "--pathspec-from-file=-", "--pathspec-file-nul")
	// Give Git a chance to release its index lock before forcing it to exit.
	if runtime.GOOS != "windows" {
		cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	}
	cmd.WaitDelay = 500 * time.Millisecond
	cmd.Dir = worktreeRoot
	var pathspecs bytes.Buffer
	trustedReceipts := make([]IndexRefreshReceipt, 0, len(paths))
	for _, path := range paths {
		pathspecs.WriteString(":(literal)")
		pathspecs.WriteString(path)
		pathspecs.WriteByte(0)
		normalized := filepath.ToSlash(filepath.Clean(path))
		trustedReceipts = append(trustedReceipts, receiptsByPath[normalized]...)
	}
	cmd.Stdin = &pathspecs
	manifestPath, err := createIndexRefreshManifest(paths, trustedReceipts)
	if err != nil {
		return err
	}
	defer os.Remove(manifestPath)
	cmd.Env = commandEnvWithOverrides(os.Environ(), map[string]string{
		IndexRefreshEnv:         "1",
		IndexRefreshReceiptsEnv: manifestPath,
	})
	out, err := cmd.CombinedOutput()
	if ctxErr := ctx.Err(); ctxErr != nil && err != nil {
		return ctxErr
	}
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			return fmt.Errorf("failed to refresh git index for hydrated files: %w", err)
		}
		return fmt.Errorf("failed to refresh git index for hydrated files: %w: %s", err, msg)
	}
	return nil
}

func createIndexRefreshManifest(paths []string, receipts []IndexRefreshReceipt) (string, error) {
	data, err := MarshalIndexRefreshManifest(paths, receipts)
	if err != nil {
		return "", fmt.Errorf("encode index refresh manifest: %w", err)
	}
	manifest, err := os.CreateTemp("", "git-drs-index-refresh-*.json")
	if err != nil {
		return "", fmt.Errorf("create index refresh manifest: %w", err)
	}
	path := manifest.Name()
	if _, err := manifest.Write(data); err != nil {
		_ = manifest.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("write index refresh manifest: %w", err)
	}
	if err := manifest.Close(); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("close index refresh manifest: %w", err)
	}
	return path, nil
}

func commandEnvWithOverrides(env []string, overrides map[string]string) []string {
	result := make([]string, 0, len(env)+len(overrides))
	for _, entry := range env {
		key, _, ok := strings.Cut(entry, "=")
		if ok {
			if _, replaced := overrides[key]; replaced {
				continue
			}
		}
		result = append(result, entry)
	}
	for key, value := range overrides {
		if value != "" {
			result = append(result, key+"="+value)
		}
	}
	return result
}
