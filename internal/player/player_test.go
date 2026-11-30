package player

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"

	"github.com/blueshapes/gomusic/internal/audio"
)

type testCache struct {
	open     func(context.Context, audio.Track) (audio.FrameReader, error)
	prepared func(audio.Track) bool
	prepare  func(context.Context, audio.Track) (string, error)
}

func (c testCache) Prepared(track audio.Track) bool {
	if c.prepared != nil {
		return c.prepared(track)
	}
	return false
}

func (c testCache) Prepare(ctx context.Context, track audio.Track) (string, error) {
	if c.prepare != nil {
		return c.prepare(ctx, track)
	}
	return "", nil
}

func (c testCache) OpenTrack(ctx context.Context, track audio.Track) (audio.FrameReader, error) {
	return c.open(ctx, track)
}

type testVoice struct {
	conn  *testConn
	joins atomic.Int64
}

func (v *testVoice) Join(ctx context.Context, _ snowflake.ID, channel snowflake.ID) (voice.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	v.joins.Add(1)
	v.conn.setChannel(channel)
	return v.conn, nil
}

type testConn struct {
	voice.Conn
	mu       sync.Mutex
	channel  snowflake.ID
	provider voice.OpusFrameProvider
}

func (c *testConn) ChannelID() *snowflake.ID {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.channel == 0 {
		return nil
	}
	channel := c.channel
	return &channel
}

func (c *testConn) SetOpusFrameProvider(provider voice.OpusFrameProvider) {
	c.mu.Lock()
	c.provider = provider
	c.mu.Unlock()
}

func (c *testConn) setChannel(channel snowflake.ID) {
	c.mu.Lock()
	c.channel = channel
	c.mu.Unlock()
}

func (c *testConn) getProvider() voice.OpusFrameProvider {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.provider
}

type testReader struct {
	read   func() ([]byte, error)
	closed atomic.Bool
}

func (r *testReader) ReadPacket() ([]byte, error) {
	if r.closed.Load() {
		return nil, io.EOF
	}
	if r.read != nil {
		return r.read()
	}
	return []byte{0xf8, 0xff, 0xfe}, nil
}

func (r *testReader) Seek(time.Duration) error {
	if r.closed.Load() {
		return errors.New("reader closed")
	}
	return nil
}

func (*testReader) Position() time.Duration { return 0 }

func (r *testReader) Close() error {
	r.closed.Store(true)
	return nil
}

func newTestPlayer(cache PlaybackSource) (*Player, *testVoice, *testConn) {
	conn := &testConn{}
	voiceClient := &testVoice{conn: conn}
	return New(1, voiceClient, cache, slog.New(slog.NewTextHandler(io.Discard, nil))), voiceClient, conn
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("condition was not met before the deadline")
}

func waitForSource(t *testing.T, p *Player, trackID string) {
	t.Helper()
	waitFor(t, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.current != nil && p.current.ID == trackID && p.provider != nil
	})
}

func TestSkipStopsCurrentWhenQueueIsEmpty(t *testing.T) {
	reader := &testReader{}
	player, voiceClient, conn := newTestPlayer(testCache{open: func(context.Context, audio.Track) (audio.FrameReader, error) {
		return reader, nil
	}})
	if !player.Enqueue(4, audio.Track{ID: "first"}) {
		t.Fatal("Enqueue rejected the first track")
	}
	waitForSource(t, player, "first")

	if !player.Skip() {
		t.Fatal("Skip rejected the active track")
	}
	if player.Skip() {
		t.Fatal("Skip accepted a request with no active track")
	}
	frame, err := conn.getProvider().ProvideOpusFrame()
	if err != nil || len(frame) != 0 {
		t.Fatalf("provider returned frame %v, %v after skip, want silence", frame, err)
	}
	if got := voiceClient.joins.Load(); got != 1 {
		t.Fatalf("voice joins = %d, want 1", got)
	}
}

func TestSkipCancelsPreparationAndStartsNextTrack(t *testing.T) {
	firstStarted := make(chan struct{})
	secondOpened := make(chan struct{})
	cache := testCache{open: func(ctx context.Context, track audio.Track) (audio.FrameReader, error) {
		if track.ID == "first" {
			close(firstStarted)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		close(secondOpened)
		return &testReader{}, nil
	}}
	player, voiceClient, _ := newTestPlayer(cache)
	if !player.Enqueue(4, audio.Track{ID: "first"}, audio.Track{ID: "second"}) {
		t.Fatal("Enqueue rejected the tracks")
	}
	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("first track preparation did not start")
	}
	if !player.Skip() {
		t.Fatal("Skip rejected a track that was preparing")
	}
	select {
	case <-secondOpened:
	case <-time.After(2 * time.Second):
		t.Fatal("next track preparation did not start")
	}
	waitForSource(t, player, "second")
	if got := voiceClient.joins.Load(); got != 1 {
		t.Fatalf("voice joins = %d, want only the second track to join", got)
	}
}

