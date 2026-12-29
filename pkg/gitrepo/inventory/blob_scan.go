package inventory

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"

	"github.com/calypr/git-drs/pkg/gitrepo/pointer"
)

func scanSmallGitBlobs(ctx context.Context, repoDir string, objectIDs []string, visit func(string, []byte)) error {
	if len(objectIDs) == 0 {
		return nil
	}
	var smallObjectIDs []string
	err := readGitBatch(ctx, repoDir, "--batch-check", objectIDs, func(reader *bufio.Reader) error {
		scanner := bufio.NewScanner(reader)
		for scanner.Scan() {
			fields := strings.Fields(scanner.Text())
			if len(fields) != 3 || fields[1] != "blob" {
				continue
			}
			size, err := strconv.ParseInt(fields[2], 10, 64)
			if err == nil && size >= 0 && size <= pointer.MaxFileBytes {
				smallObjectIDs = append(smallObjectIDs, fields[0])
			}
		}
		return scanner.Err()
	})
	if err != nil || len(smallObjectIDs) == 0 {
		return err
	}

	return readGitBatch(ctx, repoDir, "--batch", smallObjectIDs, func(reader *bufio.Reader) error {
		buffer := make([]byte, pointer.MaxFileBytes)
		for _, oid := range smallObjectIDs {
			header, err := reader.ReadString('\n')
			if err != nil {
				return fmt.Errorf("read git cat-file header for %s: %w", oid, err)
			}
			if strings.HasSuffix(strings.TrimSpace(header), " missing") {
				continue
			}
			fields := strings.Fields(header)
			if len(fields) != 3 || fields[0] != oid || fields[1] != "blob" {
				return fmt.Errorf("unexpected git cat-file blob header %q for %s", header, oid)
			}
			size, err := strconv.Atoi(fields[2])
			if err != nil || size < 0 || int64(size) > pointer.MaxFileBytes {
				return fmt.Errorf("unexpected git cat-file object size in header %q", header)
			}
			payload := buffer[:size]
			if _, err := io.ReadFull(reader, payload); err != nil {
				return fmt.Errorf("read git blob %s: %w", oid, err)
			}
			separator, err := reader.ReadByte()
			if err != nil {
				return fmt.Errorf("read git blob separator %s: %w", oid, err)
			}
			if separator != '\n' {
				return fmt.Errorf("unexpected git blob separator for %s: %q", oid, separator)
			}
			visit(oid, payload)
		}
		_, err := io.Copy(io.Discard, reader)
		return err
	})
}

func readGitBatch(ctx context.Context, repoDir, mode string, objectIDs []string, read func(*bufio.Reader) error) (retErr error) {
	cmd := exec.CommandContext(ctx, "git", "cat-file", mode)
	cmd.Dir = repoDir
	cmd.Stdin = strings.NewReader(strings.Join(objectIDs, "\n") + "\n")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdout.Close()
		return err
	}
	defer func() {
		if retErr != nil {
			_ = cmd.Process.Kill()
			_ = stdout.Close()
		}
		if err := cmd.Wait(); err != nil && retErr == nil {
			retErr = fmt.Errorf("git cat-file %s: %w: %s", mode, err, strings.TrimSpace(stderr.String()))
		}
	}()
	return read(bufio.NewReader(stdout))
}
