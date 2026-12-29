package progress

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"
	"time"
)

type PullFile struct {
	Name string
	Oid  string
	Size int64
}

const pullHeartbeatInterval = 2 * time.Second

type pullProgressPhase string

const (
	pullProgressPending             pullProgressPhase = "pending"
	pullProgressResolving           pullProgressPhase = "resolving"
	pullProgressConnecting          pullProgressPhase = "connecting"
	pullProgressWaiting             pullProgressPhase = "waiting"
	pullProgressExternal            pullProgressPhase = "external"
	pullProgressDownloading         pullProgressPhase = "downloading"
	pullProgressVerificationPending pullProgressPhase = "verification_pending"
	pullProgressVerifying           pullProgressPhase = "verifying"
	pullProgressExisting            pullProgressPhase = "existing"
	pullProgressCheckingOut         pullProgressPhase = "checking_out"
	pullProgressCheckedOut          pullProgressPhase = "checked_out"
	pullProgressCompleted           pullProgressPhase = "completed"
	pullProgressFailed              pullProgressPhase = "failed"
)

type pullFileProgress struct {
	path       string
	total      int64
	current    int64
	verified   int64
	checkedOut int64
	phase      pullProgressPhase
	phaseSince time.Time
	lastBytes  time.Time
}

type PullProgressRenderer struct {
	base              *Renderer
	err               error
	planned           bool
	files             map[string]*pullFileProgress
	active            map[string]*pullFileProgress
	completed         int
	failed            int
	checkedOut        int
	downloadPlan      bool
	indexing          bool
	mu                sync.Mutex
	stopHeartbeat     chan struct{}
	heartbeatDone     chan struct{}
	now               func() time.Time
	heartbeatInterval time.Duration
	stage             string
	stageSince        time.Time
}

func NewPull(out io.Writer) *PullProgressRenderer {
	return &PullProgressRenderer{
		base:              NewRenderer(out),
		files:             make(map[string]*pullFileProgress),
		now:               time.Now,
		heartbeatInterval: pullHeartbeatInterval,
	}
}

func (r *PullProgressRenderer) StartHeartbeat() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopHeartbeat != nil || !r.planned {
		return
	}
	r.stopHeartbeat = make(chan struct{})
	r.heartbeatDone = make(chan struct{})
	stop, done := r.stopHeartbeat, r.heartbeatDone
	interval := r.heartbeatInterval
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				r.mu.Lock()
				r.render(false)
				r.mu.Unlock()
			case <-stop:
				return
			}
		}
	}()
}

func (r *PullProgressRenderer) render(force bool) {
	if r.err == nil {
		r.err = r.base.Render(force, r.frame)
	}
}

func (r *PullProgressRenderer) frame() []string {
	lines := make([]string, 0, maxActiveRows+4)
	names := slices.Sorted(maps.Keys(r.active))
	for _, name := range names[:min(len(names), maxActiveRows)] {
		lines = append(lines, r.renderLine(r.active[name]))
	}
	if hidden := len(names) - maxActiveRows; hidden > 0 {
		lines = append(lines, fmt.Sprintf("%d more active", hidden))
	}
	pending := len(r.files) - len(r.active) - r.completed - r.failed - r.checkedOut
	switch {
	case r.indexing:
		lines = append(lines, r.base.Spinner()+"Refreshing Git index")
	case r.stage != "" && pending > 0:
		stage := fmt.Sprintf("%s%s (%s)", r.base.Spinner(), r.stage, r.elapsed(r.stageSince))
		if !r.downloadPlan {
			stage += " · " + fileCount(pending)
		}
		lines = append(lines, stage)
	}
	if r.downloadPlan && pending > 0 {
		lines = append(lines, fmt.Sprintf("%s queued for download", fileCount(pending)))
	}
	if r.completed > 0 || r.failed > 0 || r.checkedOut > 0 {
		summary := r.summary()
		if r.checkedOut > 0 {
			summary += fmt.Sprintf(" · %d checked out", r.checkedOut)
		}
		lines = append(lines, summary)
	}
	return lines
}

func fileCount(n int) string {
	if n == 1 {
		return "1 file"
	}
	return fmt.Sprintf("%d files", n)
}

func (r *PullProgressRenderer) summary() string {
	summary := fmt.Sprintf("Pull · %d/%d files complete", r.completed, len(r.files))
	if r.failed > 0 {
		summary += fmt.Sprintf(" · %d failed", r.failed)
	}
	return summary
}

