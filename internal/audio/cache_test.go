package audio

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"time"
)

func TestCachePathsPreserveYouTubeAndSeparateSources(t *testing.T) {
	c := Cache{dir: t.TempDir()}
	if got := filepath.Base(c.path(Track{ID: "dQw4w9WgXcQ", Source: "Youtube"})); got != "dQw4w9WgXcQ.ogg" {
		t.Fatalf("YouTube cache name = %q", got)
	}
	first := c.path(Track{ID: "12345", Source: "Soundcloud"})
	second := c.path(Track{ID: "12345", Source: "Vimeo"})
	if first == second {
		t.Fatal("different sources share a cache path")
	}
	if got := filepath.Dir(c.path(Track{ID: "../../track"})); got != c.dir {
		t.Fatalf("cache file escaped cache directory: %q", got)
	}
}

func TestPrepareCancellationKeepsOtherWaiters(t *testing.T) {
	c, err := NewCache(t.TempDir(), "unused-ffmpeg", 1, 1, &YtDlp{Bin: "unused-yt-dlp"}, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	// Block the worker before starting any external commands.
	c.sem <- struct{}{}
	track := Track{ID: "test", Source: "Youtube"}
	jobPath := c.path(track)
	resultFor := func(ctx context.Context) <-chan error {
		result := make(chan error, 1)
		go func() {
			_, err := c.Prepare(ctx, track)
			result <- err
		}()
		return result
	}
	firstCtx, cancelFirst := context.WithCancel(t.Context())
	defer cancelFirst()
	secondCtx, cancelSecond := context.WithCancel(t.Context())
	defer cancelSecond()
	first, second := resultFor(firstCtx), resultFor(secondCtx)

	var job *prepareJob
	deadline := time.After(3 * time.Second)
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for job == nil {
		select {
		case <-deadline:
			t.Fatal("callers did not share a cache preparation")
		case <-tick.C:
			c.mu.Lock()
			if pending := c.inflight[jobPath]; pending != nil && pending.waiters == 2 {
				job = pending
			}
			c.mu.Unlock()
		}
	}
	cancelFirst()
	select {
	case err := <-first:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("first caller: %v", err)
		}
	case <-deadline:
		t.Fatal("first caller did not return after cancellation")
	}
	select {
	case <-job.done:
		t.Fatal("canceling one caller stopped the shared job")
	default:
	}
	cancelSecond()
	select {
	case err := <-second:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("second caller: %v", err)
		}
	case <-deadline:
		t.Fatal("second caller did not return after cancellation")
	}
	select {
	case <-job.done:
	case <-deadline:
		t.Fatal("shared job remained after all callers canceled")
	}
}
