package download

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/calypr/git-drs/pkg/drs/terra"
)

const concurrentDownloadPayload = "concurrent download payload"

func concurrentDownloadResolver(endpoint string) *staticResolver {
	sum := sha256.Sum256([]byte(concurrentDownloadPayload))
	return &staticResolver{object: &terra.ResolvedObject{
		Size:          int64(len(concurrentDownloadPayload)),
		Checksums:     []terra.Checksum{{Type: "sha256", Checksum: fmt.Sprintf("%x", sum)}},
		AccessMethods: []terra.AccessMethod{{Type: "https", AccessURL: &terra.ResolvedAccess{URL: endpoint}}},
	}}
}

func TestDownloadToCacheWorker(t *testing.T) {
	endpoint := os.Getenv("GIT_DRS_TEST_DOWNLOAD_URL")
	if endpoint == "" {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	fmt.Println("ready")
	if err := TerraToCache(ctx, concurrentDownloadResolver(endpoint), "drs://example.org/object", os.Getenv("GIT_DRS_TEST_DOWNLOAD_DESTINATION")); err != nil {
		t.Fatal(err)
	}
}

func TestDownloadToCacheSerializesConcurrentProcesses(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	firstStarted := make(chan struct{})
	secondStarted := make(chan struct{}, 1)
	releaseFirst := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseFirst) })
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.Header().Set("Content-Length", fmt.Sprint(len(concurrentDownloadPayload)))
			_, _ = io.WriteString(w, concurrentDownloadPayload[:4])
			w.(http.Flusher).Flush()
			close(firstStarted)
			select {
			case <-releaseFirst:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, concurrentDownloadPayload[4:])
		} else {
			secondStarted <- struct{}{}
			_, _ = io.WriteString(w, concurrentDownloadPayload)
		}
	}))
	defer server.Close()
	defer release()
	destination := filepath.Join(t.TempDir(), "objects", "object")
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- TerraToCache(ctx, concurrentDownloadResolver(server.URL), "drs://example.org/object", destination)
	}()
	select {
	case <-firstStarted:
	case <-ctx.Done():
		t.Fatal("first download did not start")
	}

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDownloadToCacheWorker$")
	cmd.Env = append(os.Environ(), "GIT_DRS_TEST_DOWNLOAD_URL="+server.URL, "GIT_DRS_TEST_DOWNLOAD_DESTINATION="+destination)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	if ready, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || strings.TrimSpace(ready) != "ready" {
		t.Fatalf("second process did not start: %q (%v)", ready, err)
	}
	select {
	case <-secondStarted:
		t.Error("second process downloaded while the first owned the partial file")
	case <-time.After(200 * time.Millisecond):
	}
	release()
	if err := <-firstDone; err != nil {
		t.Fatalf("first download: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("second download: %v: %s", err, stderr.String())
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("storage requests = %d, want one shared transfer", got)
	}
	got, err := os.ReadFile(destination)
	if err != nil || string(got) != concurrentDownloadPayload {
		t.Fatalf("cached payload = %q, error = %v", got, err)
	}
	if _, err := os.Stat(destination + ".git-drs-partial"); !os.IsNotExist(err) {
		t.Fatalf("partial file remained after promotion: %v", err)
	}
}