func (r *PullProgressRenderer) OnPlan(files []PullFile) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.planned = len(files) > 0
	r.stage, r.stageSince = "Checking local object cache", r.now()
	r.files = make(map[string]*pullFileProgress, len(files))
	r.active = make(map[string]*pullFileProgress)
	r.completed, r.failed, r.checkedOut = 0, 0, 0
	r.downloadPlan, r.indexing = false, false
	for _, file := range files {
		r.files[file.Name] = &pullFileProgress{path: file.Name, total: file.Size, phase: pullProgressPending}
	}
	if r.planned {
		r.render(true)
	}
}

func (r *PullProgressRenderer) OnStage(stage string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stage, r.stageSince = stage, r.now()
	r.render(false)
}

func (r *PullProgressRenderer) OnDownloadPlan() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.downloadPlan = true
	r.stage = ""
	r.render(false)
}

func (r *PullProgressRenderer) activate(item *pullFileProgress, phase pullProgressPhase) {
	r.active[item.path] = item
	item.phase, item.phaseSince = phase, r.now()
}

func (r *PullProgressRenderer) OnDownloadStart(file PullFile) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.planned {
		return
	}
	item, ok := r.files[file.Name]
	if !ok {
		return
	}
	item.path = file.Name
	if file.Size > 0 {
		item.total = file.Size
	}
	r.activate(item, pullProgressResolving)
	item.verified = 0
	item.lastBytes = time.Time{}
	r.render(false)
}

func (r *PullProgressRenderer) OnTransferStart(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	item := r.files[id]
	if item == nil || !r.planned || item.phase == pullProgressDownloading {
		return
	}
	item.phase = pullProgressWaiting
	item.phaseSince = r.now()
	r.render(false)
}

func (r *PullProgressRenderer) OnConnectionStart(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	item := r.files[id]
	if item == nil || !r.planned || item.current > 0 {
		return
	}
	item.phase = pullProgressConnecting
	item.phaseSince = r.now()
	r.render(false)
}

func (r *PullProgressRenderer) OnDownloadRestart(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	item := r.files[id]
	if item == nil || !r.planned {
		return
	}
	item.current = 0
	item.verified = 0
	item.lastBytes = time.Time{}
	item.phase = pullProgressConnecting
	item.phaseSince = r.now()
	r.render(false)
}

func (r *PullProgressRenderer) OnExternalTransferStart(file PullFile) {
	r.mu.Lock()
	defer r.mu.Unlock()
	item := r.files[file.Name]
	if item == nil || !r.planned {
		return
	}
	r.activate(item, pullProgressExternal)
	r.render(false)
}

func (r *PullProgressRenderer) OnDownloadProgress(id string, bytesSoFar int64, total int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.planned {
		return
	}
	item, ok := r.files[id]
	if !ok {
		return
	}
	if total > 0 {
		item.total = total
	}
	if bytesSoFar > item.current {
		item.current = bytesSoFar
		item.lastBytes = r.now()
	}
	r.active[id] = item
	item.phase = pullProgressDownloading
	if item.total > 0 && item.current >= item.total {
		item.phase = pullProgressVerificationPending
		item.phaseSince = r.now()
		item.verified = 0
	}
	r.render(false)
}

func (r *PullProgressRenderer) OnVerificationProgress(id string, bytesSoFar int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	item := r.files[id]
	if item == nil || !r.planned {
		return
	}
	if item.phase != pullProgressVerifying {
		r.activate(item, pullProgressVerifying)
	}
	item.verified = bytesSoFar
	r.render(false)
}

func (r *PullProgressRenderer) OnCheckoutStart(file PullFile) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.planned {
		return
	}
	item, ok := r.files[file.Name]
	if !ok {
		return
	}
	r.activate(item, pullProgressCheckingOut)
	item.checkedOut = 0
	if item.total == 0 && file.Size > 0 {
		item.total = file.Size
	}
	r.render(false)
}

func (r *PullProgressRenderer) OnExistingFileVerificationStart(file PullFile) {
	r.mu.Lock()
	defer r.mu.Unlock()
	item := r.files[file.Name]
	if item == nil || !r.planned {
		return
	}
	r.activate(item, pullProgressExisting)
	item.verified = 0
	r.render(false)
}

func (r *PullProgressRenderer) OnExistingFileProgress(id string, bytesSoFar int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	item := r.files[id]
	if item == nil || !r.planned {
		return
	}
	item.verified = bytesSoFar
	r.render(false)
}

func (r *PullProgressRenderer) OnCheckoutProgress(id string, bytesSoFar int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	item := r.files[id]
	if item == nil || !r.planned {
		return
	}
	item.checkedOut = bytesSoFar
	r.render(false)
}

