package audio

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Cache turns recorded tracks into playable Ogg files and opens live streams.
//
// The normal path copies the source bitstream into ogg ("-c:a copy"): YouTube's
// bestaudio is already 48kHz stereo opus in 20ms frames, so no audio processing
// happens at all. Sources that are not Discord-ready are re-encoded instead.
type Cache struct {
	dir      string
	ffmpeg   string
	maxBytes int64
	yt       *YtDlp
	log      *slog.Logger

	sem         chan struct{}
	mu          sync.Mutex
	inflight    map[string]*prepareJob
	probe       *sourceProbe
	slotWaiters int
}

type sourceProbe struct {
	cancel    context.CancelFunc
	preempted bool
}

type prepareJob struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	path    string
	err     error
}

func NewCache(dir, ffmpeg string, maxMB, concurrency int, yt *YtDlp, log *slog.Logger) (*Cache, error) {
	if ffmpeg == "" {
		return nil, errors.New("audio.ffmpeg is empty")
	}
	if yt == nil || yt.Bin == "" {
		return nil, errors.New("yt_dlp.bin is empty")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create cache dir: %w", err)
	}
	// fail at startup instead of at the first download (e.g. a root-owned volume
	// with a non-root container user)
	f, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return nil, fmt.Errorf("cache dir %s is not writable: %w", dir, err)
	}
	probe := f.Name()
	f.Close()
	os.Remove(probe)
	if concurrency < 1 {
		concurrency = 1
	}
	return &Cache{
		dir:      dir,
		ffmpeg:   ffmpeg,
		maxBytes: int64(maxMB) << 20,
		yt:       yt,
		log:      log,
		sem:      make(chan struct{}, concurrency),
		inflight: make(map[string]*prepareJob),
	}, nil
}

var youtubeID = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)

func (c *Cache) path(t Track) string {
	source := strings.ToLower(t.Source)
	// Reuse the existing YouTube cache. Other sources can share the same IDs.
	if (source == "" || source == "youtube") && youtubeID.MatchString(t.ID) {
		return filepath.Join(c.dir, t.ID+".ogg")
	}
	key := sha256.Sum256([]byte(source + "\x00" + t.ID))
	return filepath.Join(c.dir, fmt.Sprintf("%x.ogg", key))
}

// Prepared reports whether the track is already cached.
func (c *Cache) Prepared(t Track) bool {
	if t.Live || t.ID == "" {
		return false
	}
	_, err := os.Stat(c.path(t))
	return err == nil
}

// OpenTrack opens an on-demand stream or a prepared recording.
func (c *Cache) OpenTrack(ctx context.Context, t Track) (FrameReader, error) {
	if t.Live {
		return c.openLive(ctx, t)
	}
	path, err := c.Prepare(ctx, t)
	if err != nil {
		return nil, err
	}
	return Open(path)
}

