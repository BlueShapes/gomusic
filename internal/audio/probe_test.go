package audio

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"testing"
	"time"
)

func TestProbeArgumentsMatchThePlaybackFormat(t *testing.T) {
	yt := &YtDlp{
		Bin:       "yt-dlp",
		Cookies:   "cookies.txt",
		ExtraArgs: []string{"--no-js-runtimes", "--js-runtimes", "node"},
	}
	cache := &Cache{yt: yt}
	args := cache.probeArgs("https://youtube.com/watch?v=example")
	for _, flag := range []string{
		"bestaudio[ext=webm]/bestaudio/best",
		"--no-playlist", "--playlist-items", "1", "--no-progress",
		"--match-filter", "!is_live",
		"--test", "-o", "-", "--js-runtimes", "node",
	} {
		if !slices.Contains(args, flag) {
			t.Errorf("probe args %q do not include %q", args, flag)
		}
	}
	if !reflect.DeepEqual(args[len(args)-2:], []string{"--", "https://youtube.com/watch?v=example"}) {
		t.Fatalf("probe must pass the URL after --: %q", args)
	}
	if !slices.Contains(args, "cookies.txt") {
		t.Fatalf("probe omitted the configured cookies file: %q", args)
	}
}

func TestProbeReturnsBusyWhenPlaybackOwnsTheSlot(t *testing.T) {
	cache := &Cache{
		yt:  &YtDlp{Bin: "unused-yt-dlp"},
		sem: make(chan struct{}, 1),
	}
	cache.sem <- struct{}{}
	if err := cache.ProbeSource(t.Context(), "https://youtube.com/watch?v=example"); !errors.Is(err, ErrProbeBusy) {
		t.Fatalf("probe with occupied playback slot = %v, want ErrProbeBusy", err)
	}
	if len(cache.sem) != 1 {
		t.Fatalf("busy probe changed semaphore occupancy: %d", len(cache.sem))
	}
}

func TestProbeReturnsBusyWhenAnotherProbeIsActive(t *testing.T) {
	cache := &Cache{
		yt:  &YtDlp{Bin: "unused-yt-dlp"},
		sem: make(chan struct{}, 2),
	}
	cache.sem <- struct{}{}
	cache.mu.Lock()
	cache.probe = &sourceProbe{cancel: func() {}}
	cache.mu.Unlock()
	if err := cache.ProbeSource(t.Context(), "https://youtube.com/watch?v=example"); !errors.Is(err, ErrProbeBusy) {
		t.Fatalf("concurrent probe with spare slot = %v, want ErrProbeBusy", err)
	}
	if len(cache.sem) != 1 {
		t.Fatalf("second probe changed semaphore occupancy: %d", len(cache.sem))
	}
}

func TestPlaybackPreemptsProbeAndGetsReleasedSlot(t *testing.T) {
	cache := &Cache{sem: make(chan struct{}, 1)}
	cache.sem <- struct{}{}
	probeCtx, cancelProbe := context.WithCancel(t.Context())
	defer cancelProbe()
	state := &sourceProbe{cancel: cancelProbe}
	cache.mu.Lock()
	cache.probe = state
	cache.mu.Unlock()

	acquired := make(chan error, 1)
	go func() { acquired <- cache.acquirePlaybackSlot(t.Context()) }()

	select {
	case <-probeCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("waiting playback did not cancel the background probe")
	}
	cache.releasePlaybackSlot()
	select {
	case err := <-acquired:
		if err != nil {
			t.Fatal(err)
		}
		cache.releasePlaybackSlot()
	case <-time.After(time.Second):
		t.Fatal("playback did not acquire the released slot")
	}
	cache.mu.Lock()
	preempted := state.preempted
	waiters := cache.slotWaiters
	cache.mu.Unlock()
	if !preempted || waiters != 0 {
		t.Fatalf("probe preempted=%t, slot waiters=%d", preempted, waiters)
	}
}

func TestProbeReportsExecutableFailure(t *testing.T) {
	cache := &Cache{
		yt:  &YtDlp{Bin: "missing-yt-dlp-probe-executable", Log: slog.Default()},
		sem: make(chan struct{}, 1),
	}
	err := cache.ProbeSource(t.Context(), "https://youtube.com/watch?v=example")
	if err == nil || errors.Is(err, ErrProbeBusy) {
		t.Fatalf("missing downloader probe error = %v", err)
	}
	if len(cache.sem) != 0 {
		t.Fatalf("failed probe did not release its slot: %d", len(cache.sem))
	}
}

func TestProbeReturnsWhenCallerIsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cache := &Cache{
		yt:  &YtDlp{Bin: "unused-yt-dlp"},
		sem: make(chan struct{}, 1),
	}
	err := cache.ProbeSource(ctx, "https://youtube.com/watch?v=example")
	if !errors.Is(err, context.Canceled) || len(cache.sem) != 0 {
		t.Fatalf("already-canceled probe = %v, slots=%d", err, len(cache.sem))
	}
}
