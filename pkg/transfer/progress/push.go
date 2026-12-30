package progress

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"

	"github.com/calypr/git-drs/pkg/transfer/upload"
)

type uploadFileProgress struct {
	path      string
	total     int64
	current   int64
	completed bool
}

type metadataProgress struct {
	total     int
	completed int
	active    bool
	done      bool
}

type UploadProgressRenderer struct {
	mu                       sync.Mutex
	base                     *Renderer
	err                      error
	planned                  bool
	hadUploads               bool
	metadata                 metadataProgress
	files                    map[string]*uploadFileProgress
	active                   map[string]*uploadFileProgress
	completed                int
	uploaded, totalFiles     int
	registered, totalRecords int
}

func NewUpload(out io.Writer) *UploadProgressRenderer {
	return &UploadProgressRenderer{
		base:  NewRenderer(out),
		files: make(map[string]*uploadFileProgress),
	}
}

func (r *UploadProgressRenderer) renderLocked(force bool) {
	if r.err == nil {
		r.err = r.base.Render(force, r.frame)
	}
}

func (r *UploadProgressRenderer) frame() []string {
	lines := make([]string, 0, maxActiveRows+4)
	if r.metadata.total > 0 && !r.metadata.done {
		lines = append(lines, r.renderMetadataLine())
	}
	ids := slices.Sorted(maps.Keys(r.active))
	for _, id := range ids[:min(len(ids), maxActiveRows)] {
		lines = append(lines, r.renderLine(r.active[id]))
	}
	if hidden := len(ids) - maxActiveRows; hidden > 0 {
		lines = append(lines, fmt.Sprintf("%d more active", hidden))
	}
	if queued := len(r.files) - len(r.active) - r.completed; queued > 0 {
		lines = append(lines, fmt.Sprintf("%s queued for upload", fileCount(queued)))
	}
	if r.completed > 0 {
		lines = append(lines, r.summary())
	}
	return lines
}

func (r *UploadProgressRenderer) summary() string {
	return fmt.Sprintf("Push · %d/%d files uploaded", r.uploaded, r.totalFiles)
}

func (r *UploadProgressRenderer) OnMetadataPlan(plan upload.MetadataPlanSummary) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.totalRecords += plan.TotalObjects
	r.metadata = metadataProgress{
		total:  plan.TotalObjects,
		active: plan.TotalObjects > 0,
		done:   false,
	}
	if plan.TotalObjects > 0 {
		r.renderLocked(true)
	}
}

func (r *UploadProgressRenderer) OnMetadataProgress(ev upload.MetadataProgressEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()

	before := r.metadata.completed
	if ev.Total > 0 {
		r.totalRecords += ev.Total - r.metadata.total
		r.metadata.total = ev.Total
	}
	if ev.Completed > r.metadata.completed {
		r.metadata.completed = ev.Completed
	}
	if ev.Phase == upload.MetadataProgressRegistering {
		r.metadata.active = true
	}
	if ev.Phase == upload.MetadataProgressCompleted {
		r.metadata.active = false
		r.metadata.done = true
		if r.metadata.total > 0 {
			r.metadata.completed = r.metadata.total
		}
	}
	r.registered += r.metadata.completed - before
	if r.metadata.total > 0 {
		r.renderLocked(false)
	}
}

func (r *UploadProgressRenderer) OnUploadPlan(plan upload.UploadPlanSummary) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.planned = plan.TotalFiles > 0
	r.hadUploads = r.hadUploads || r.planned
	r.files = make(map[string]*uploadFileProgress, len(plan.Files))
	r.active = make(map[string]*uploadFileProgress)
	r.completed = 0
	r.totalFiles += len(plan.Files)
	for _, file := range plan.Files {
		r.files[file.OID] = &uploadFileProgress{
			path:  file.Path,
			total: file.Bytes,
		}
	}
	if r.planned {
		r.renderLocked(true)
	}
}

func (r *UploadProgressRenderer) OnUploadProgress(ev upload.UploadProgressEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.planned {
		return
	}
	file, ok := r.files[ev.OID]
	if !ok {
		return
	}
	if ev.Path != "" {
		file.path = ev.Path
	}
	if ev.TotalBytes > 0 {
		file.total = ev.TotalBytes
	}
	if ev.BytesSoFar > file.current {
		file.current = ev.BytesSoFar
	}
	if ev.Phase == upload.UploadProgressUploading && !file.completed {
		r.active[ev.OID] = file
	}
	if ev.Phase == upload.UploadProgressCompleted && !file.completed {
		delete(r.active, ev.OID)
		r.completed++
		r.uploaded++
		file.completed = true
		if file.total > 0 {
			file.current = file.total
		}
	}
	r.renderLocked(false)
}

func (r *UploadProgressRenderer) Finish() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.totalFiles == 0 && r.totalRecords == 0 {
		return r.err
	}
	var lines []string
	if r.totalRecords > 0 {
		lines = append(lines, fmt.Sprintf("Push · %d/%d metadata records registered", r.registered, r.totalRecords))
	}
	if r.totalFiles > 0 {
		lines = append(lines, r.summary())
	}
	if r.err == nil {
		r.err = r.base.Finish(lines)
	}
	r.planned = false
	r.metadata = metadataProgress{}
	r.uploaded, r.totalFiles, r.registered, r.totalRecords = 0, 0, 0, 0
	return r.err
}

func (r *UploadProgressRenderer) HadUploads() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r != nil && r.hadUploads
}

func (r *UploadProgressRenderer) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

func (r *UploadProgressRenderer) renderLine(file *uploadFileProgress) string {
	label := "preparing upload"
	if file.path != "" {
		label = TrimLabel(file.path, 40)
	}
	current := VisibleProgressBytes(file.current, file.total, false)
	bar := RenderProgressBar(current, file.total, 24)
	pct := RenderPercentCapped(current, file.total, false)
	bytesLabel := RenderByteProgress(current, file.total, false)
	return fmt.Sprintf("%s%s %s %s %s", r.base.Spinner(), label, bar, pct, bytesLabel)
}

func (r *UploadProgressRenderer) renderMetadataLine() string {
	total := r.metadata.total
	completed := r.metadata.completed
	if completed < 0 {
		completed = 0
	}
	if total > 0 && completed > total {
		completed = total
	}
	prefix := ""
	if r.metadata.active && !r.metadata.done {
		prefix = r.base.Spinner()
	}
	bar := RenderProgressBar(int64(completed), int64(total), 24)
	pct := RenderPercent(int64(completed), int64(total))
	return fmt.Sprintf("%sregistering metadata %s %s %d/%d", prefix, bar, pct, completed, total)
}