func TestPreparationFailureAdvancesFIFO(t *testing.T) {
	cache := testCache{open: func(_ context.Context, track audio.Track) (audio.FrameReader, error) {
		if track.ID == "first" {
			return nil, errors.New("unavailable")
		}
		return &testReader{}, nil
	}}
	player, voiceClient, conn := newTestPlayer(cache)
	if !player.Enqueue(4, audio.Track{ID: "first"}, audio.Track{ID: "second"}) {
		t.Fatal("Enqueue rejected the tracks")
	}
	waitFor(t, func() bool {
		track, ok := player.Current()
		return ok && track.ID == "second" && conn.getProvider() != nil
	})
	if got := voiceClient.joins.Load(); got != 1 {
		t.Fatalf("voice joins = %d, want 1", got)
	}
}

func TestStopDuringPreparationPreventsVoiceJoin(t *testing.T) {
	started := make(chan struct{})
	cache := testCache{open: func(ctx context.Context, _ audio.Track) (audio.FrameReader, error) {
		close(started)
		<-ctx.Done()
		return &testReader{}, nil
	}}
	player, voiceClient, _ := newTestPlayer(cache)
	if !player.Enqueue(4, audio.Track{ID: "first"}) {
		t.Fatal("Enqueue rejected the track")
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("track preparation did not start")
	}
	player.Stop()
	waitFor(t, func() bool { return player.Destroyed() })
	time.Sleep(10 * time.Millisecond)
	if got := voiceClient.joins.Load(); got != 0 {
		t.Fatalf("voice joins = %d after Stop, want 0", got)
	}
}

func TestQueueLoopDoesNotRepeatLiveTrack(t *testing.T) {
	cache := testCache{open: func(context.Context, audio.Track) (audio.FrameReader, error) {
		return &testReader{read: func() ([]byte, error) { return nil, io.EOF }}, nil
	}}
	player, _, conn := newTestPlayer(cache)
	player.SetLoop(LoopQueue)
	if !player.Enqueue(4, audio.Track{ID: "live", Live: true}) {
		t.Fatal("Enqueue rejected the live track")
	}
	waitForSource(t, player, "live")
	if _, err := conn.getProvider().ProvideOpusFrame(); err != nil {
		t.Fatalf("provider returned error at EOF: %v", err)
	}
	waitFor(t, func() bool {
		_, ok := player.Current()
		return !ok
	})
	if len(player.Queue()) != 0 {
		t.Fatal("live track was added back to the queue")
	}
}

func TestSkipDoesNotLoopCurrentTrack(t *testing.T) {
	cache := testCache{open: func(context.Context, audio.Track) (audio.FrameReader, error) {
		return &testReader{}, nil
	}}
	player, voiceClient, _ := newTestPlayer(cache)
	player.SetLoop(LoopQueue)
	if !player.Enqueue(4, audio.Track{ID: "recording"}) {
		t.Fatal("Enqueue rejected the track")
	}
	waitForSource(t, player, "recording")
	if !player.Skip() {
		t.Fatal("Skip rejected the active track")
	}
	if len(player.Queue()) != 0 {
		t.Fatal("skipped track was added back to the queue")
	}
	if got := voiceClient.joins.Load(); got != 1 {
		t.Fatalf("voice joins = %d, want 1", got)
	}
}

func TestDrainedPreparationFailureReleasesChannelReservation(t *testing.T) {
	player, _, _ := newTestPlayer(testCache{open: func(context.Context, audio.Track) (audio.FrameReader, error) {
		return nil, errors.New("unavailable")
	}})
	if !player.Enqueue(4, audio.Track{ID: "bad"}) {
		t.Fatal("Enqueue rejected the track")
	}
	waitFor(t, func() bool {
		_, current := player.Current()
		return !current && player.ChannelID() == 0
	})
}

func TestPositionDoesNotWaitForLiveRead(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	source := &trackSource{
		reader: &testReader{read: func() ([]byte, error) {
			close(started)
			<-release
			return []byte{0xf8, 0xff, 0xfe}, nil
		}},
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	go source.read()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("reader did not block")
	}
	done := make(chan struct{})
	go func() {
		_ = source.Position()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("Position blocked behind ReadPacket")
	}
	close(release)
}