// Prepare returns the path of a Discord-ready ogg for t, downloading and
// remuxing it if needed. Concurrent callers for the same track share one job.
func (c *Cache) Prepare(ctx context.Context, t Track) (string, error) {
	if t.Live {
		return "", errors.New("live streams are not cached")
	}
	if t.ID == "" {
		return "", errors.New("track has no id")
	}
	path := c.path(t)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		c.mu.Lock()
		if info, err := os.Stat(path); err == nil {
			// Touch so eviction stays LRU-ish.
			now := time.Now()
			_ = os.Chtimes(path, now, now)
			c.mu.Unlock()
			c.log.Info("cache hit", "id", t.ID, "file", filepath.Base(path), "size_mb", fmt.Sprintf("%.1f", float64(info.Size())/(1<<20)))
			return path, nil
		}
		job := c.inflight[path]
		if job != nil && job.waiters == 0 {
			// Let a canceled job clean up its .part file before retrying.
			c.mu.Unlock()
			select {
			case <-job.done:
				continue
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		if job == nil {
			jobCtx, cancel := context.WithCancel(context.Background())
			job = &prepareJob{done: make(chan struct{}), cancel: cancel}
			c.inflight[path] = job
			go c.runPrepare(jobCtx, job, t, path)
		}
		job.waiters++
		c.mu.Unlock()

		defer func() {
			c.mu.Lock()
			job.waiters--
			if job.waiters == 0 {
				job.cancel()
			}
			c.mu.Unlock()
		}()
		select {
		case <-job.done:
			return job.path, job.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

func (c *Cache) runPrepare(ctx context.Context, job *prepareJob, t Track, path string) {
	defer job.cancel()
	job.path, job.err = c.prepare(ctx, t, path)
	c.mu.Lock()
	delete(c.inflight, path)
	close(job.done)
	c.mu.Unlock()
}

func (c *Cache) prepare(ctx context.Context, t Track, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	if err := c.acquirePlaybackSlot(ctx); err != nil {
		return "", err
	}
	defer c.releasePlaybackSlot()

	c.log.Info("downloading track", "id", t.ID, "title", t.Title, "duration", t.Duration.Round(time.Second))

	part := path + ".part"
	defer os.Remove(part)

	start := time.Now()
	err := c.transcode(ctx, t.URL, part, false)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	switch {
	case err == nil:
		if err := verifyDiscordReady(part); err == nil {
			return c.commit(part, path, "passthrough", start)
		} else {
			c.log.Warn("source is not Discord-ready, re-encoding", "id", t.ID, "reason", err)
		}
	default:
		c.log.Warn("passthrough failed, re-encoding", "id", t.ID, "err", err)
	}

	if err := c.transcode(ctx, t.URL, part, true); err != nil {
		return "", err
	}
	if err := verifyDiscordReady(part); err != nil {
		return "", fmt.Errorf("re-encoded file is not playable: %w", err)
	}
	return c.commit(part, path, "re-encoded", start)
}

// acquirePlaybackSlot gives playback priority over the background source
// probe. A queued probe cannot reclaim a released slot ahead of waiting audio.
func (c *Cache) acquirePlaybackSlot(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	if c.slotWaiters == 0 {
		select {
		case c.sem <- struct{}{}:
			c.mu.Unlock()
			return nil
		default:
		}
	}
	c.slotWaiters++
	if c.probe != nil {
		c.probe.preempted = true
		c.probe.cancel()
	}
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		c.slotWaiters--
		c.mu.Unlock()
	}()
	select {
	case c.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Cache) releasePlaybackSlot() {
	c.mu.Lock()
	<-c.sem
	c.mu.Unlock()
}

func (c *Cache) commit(part, path, mode string, start time.Time) (string, error) {
	if err := os.Rename(part, path); err != nil {
		return "", fmt.Errorf("commit cache file: %w", err)
	}
	c.log.Info("cached track", "file", filepath.Base(path), "mode", mode, "took", time.Since(start))
	c.evict()
	return path, nil
}

// transcode runs "yt-dlp | ffmpeg" into out. reencode=false only remuxes the
// source bitstream into ogg.
func (c *Cache) transcode(ctx context.Context, url, out string, reencode bool) error {
	pipelineCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	yt, ff := c.pipeline(pipelineCtx, url, out, reencode, false)
	var ytErr, ffErr diagnosticTail
	yt.Stderr, ff.Stderr = &ytErr, &ffErr

	if err := startPipeline(yt, ff); err != nil {
		return err
	}
	ffWait := ff.Wait()
	if ffWait != nil {
		// FFmpeg can stop on invalid input while the downloader is still
		// blocked on its own network input.
		cancel()
	}
	ytWait := yt.Wait()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errors.New("yt-dlp timed out")
	}
	if ffWait != nil && tail(ffErr.String()) != "" {
		return fmt.Errorf("ffmpeg: %w: %s", ffWait, tail(ffErr.String()))
	}
	if ytWait != nil {
		return fmt.Errorf("yt-dlp: %w: %s", ytWait, tail(ytErr.String()))
	}
	if ffWait != nil {
		return fmt.Errorf("ffmpeg: %w: %s", ffWait, tail(ffErr.String()))
	}
	return nil
}

func (c *Cache) ytDownloadArgs(live bool) []string {
	args := []string{
		"-f", "bestaudio[ext=webm]/bestaudio/best",
		"--no-playlist", "--playlist-items", "1", "--no-progress", "-o", "-",
	}
	if live {
		args = append(args, "--socket-timeout", "10")
	} else {
		args = append(args, "--match-filter", "!is_live")
	}
	return args
}

func (c *Cache) pipeline(ctx context.Context, url, out string, reencode, live bool) (*exec.Cmd, *exec.Cmd) {
	ytArgs := append(c.ytDownloadArgs(live), "--", url)
	yt := exec.CommandContext(ctx, c.yt.Bin, c.yt.args(ytArgs...)...)
	isolateDownloader(yt)

	ffArgs := []string{"-hide_banner", "-loglevel", "error", "-y", "-i", "pipe:0", "-vn", "-map", "0:a:0"}
	if reencode {
		ffArgs = append(ffArgs, "-c:a", "libopus", "-b:a", "96k", "-ar", "48000", "-ac", "2", "-frame_duration", "20", "-application", "audio")
	} else {
		ffArgs = append(ffArgs, "-c:a", "copy")
	}
	if live {
		ffArgs = append(ffArgs, "-page_duration", "200000", "-flush_packets", "1")
	}
	ff := exec.CommandContext(ctx, c.ffmpeg, append(ffArgs, "-f", "ogg", out)...)
	yt.WaitDelay, ff.WaitDelay = 2*time.Second, 2*time.Second
	return yt, ff
}

func startPipeline(yt, ff *exec.Cmd) error {
	in, out, err := os.Pipe()
	if err != nil {
		return err
	}
	defer in.Close()
	defer out.Close()
	yt.Stdout, ff.Stdin = out, in

	if err := yt.Start(); err != nil {
		return fmt.Errorf("start yt-dlp: %w", err)
	}
	if err := ff.Start(); err != nil {
		_ = yt.Cancel()
		_ = yt.Wait()
		return fmt.Errorf("start ffmpeg: %w", err)
	}
	return nil
}

// evict deletes the least recently used files until the cache fits its budget.
func (c *Cache) evict() {
	if c.maxBytes <= 0 {
		return
	}
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		c.log.Warn("cache eviction skipped", "err", err)
		return
	}

	type file struct {
		path string
		size int64
		mod  time.Time
	}
	var files []file
	var total int64
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".ogg" {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, file{filepath.Join(c.dir, e.Name()), info.Size(), info.ModTime()})
		total += info.Size()
	}
	if total <= c.maxBytes {
		return
	}

	slices.SortFunc(files, func(a, b file) int { return a.mod.Compare(b.mod) })
	for _, f := range files {
		if total <= c.maxBytes {
			break
		}
		if err := os.Remove(f.path); err != nil {
			c.log.Warn("cache eviction failed", "file", f.path, "err", err)
			continue
		}
		total -= f.size
		c.log.Info("evicted cache file", "file", filepath.Base(f.path))
	}
}

func tail(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}

// diagnosticTail limits stderr retained for a downloader or encoder that may
// run for hours. It is read after the associated command has exited.
type diagnosticTail struct {
	data []byte
}

func (d *diagnosticTail) Write(p []byte) (int, error) {
	const limit = 4096
	size := len(p)
	if size >= limit {
		d.data = append(d.data[:0], p[size-limit:]...)
		return size, nil
	}
	if drop := len(d.data) + size - limit; drop > 0 {
		copy(d.data, d.data[drop:])
		d.data = d.data[:len(d.data)-drop]
	}
	d.data = append(d.data, p...)
	return size, nil
}

func (d *diagnosticTail) String() string { return string(d.data) }

// Discard drains r to keep a pipe alive; used by tooling.
func Discard(r io.Reader) { _, _ = io.Copy(io.Discard, r) }
