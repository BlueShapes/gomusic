package audio

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"
)

const sourceProbeTimeout = 15 * time.Second

// ErrProbeBusy means playback is using the available downloader slots.
var ErrProbeBusy = errors.New("source probe skipped while playback is active")

// ProbeSource downloads a small real media fragment using the same yt-dlp
// format and settings as recorded playback. It writes no cache files.
func (c *Cache) ProbeSource(parent context.Context, sourceURL string) error {
	if err := parent.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, sourceProbeTimeout)
	defer cancel()

	probe := &sourceProbe{cancel: cancel}
	c.mu.Lock()
	if c.slotWaiters > 0 || c.probe != nil {
		c.mu.Unlock()
		return ErrProbeBusy
	}
	select {
	case c.sem <- struct{}{}:
		c.probe = probe
		c.mu.Unlock()
	default:
		c.mu.Unlock()
		return ErrProbeBusy
	}
	defer func() {
		cancel()
		c.mu.Lock()
		if c.probe == probe {
			c.probe = nil
		}
		<-c.sem
		c.mu.Unlock()
	}()

	cmd := exec.CommandContext(ctx, c.yt.Bin, c.probeArgs(sourceURL)...)
	isolateDownloader(cmd)
	cmd.WaitDelay = 2 * time.Second
	var output byteCounter
	cmd.Stdout = &output
	err := cmd.Run()

	c.mu.Lock()
	preempted := probe.preempted
	c.mu.Unlock()
	if preempted {
		return ErrProbeBusy
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("yt-dlp source probe failed: %w", err)
	}
	if output.bytes == 0 {
		return errors.New("yt-dlp source probe returned no media data")
	}
	return nil
}

func (c *Cache) probeArgs(sourceURL string) []string {
	args := append(c.ytDownloadArgs(false), "--test", "--", sourceURL)
	return c.yt.args(args...)
}

type byteCounter struct {
	bytes int64
}

func (w *byteCounter) Write(p []byte) (int, error) {
	w.bytes += int64(len(p))
	return len(p), nil
}
