package progress

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/mattn/go-isatty"
	"golang.org/x/term"
)

const NonTTYProgressInterval = 2 * time.Second
const maxActiveRows = 8

var SpinnerFrames = []string{"|", "/", "-", `\`}

type Renderer struct {
	out           io.Writer
	isTTY         bool
	now           func() time.Time
	lastRender    time.Time
	active        bool
	renderedLines int
	spinnerIndex  int
	ttyInterval   time.Duration
	lastFrame     string
}

func NewRenderer(out io.Writer) *Renderer {
	return &Renderer{
		out:         out,
		isTTY:       IsWriterTTY(out) && os.Getenv("TERM") != "dumb",
		now:         time.Now,
		ttyInterval: 100 * time.Millisecond,
	}
}

func IsWriterTTY(w io.Writer) bool {
	type fdWriter interface{ Fd() uintptr }
	f, ok := w.(fdWriter)
	if !ok {
		return false
	}
	fd := f.Fd()
	return isatty.IsTerminal(fd) || isatty.IsCygwinTerminal(fd)
}

// The transfer renderers serialize calls with their existing progress locks.
func (r *Renderer) SetClock(now func() time.Time) {
	r.now = now
}

func (r *Renderer) SetTTY(isTTY bool) {
	r.isTTY = isTTY
}

func (r *Renderer) Render(force bool, frame func() []string) error {
	now := r.now()
	interval := NonTTYProgressInterval
	if r.isTTY {
		interval = r.ttyInterval
	}
	if !force && r.active && now.Sub(r.lastRender) < interval {
		return nil
	}
	lines := frame()
	if len(lines) == 0 {
		return nil
	}
	r.lastRender = now
	r.spinnerIndex = (r.spinnerIndex + 1) % len(SpinnerFrames)
	r.active = true
	return r.writeFrame(lines)
}

func (r *Renderer) Finish(lines []string) error {
	if !r.active {
		return nil
	}
	err := r.writeFrame(lines)
	r.active = false
	r.renderedLines = 0
	r.lastFrame = ""
	return err
}

func (r *Renderer) Spinner() string {
	if !r.isTTY {
		return ""
	}
	return SpinnerFrames[r.spinnerIndex] + " "
}

func (r *Renderer) writeFrame(lines []string) error {
	var frame strings.Builder
	width := 0
	if r.isTTY {
		if r.renderedLines > 0 {
			fmt.Fprintf(&frame, "\r\x1b[%dA\x1b[J", r.renderedLines)
		}
		if f, ok := r.out.(interface{ Fd() uintptr }); ok {
			if cols, _, err := term.GetSize(int(f.Fd())); err == nil {
				width = cols
			}
		}
		r.renderedLines = len(lines)
	}
	for _, line := range lines {
		// Leave one column free to avoid terminal autowrap. Byte length
		// conservatively accounts for the width of multibyte characters.
		if width > 0 && len(line) >= width {
			end := width - 1
			for end > 0 && !utf8.RuneStart(line[end]) {
				end--
			}
			line = line[:end]
		}
		fmt.Fprintln(&frame, line)
	}
	text := frame.String()
	if !r.isTTY && text == r.lastFrame {
		return nil
	}
	r.lastFrame = text
	_, err := io.WriteString(r.out, text)
	return err
}

func TrimLabel(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '�'
		}
		return r
	}, s)
	if max <= 3 || utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	return "..." + string(runes[len(runes)-(max-3):])
}

func RenderProgressBar(current, total int64, width int) string {
	if width <= 0 {
		return "[]"
	}
	if total <= 0 {
		return "[" + Spaces(width) + "]"
	}
	if current < 0 {
		current = 0
	}
	if current > total {
		current = total
	}
	filled := int((current * int64(width)) / total)
	if filled > width {
		filled = width
	}
	return "[" + strings.Repeat("=", filled) + Spaces(width-filled) + "]"
}

func RenderPercent(current, total int64) string {
	if total <= 0 {
		return "  0.0%"
	}
	if current < 0 {
		current = 0
	}
	if current > total {
		current = total
	}
	value := (float64(current) * 100.0) / float64(total)
	return fmt.Sprintf("%5.1f%%", value)
}

func RenderPercentCapped(current, total int64, completed bool) string {
	if total <= 0 {
		return "  0.0%"
	}
	if current < 0 {
		current = 0
	}
	if current > total {
		current = total
	}
	value := (float64(current) * 100.0) / float64(total)
	if !completed && current < total && value > 99.9 {
		value = 99.9
	}
	return fmt.Sprintf("%5.1f%%", value)
}

func FormatBinaryBytes(n int64) string {
	if n <= 0 {
		return "0 B"
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for value := n / unit; value >= unit && exp < 5; value /= unit {
		div *= unit
		exp++
	}
	suffix := []string{"KiB", "MiB", "GiB", "TiB", "PiB", "EiB"}[exp]
	return fmt.Sprintf("%.1f %s", float64(n)/float64(div), suffix)
}

func VisibleProgressBytes(current, total int64, completed bool) int64 {
	if current < 0 {
		current = 0
	}
	if total <= 0 {
		return current
	}
	if current > total {
		current = total
	}
	if !completed && current >= total {
		return total - 1
	}
	return current
}

func RenderByteProgress(current, total int64, completed bool) string {
	formattedTotal := FormatBinaryBytes(total)
	formattedCurrent := FormatBinaryBytes(current)
	if !completed && total > 0 && current < total && formattedCurrent == formattedTotal {
		formattedCurrent = "<" + formattedTotal
	}
	return fmt.Sprintf("%s/%s", formattedCurrent, formattedTotal)
}

func Spaces(count int) string {
	if count <= 0 {
		return ""
	}
	return strings.Repeat(" ", count)
}
