package progress

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/calypr/git-drs/pkg/transfer/upload"
)

func TestUploadProgressRendererTTY(t *testing.T) {
	var out bytes.Buffer
	r := NewUpload(&out)
	r.base.SetTTY(true)
	r.base.ttyInterval = 0

	r.OnUploadPlan(upload.UploadPlanSummary{
		Files: []upload.UploadPlanFile{
			{OID: "oid-1", Path: "a.bin", Bytes: 100},
			{OID: "oid-2", Path: "b.bin", Bytes: 100},
		},
		TotalFiles: 2,
		TotalBytes: 200,
	})
	r.OnUploadProgress(upload.UploadProgressEvent{OID: "oid-1", Path: "a.bin", BytesSoFar: 0, TotalBytes: 100, Phase: upload.UploadProgressUploading})
	r.OnUploadProgress(upload.UploadProgressEvent{OID: "oid-1", Path: "a.bin", BytesSoFar: 50, BytesSinceLast: 50, TotalBytes: 100, Phase: upload.UploadProgressUploading})
	r.OnUploadProgress(upload.UploadProgressEvent{OID: "oid-1", Path: "a.bin", BytesSoFar: 100, TotalBytes: 100, Phase: upload.UploadProgressCompleted})
	r.OnUploadProgress(upload.UploadProgressEvent{OID: "oid-2", Path: "b.bin", BytesSoFar: 0, TotalBytes: 100, Phase: upload.UploadProgressUploading})
	r.OnUploadProgress(upload.UploadProgressEvent{OID: "oid-2", Path: "b.bin", BytesSoFar: 100, TotalBytes: 100, Phase: upload.UploadProgressCompleted})
	r.Finish()
	if !r.HadUploads() {
		t.Fatal("completed upload plan must remain visible after Finish")
	}

	got := out.String()
	if !strings.Contains(got, "a.bin [============            ]  50.0% 50 B/100 B") {
		t.Fatalf("expected first file uploading line, got %q", got)
	}
	if !strings.Contains(got, "2 files queued for upload") {
		t.Fatalf("expected second file pending line, got %q", got)
	}
	if !strings.Contains(got, "Push · 2/2 files uploaded") {
		t.Fatalf("expected completed second file line, got %q", got)
	}
}

func TestUploadProgressRendererNonTTYThrottles(t *testing.T) {
	var out bytes.Buffer
	r := NewUpload(&out)
	r.base.SetTTY(false)
	now := time.Unix(0, 0)
	r.base.SetClock(func() time.Time { return now })

	r.OnUploadPlan(upload.UploadPlanSummary{
		Files:      []upload.UploadPlanFile{{OID: "oid-1", Path: "a.bin", Bytes: 100}},
		TotalFiles: 1,
		TotalBytes: 100,
	})
	first := out.String()
	if first == "" {
		t.Fatal("expected initial non-tty progress line")
	}

	r.OnUploadProgress(upload.UploadProgressEvent{OID: "oid-1", Path: "a.bin", BytesSoFar: 10, BytesSinceLast: 10, TotalBytes: 100, Phase: upload.UploadProgressUploading})
	if out.String() != first {
		t.Fatalf("expected throttled output to remain unchanged, got %q", out.String())
	}

	now = now.Add(3 * time.Second)
	r.OnUploadProgress(upload.UploadProgressEvent{OID: "oid-1", Path: "a.bin", BytesSoFar: 100, TotalBytes: 100, Phase: upload.UploadProgressCompleted})
	got := out.String()
	if strings.Count(got, "\n") < 2 {
		t.Fatalf("expected throttled summary updates, got %q", got)
	}
}

func TestUploadProgressRendererMetadataOnly(t *testing.T) {
	var out bytes.Buffer
	r := NewUpload(&out)
	r.base.SetTTY(true)
	r.base.ttyInterval = 0

	r.OnMetadataPlan(upload.MetadataPlanSummary{TotalObjects: 3})
	r.OnMetadataProgress(upload.MetadataProgressEvent{Completed: 0, Total: 3, Phase: upload.MetadataProgressRegistering})
	r.OnMetadataProgress(upload.MetadataProgressEvent{Completed: 3, Total: 3, Phase: upload.MetadataProgressCompleted})
	r.Finish()
	if r.HadUploads() {
		t.Fatal("metadata-only plan reported a payload upload")
	}

	got := out.String()
	if !strings.Contains(got, "registering metadata") {
		t.Fatalf("expected metadata line, got %q", got)
	}
}

func TestUploadProgressRendererConcurrentProgress(t *testing.T) {
	var out bytes.Buffer
	r := NewUpload(&out)
	r.base.SetTTY(true)
	r.base.ttyInterval = 0

	r.OnUploadPlan(upload.UploadPlanSummary{
		Files: []upload.UploadPlanFile{
			{OID: "oid-1", Path: "a.bin", Bytes: 100},
			{OID: "oid-2", Path: "b.bin", Bytes: 100},
		},
		TotalFiles: 2,
		TotalBytes: 200,
	})

	events := []upload.UploadProgressEvent{
		{OID: "oid-1", Path: "a.bin", BytesSoFar: 10, BytesSinceLast: 10, TotalBytes: 100, Phase: upload.UploadProgressUploading},
		{OID: "oid-2", Path: "b.bin", BytesSoFar: 20, BytesSinceLast: 20, TotalBytes: 100, Phase: upload.UploadProgressUploading},
		{OID: "oid-1", Path: "a.bin", BytesSoFar: 100, TotalBytes: 100, Phase: upload.UploadProgressCompleted},
		{OID: "oid-2", Path: "b.bin", BytesSoFar: 100, TotalBytes: 100, Phase: upload.UploadProgressCompleted},
	}

	var wg sync.WaitGroup
	wg.Add(len(events))
	for _, ev := range events {
		ev := ev
		go func() {
			defer wg.Done()
			r.OnUploadProgress(ev)
		}()
	}
	wg.Wait()
	r.Finish()

	if got := out.String(); !strings.HasSuffix(got, "Push · 2/2 files uploaded\n") {
		t.Fatalf("expected both files to complete under concurrent updates, got %q", got)
	}
}

func TestUploadProgressSummaryIncludesEarlierBatches(t *testing.T) {
	var out bytes.Buffer
	r := NewUpload(&out)
	for i, oid := range []string{"first", "second"} {
		r.OnUploadPlan(upload.UploadPlanSummary{
			TotalFiles: 1,
			Files:      []upload.UploadPlanFile{{OID: oid, Bytes: 1}},
		})
		r.OnUploadProgress(upload.UploadProgressEvent{OID: oid, Phase: upload.UploadProgressCompleted})
		n := i + 1
		r.OnMetadataPlan(upload.MetadataPlanSummary{TotalObjects: n})
		r.OnMetadataProgress(upload.MetadataProgressEvent{Total: n, Completed: n, Phase: upload.MetadataProgressCompleted})
	}
	if err := r.Finish(); err != nil {
		t.Fatal(err)
	}
	want := "Push · 3/3 metadata records registered\nPush · 2/2 files uploaded\n"
	if got := out.String(); !strings.HasSuffix(got, want) {
		t.Fatalf("push output = %q, want final summary %q", got, want)
	}
}