func TestPrefetchStartsAfterPlaybackAndRollsForward(t *testing.T) {
	firstOpenStarted := make(chan struct{})
	allowFirstOpen := make(chan struct{})
	prefetches := make(chan string, 4)
	cache := testCache{
		open: func(_ context.Context, track audio.Track) (audio.FrameReader, error) {
			if track.ID == "first" {
				close(firstOpenStarted)
				<-allowFirstOpen
			}
			if track.ID == "first" || track.ID == "second" {
				return &testReader{read: func() ([]byte, error) { return nil, io.EOF }}, nil
			}
			return &testReader{}, nil
		},
		prepare: func(_ context.Context, track audio.Track) (string, error) {
			prefetches <- track.ID
			return "cached", nil
		},
	}
	player, _, conn := newTestPlayer(cache)
	if !player.Enqueue(4, audio.Track{ID: "first"}) {
		t.Fatal("Enqueue rejected the first track")
	}
	select {
	case <-firstOpenStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("first track preparation did not start")
	}
	select {
	case id := <-prefetches:
		t.Fatalf("prefetched %q before the first track was installed", id)
	default:
	}
	close(allowFirstOpen)
	waitForSource(t, player, "first")
	if !player.Enqueue(4, audio.Track{ID: "second"}, audio.Track{ID: "third"}) {
		t.Fatal("Enqueue rejected the lookahead tracks")
	}
	select {
	case id := <-prefetches:
		if id != "second" {
			t.Fatalf("first prefetch = %q, want second", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("next queued track was not prefetched")
	}
	waitFor(t, func() bool {
		player.mu.Lock()
		defer player.mu.Unlock()
		return player.prefetch != nil && player.prefetch.done
	})
	select {
	case id := <-prefetches:
		t.Fatalf("prefetched %q while second was still queued", id)
	default:
	}

	if _, err := conn.getProvider().ProvideOpusFrame(); err != nil {
		t.Fatalf("reading first track: %v", err)
	}
	waitForSource(t, player, "second")
	select {
	case id := <-prefetches:
		if id != "third" {
			t.Fatalf("rolling prefetch = %q, want third", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("lookahead did not advance after the track transition")
	}
	if _, err := conn.getProvider().ProvideOpusFrame(); err != nil {
		t.Fatalf("reading second track: %v", err)
	}
	waitForSource(t, player, "third")
	player.Stop()
}

func TestPrefetchCancelsWhenQueueIsCleared(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	cache := testCache{
		open: func(context.Context, audio.Track) (audio.FrameReader, error) { return &testReader{}, nil },
		prepare: func(ctx context.Context, _ audio.Track) (string, error) {
			close(started)
			<-ctx.Done()
			close(canceled)
			return "", ctx.Err()
		},
	}
	player, _, _ := newTestPlayer(cache)
	if !player.Enqueue(4, audio.Track{ID: "current"}, audio.Track{ID: "queued"}) {
		t.Fatal("Enqueue rejected the tracks")
	}
	waitForSource(t, player, "current")
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("lookahead preparation did not start")
	}
	player.Clear()
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("clearing the queue did not cancel stale preparation")
	}
	player.Stop()
}

func TestPrefetchRetriesCandidateRequeuedDuringCancellation(t *testing.T) {
	started := make(chan int, 2)
	releaseFirst := make(chan struct{})
	var calls atomic.Int32
	cache := testCache{
		open: func(context.Context, audio.Track) (audio.FrameReader, error) { return &testReader{}, nil },
		prepare: func(_ context.Context, _ audio.Track) (string, error) {
			call := int(calls.Add(1))
			started <- call
			if call == 1 {
				<-releaseFirst
			}
			return "cached", nil
		},
	}
	player, _, _ := newTestPlayer(cache)
	if !player.Enqueue(4, audio.Track{ID: "current"}, audio.Track{ID: "candidate"}) {
		t.Fatal("Enqueue rejected the tracks")
	}
	waitForSource(t, player, "current")
	select {
	case call := <-started:
		if call != 1 {
			t.Fatalf("first prefetch call = %d, want 1", call)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("initial lookahead preparation did not start")
	}
	player.Clear()
	if !player.Enqueue(4, audio.Track{ID: "candidate"}) {
		t.Fatal("Enqueue rejected the requeued candidate")
	}
	select {
	case call := <-started:
		t.Fatalf("prefetch call %d started while stale work was still running", call)
	case <-time.After(30 * time.Millisecond):
	}
	close(releaseFirst)
	select {
	case call := <-started:
		if call != 2 {
			t.Fatalf("requeued prefetch call = %d, want 2", call)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("requeued candidate was suppressed after stale work canceled")
	}
	waitFor(t, func() bool {
		player.mu.Lock()
		defer player.mu.Unlock()
		return player.prefetch != nil && player.prefetch.done
	})
	player.Stop()
}

func TestPrefetchSkipsLiveCurrentAndNextTracks(t *testing.T) {
	prefetches := make(chan string, 2)
	cache := testCache{
		open: func(context.Context, audio.Track) (audio.FrameReader, error) { return &testReader{}, nil },
		prepare: func(_ context.Context, track audio.Track) (string, error) {
			prefetches <- track.ID
			return "cached", nil
		},
	}
	player, _, _ := newTestPlayer(cache)
	if !player.Enqueue(4, audio.Track{ID: "live-current", Live: true}, audio.Track{ID: "recording"}) {
		t.Fatal("Enqueue rejected the tracks")
	}
	waitForSource(t, player, "live-current")
	select {
	case id := <-prefetches:
		t.Fatalf("prefetched %q while a live track was current", id)
	case <-time.After(30 * time.Millisecond):
	}
	if !player.Skip() {
		t.Fatal("Skip rejected the live track")
	}
	waitForSource(t, player, "recording")
	if !player.Enqueue(4, audio.Track{ID: "live-next", Live: true}) {
		t.Fatal("Enqueue rejected the live next track")
	}
	select {
	case id := <-prefetches:
		t.Fatalf("prefetched %q while a live track was next", id)
	case <-time.After(30 * time.Millisecond):
	}
	player.Stop()
}