func (r *PullProgressRenderer) OnCheckoutFinished(file PullFile) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if item := r.files[file.Name]; item != nil && item.phase != pullProgressCheckedOut {
		delete(r.active, file.Name)
		item.phase = pullProgressCheckedOut
		r.checkedOut++
	}
}

func (r *PullProgressRenderer) OnIndexRefreshStart() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.indexing = true
	r.render(false)
}

func (r *PullProgressRenderer) OnIndexRefreshEnd() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.indexing = false
}

func (r *PullProgressRenderer) OnCompleted(file PullFile) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if item := r.files[file.Name]; item != nil && item.phase != pullProgressCompleted {
		r.settle(item, pullProgressCompleted)
		r.completed++
		r.render(false)
	}
}

func (r *PullProgressRenderer) OnBatchFailed(files []PullFile) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, file := range files {
		if item := r.files[file.Name]; item != nil && item.phase != pullProgressCompleted && item.phase != pullProgressFailed {
			r.settle(item, pullProgressFailed)
			r.failed++
		}
	}
	r.render(false)
}

func (r *PullProgressRenderer) settle(item *pullFileProgress, phase pullProgressPhase) {
	delete(r.active, item.path)
	if item.phase == pullProgressCheckedOut {
		r.checkedOut--
	}
	item.phase = phase
}

func (r *PullProgressRenderer) Finish() error {
	r.mu.Lock()
	stop, done := r.stopHeartbeat, r.heartbeatDone
	r.stopHeartbeat, r.heartbeatDone = nil, nil
	r.mu.Unlock()
	if stop != nil {
		close(stop)
		<-done
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.planned {
		return r.err
	}
	if r.err == nil {
		summary := r.summary()
		if unfinished := len(r.files) - r.completed - r.failed; unfinished > 0 {
			summary += fmt.Sprintf(" · %d unfinished", unfinished)
		}
		r.err = r.base.Finish([]string{summary})
	}
	r.planned = false
	return r.err
}

func (r *PullProgressRenderer) renderLine(file *pullFileProgress) string {
	if file == nil {
		return ""
	}
	label := TrimLabel(file.path, 40)
	prefix := r.base.Spinner()
	switch file.phase {
	case pullProgressResolving:
		return fmt.Sprintf("%s%s: Resolving download source (%s)", prefix, label, r.elapsed(file.phaseSince))
	case pullProgressConnecting:
		return fmt.Sprintf("%s%s: Opening download connection (%s)", prefix, label, r.elapsed(file.phaseSince))
	case pullProgressWaiting:
		return fmt.Sprintf("%s%s: Connected; waiting for data (%s)", prefix, label, r.elapsed(file.phaseSince))
	case pullProgressExternal:
		return fmt.Sprintf("%s%s: Globus transfer running (%s)", prefix, label, r.elapsed(file.phaseSince))
	case pullProgressVerificationPending:
		return fmt.Sprintf("%s%s: Downloaded; waiting for verification (%s)", prefix, label, r.elapsed(file.phaseSince))
	case pullProgressVerifying:
		return fmt.Sprintf("%s%s %s %s %s verifying download (%s)", prefix, label, RenderProgressBar(file.verified, file.total, 24), RenderPercent(file.verified, file.total), RenderByteProgress(file.verified, file.total, false), r.elapsed(file.phaseSince))
	case pullProgressExisting:
		return fmt.Sprintf("%s%s %s %s %s checking existing file (%s)", prefix, label, RenderProgressBar(file.verified, file.total, 24), RenderPercent(file.verified, file.total), RenderByteProgress(file.verified, file.total, false), r.elapsed(file.phaseSince))
	case pullProgressCheckingOut:
		return fmt.Sprintf("%s%s %s %s %s checking out file (%s)", prefix, label, RenderProgressBar(file.checkedOut, file.total, 24), RenderPercent(file.checkedOut, file.total), RenderByteProgress(file.checkedOut, file.total, false), r.elapsed(file.phaseSince))
	case pullProgressDownloading:
		status := "downloading"
		if !file.lastBytes.IsZero() && r.now().Sub(file.lastBytes) >= 5*time.Second {
			status = "no new data for " + r.elapsed(file.lastBytes)
		}
		return fmt.Sprintf("%s%s %s %s %s %s", prefix, label, RenderProgressBar(file.current, file.total, 24), RenderPercent(file.current, file.total), RenderByteProgress(file.current, file.total, false), status)
	}
	return label
}

func (r *PullProgressRenderer) elapsed(since time.Time) string {
	if since.IsZero() {
		return "0s"
	}
	elapsed := r.now().Sub(since)
	if elapsed < 0 {
		elapsed = 0
	}
	return elapsed.Truncate(time.Second).String()
}
