package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

const progressBarWidth = 30

var progressOutput io.Writer = os.Stderr

type progressWriter struct {
	mu          sync.Mutex
	out         io.Writer
	total       int64
	done        int64
	startCount  int64
	start       time.Time
	lastDraw    time.Time
	lastLineLen int
	finished    bool
	now         func() time.Time
}

func newProgressWriter(out io.Writer, total, current int64) *progressWriter {
	if out == nil {
		out = io.Discard
	}
	if total <= 0 {
		current = 0
	} else if current > total {
		current = total
	}
	now := time.Now
	return &progressWriter{
		out:        out,
		total:      total,
		done:       current,
		startCount: current,
		start:      now(),
		now:        now,
	}
}

func (p *progressWriter) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.done += int64(len(b))
	now := p.now()
	if now.Sub(p.lastDraw) >= 100*time.Millisecond || (p.total > 0 && p.done >= p.total) {
		p.drawLocked(now)
		p.lastDraw = now
	}
	return len(b), nil
}

func (p *progressWriter) Finish() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.finished {
		return
	}
	p.finished = true
	p.drawLocked(p.now())
	fmt.Fprintln(p.out)
}

func (p *progressWriter) drawLocked(now time.Time) {
	line := p.renderLocked(now)
	if len(line) < p.lastLineLen {
		line += strings.Repeat(" ", p.lastLineLen-len(line))
	}
	p.lastLineLen = len(line)
	fmt.Fprintf(p.out, "\r%s", line)
}

func (p *progressWriter) renderLocked(now time.Time) string {
	elapsed := now.Sub(p.start).Seconds()
	if elapsed <= 0 {
		elapsed = 1e-6
	}
	speed := float64(p.done-p.startCount) / elapsed
	speedText := formatBytes(int64(speed)) + "/s"

	if p.total > 0 {
		frac := float64(p.done) / float64(p.total)
		if frac < 0 {
			frac = 0
		}
		if frac > 1 {
			frac = 1
		}
		filled := int(frac * progressBarWidth)
		bar := strings.Repeat("#", filled) + strings.Repeat("-", progressBarWidth-filled)
		eta := "--:--"
		if speed > 0 {
			remaining := p.total - p.done
			if remaining < 0 {
				remaining = 0
			}
			eta = formatETA(time.Duration(float64(remaining) / speed * float64(time.Second)))
		}
		return fmt.Sprintf("[%s] %3.0f%% %s ETA %s", bar, frac*100, speedText, eta)
	}
	return fmt.Sprintf("downloading... %s %s", formatBytes(p.done-p.startCount), speedText)
}

func formatBytes(n int64) string {
	if n < 0 {
		n = 0
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	const suffixes = "KMGTPE"
	if exp >= len(suffixes) {
		exp = len(suffixes) - 1
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), suffixes[exp])
}

func formatETA(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	seconds := int64((d + time.Second - 1) / time.Second)
	if seconds < 0 {
		seconds = 0
	}
	h := seconds / 3600
	m := (seconds % 3600) / 60
	s := seconds % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

func progressReader(r io.Reader, opts downloadOptions, total, current int64) (io.Reader, *progressWriter) {
	if !opts.progress {
		return r, nil
	}
	p := newProgressWriter(progressOutput, total, current)
	return io.TeeReader(r, p), p
}

func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

var stderrIsTerminal = func() bool { return isTerminal(os.Stderr) }
