package player

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"

	"github.com/blueshapes/gomusic/internal/audio"
)

// LoopType mirrors the Kotlin bot: repeat nothing, or repeat the whole queue.
type LoopType int

const (
	LoopOff LoopType = iota
	LoopQueue
)

const defaultVolume = 100

// Voice is the part of the bot the player needs: get me a live conn.
type Voice interface {
	Join(ctx context.Context, guildID, channelID snowflake.ID) (voice.Conn, error)
}

// PlaybackSource is the part of the cache the player needs.
type PlaybackSource interface {
	Prepared(track audio.Track) bool
	Prepare(ctx context.Context, track audio.Track) (string, error)
	OpenTrack(ctx context.Context, track audio.Track) (audio.FrameReader, error)
}

// Player owns one guild's queue and voice playback.
type Player struct {
	guildID snowflake.ID
	voice   Voice
	cache   PlaybackSource
	log     *slog.Logger

	mu          sync.Mutex
	installMu   sync.Mutex
	queue       []audio.Track
	current     *audio.Track
	channelID   snowflake.ID
	loop        LoopType
	paused      bool
	destroyed   bool
	generation  uint64
	trackCancel context.CancelFunc
	provider    *trackSource
	prefetch    *queuePrefetch
	feed        *provider
	feedConn    voice.Conn
	volume      int
	lifetime    context.Context
	cancelLife  context.CancelFunc
}

func New(guildID snowflake.ID, v Voice, cache PlaybackSource, log *slog.Logger) *Player {
	lifetime, cancel := context.WithCancel(context.Background())
	return &Player{guildID: guildID, voice: v, cache: cache, log: log, volume: defaultVolume, lifetime: lifetime, cancelLife: cancel}
}

// playback is the one reserved queue item allowed to prepare for a player.
type playback struct {
	generation uint64
	track      audio.Track
	channelID  snowflake.ID
	ctx        context.Context
}

// queuePrefetch is the single background cache preparation allowed per player.
// A canceled job remains here until it exits so queue churn cannot start
// overlapping preparations for this player.
type queuePrefetch struct {
	track    audio.Track
	ctx      context.Context
	cancel   context.CancelFunc
	done     bool
	canceled bool
}

// Enqueue adds tracks and starts playback if nothing is playing. The first
// track is prepared in the background so commands can answer immediately.
func (p *Player) Enqueue(channelID snowflake.ID, tracks ...audio.Track) bool {
	if channelID == 0 || len(tracks) == 0 {
		return false
	}

	p.mu.Lock()
	if p.destroyed || (p.channelID != 0 && p.channelID != channelID) {
		p.mu.Unlock()
		return false
	}
	if p.channelID == 0 {
		p.channelID = channelID
	}
	p.queue = append(p.queue, tracks...)
	next := p.reserveLocked()
	prefetch := p.reconcilePrefetchLocked()
	p.mu.Unlock()

	p.startPrefetch(prefetch)
	if next != nil {
		go p.play(next)
	}
	return true
}

// reconcilePrefetchLocked keeps one lookahead for an installed recorded track.
// It returns new work for the caller to start after releasing mu. If the old
// target is still preparing after becoming current, keep it alive so
// OpenTrack can join it.
func (p *Player) reconcilePrefetchLocked() *queuePrefetch {
	job := p.prefetch
	if p.destroyed {
		if job != nil && !job.done {
			job.cancel()
		}
		return nil
	}

	var target *audio.Track
	if p.current != nil && p.provider == nil {
		// This is the cold first track, or a promoted track being opened. Never
		// prefetch ahead of it; preserve only work already targeting it.
		if job != nil && !p.current.Live && sameTrack(job.track, *p.current) && !job.done {
			return nil
		}
	} else if p.current != nil && p.provider != nil && !p.current.Live && len(p.queue) > 0 && !p.queue[0].Live {
		candidate := p.queue[0]
		target = &candidate
	}

	if job != nil {
		if !job.done {
			if target != nil && sameTrack(job.track, *target) && job.ctx.Err() == nil {
				return nil
			}
			job.cancel()
			// Hold the slot until this worker has actually returned.
			return nil
		}
		if target != nil && sameTrack(job.track, *target) {
			if !job.canceled {
				// It completed (successfully or not) for the same queue head. Do
				// not spin on failures; playback itself remains free to retry.
				return nil
			}
		}
		p.prefetch = nil
	}
	if target == nil || target.ID == "" {
		return nil
	}

	ctx, cancel := context.WithCancel(p.lifetime)
	job = &queuePrefetch{track: *target, ctx: ctx, cancel: cancel}
	p.prefetch = job
	return job
}

func (p *Player) startPrefetch(job *queuePrefetch) {
	if job != nil {
		go p.runPrefetch(job)
	}
}

func sameTrack(a, b audio.Track) bool {
	return a.ID == b.ID && a.Live == b.Live && strings.EqualFold(a.Source, b.Source)
}

func (p *Player) runPrefetch(job *queuePrefetch) {
	if job.ctx.Err() == nil && !p.cache.Prepared(job.track) {
		if _, err := p.cache.Prepare(job.ctx, job.track); err != nil && job.ctx.Err() == nil {
			p.log.Debug("prefetch failed", "id", job.track.ID, "err", err)
		}
	}
	p.mu.Lock()
	job.canceled = job.ctx.Err() != nil
	job.cancel()
	job.done = true
	var next *queuePrefetch
	if p.prefetch == job {
		next = p.reconcilePrefetchLocked()
	}
	p.mu.Unlock()
	p.startPrefetch(next)
}

// reserveLocked removes exactly one next item and marks it current before any
// work leaves the state lock. That keeps concurrent enqueue, skip and EOF
// events from starting the same queue item twice.
func (p *Player) reserveLocked() *playback {
	if p.destroyed || p.current != nil || len(p.queue) == 0 {
		return nil
	}

	track := p.queue[0]
	p.queue[0] = audio.Track{}
	p.queue = p.queue[1:]
	p.current = &track
	p.paused = false
	p.generation++
	ctx, cancel := context.WithCancel(context.Background())
	p.trackCancel = cancel
	return &playback{
		generation: p.generation,
		track:      track,
		channelID:  p.channelID,
		ctx:        ctx,
	}
}

func (p *Player) play(next *playback) {
	if next.ctx.Err() != nil {
		return
	}
	conn, err := p.voice.Join(next.ctx, p.guildID, next.channelID)
	if err != nil {
		p.failed(next, "join voice channel", err)
		return
	}
	if !inVoiceChannel(conn, next.channelID) {
		p.failed(next, "join voice channel", errors.New("voice connection is not in the requested channel"))
		return
	}
	if next.ctx.Err() != nil || !p.isCurrent(next.generation) {
		return
	}

	reader, err := p.cache.OpenTrack(next.ctx, next.track)
	if err != nil {
		p.failed(next, "prepare track", err)
		return
	}
	if next.ctx.Err() != nil || !p.isCurrent(next.generation) {
		closeReader(reader)
		return
	}
	if !inVoiceChannel(conn, next.channelID) {
		closeReader(reader)
		p.failed(next, "prepare track", errors.New("voice connection moved during preparation"))
		return
	}

	var source *trackSource
	source = &trackSource{
		reader: reader,
		log:    p.log,
		ended: func(natural bool) {
			p.onTrackEnd(next.generation, next.track, source, natural)
		},
	}

	p.installMu.Lock()
	defer p.installMu.Unlock()

	p.mu.Lock()
	if !p.isCurrentLocked(next.generation) {
		p.mu.Unlock()
		source.close()
		return
	}
	feed := p.feed
	registerFeed := feed == nil || !sameConnection(p.feedConn, conn)
	if registerFeed {
		feed = &provider{}
		p.feed = feed
		p.feedConn = conn
	}
	p.mu.Unlock()

	if registerFeed {
		conn.SetOpusFrameProvider(feed)
	}

	p.mu.Lock()
	if !p.isCurrentLocked(next.generation) {
		p.mu.Unlock()
		source.close()
		return
	}
	oldSource := p.provider
	p.provider = source
	source.SetVolume(p.volume)
	source.SetPaused(p.paused)
	feed.set(source)
	prefetch := p.reconcilePrefetchLocked()
	p.mu.Unlock()
	p.startPrefetch(prefetch)

	if oldSource != nil && oldSource != source {
		oldSource.close()
	}
	p.log.Info("now playing", "id", next.track.ID, "title", next.track.Title, "duration", next.track.Duration)
}

func inVoiceChannel(conn voice.Conn, expected snowflake.ID) bool {
	if conn == nil {
		return false
	}
	channel := conn.ChannelID()
	return channel != nil && *channel == expected
}

func sameConnection(a, b voice.Conn) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	av, bv := reflect.ValueOf(a), reflect.ValueOf(b)
	if av.Type() != bv.Type() {
		return false
	}
	if av.Type().Comparable() {
		return av.Interface() == bv.Interface()
	}
	if av.Kind() == reflect.Pointer {
		return av.Pointer() == bv.Pointer()
	}
	return false
}

func closeReader(reader audio.FrameReader) {
	if reader != nil {
		_ = reader.Close()
	}
}

func (p *Player) isCurrent(generation uint64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.isCurrentLocked(generation)
}

func (p *Player) isCurrentLocked(generation uint64) bool {
	return !p.destroyed && p.generation == generation && p.current != nil
}

func (p *Player) failed(next *playback, operation string, err error) {
	if next.ctx.Err() != nil {
		return
	}
	p.mu.Lock()
	if !p.isCurrentLocked(next.generation) {
		p.mu.Unlock()
		return
	}
	p.log.Error("playback failed", "operation", operation, "id", next.track.ID, "err", err)
	p.finishLocked(next.generation)
	following := p.reserveLocked()
	prefetch := p.reconcilePrefetchLocked()
	channelID := p.channelID
	generation := p.generation
	p.mu.Unlock()

	p.startPrefetch(prefetch)
	if following != nil {
		go p.play(following)
	} else {
		p.releaseUnusedChannel(channelID, generation)
	}
}

func (p *Player) releaseUnusedChannel(channelID snowflake.ID, generation uint64) {
	currentChannel := snowflake.ID(0)
	if voice, ok := p.voice.(interface {
		CurrentChannel(guildID snowflake.ID) *snowflake.ID
	}); ok {
		if current := voice.CurrentChannel(p.guildID); current != nil {
			currentChannel = *current
		}
	}
	if currentChannel == channelID {
		return
	}
	p.mu.Lock()
	if !p.destroyed && p.generation == generation && p.current == nil && len(p.queue) == 0 && p.channelID == channelID {
		p.channelID = 0
	}
	p.mu.Unlock()
}

func (p *Player) onTrackEnd(generation uint64, finished audio.Track, source *trackSource, natural bool) {
	p.mu.Lock()
	if !p.isCurrentLocked(generation) || p.provider != source {
		p.mu.Unlock()
		return
	}
	if natural && p.loop == LoopQueue && !finished.Live {
		p.queue = append(p.queue, finished)
	}
	p.finishLocked(generation)
	following := p.reserveLocked()
	prefetch := p.reconcilePrefetchLocked()
	feed := p.feed
	p.mu.Unlock()
	p.startPrefetch(prefetch)

	if feed != nil {
		feed.clear(source)
	}
	source.close()
	if following != nil {
		go p.play(following)
	}
}

func (p *Player) finishLocked(generation uint64) {
	if p.generation != generation {
		return
	}
	if p.trackCancel != nil {
		p.trackCancel()
		p.trackCancel = nil
	}
	p.current = nil
	p.provider = nil
	p.paused = false
	p.generation++
}

// Skip immediately detaches the current audio and starts the next queued track
// asynchronously. It returns false when there is no active or preparing track.
func (p *Player) Skip() bool {
	p.mu.Lock()
	if p.destroyed || p.current == nil {
		p.mu.Unlock()
		return false
	}
	generation := p.generation
	source := p.provider
	feed := p.feed
	p.finishLocked(generation)
	following := p.reserveLocked()
	prefetch := p.reconcilePrefetchLocked()
	p.mu.Unlock()
	p.startPrefetch(prefetch)

	if source != nil {
		if feed != nil {
			feed.clear(source)
		}
		source.close()
	}
	if following != nil {
		go p.play(following)
	}
	return true
}

// Stop tears down the player's state. Bot.Leave owns closing the voice Conn.
func (p *Player) Stop() {
	p.mu.Lock()
	if p.destroyed {
		p.mu.Unlock()
		return
	}
	p.destroyed = true
	p.cancelLife()
	p.reconcilePrefetchLocked()
	p.generation++
	p.queue = nil
	p.current = nil
	p.paused = false
	if p.trackCancel != nil {
		p.trackCancel()
		p.trackCancel = nil
	}
	source := p.provider
	feed := p.feed
	p.provider = nil
	p.feed = nil
	p.feedConn = nil
	p.mu.Unlock()

	if feed != nil {
		feed.clear(source)
	}
	if source != nil {
		source.close()
	}
}

func (p *Player) Destroyed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.destroyed
}

func (p *Player) ChannelID() snowflake.ID {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.channelID
}

func (p *Player) Current() (audio.Track, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.current == nil {
		return audio.Track{}, false
	}
	return *p.current, true
}

// Next is the track that will play after the current one.
func (p *Player) Next() (audio.Track, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.queue) == 0 {
		return audio.Track{}, false
	}
	return p.queue[0], true
}

// Queue returns a copy of the upcoming tracks.
func (p *Player) Queue() []audio.Track {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]audio.Track(nil), p.queue...)
}

// Shuffle randomises the upcoming queue.
func (p *Player) Shuffle() {
	p.mu.Lock()
	rand.Shuffle(len(p.queue), func(i, j int) {
		p.queue[i], p.queue[j] = p.queue[j], p.queue[i]
	})
	prefetch := p.reconcilePrefetchLocked()
	p.mu.Unlock()
	p.startPrefetch(prefetch)
}

// Clear drops the upcoming queue; the current track keeps playing.
func (p *Player) Clear() {
	p.mu.Lock()
	p.queue = nil
	prefetch := p.reconcilePrefetchLocked()
	p.mu.Unlock()
	p.startPrefetch(prefetch)
}

// Position is how far into the current track playback is.
func (p *Player) Position() time.Duration {
	p.mu.Lock()
	source := p.provider
	p.mu.Unlock()
	if source == nil {
		return 0
	}
	return source.Position()
}

// Seek jumps to d inside the current track.
func (p *Player) Seek(d time.Duration) error {
	p.mu.Lock()
	source := p.provider
	p.mu.Unlock()
	if source == nil {
		return errors.New("nothing is playing")
	}
	return source.Seek(d)
}

// setVolume applies the guild setting to the current and subsequent tracks.
func (p *Player) setVolume(percent int) {
	p.mu.Lock()
	p.volume = percent
	source := p.provider
	if source != nil {
		source.SetVolume(percent)
	}
	p.mu.Unlock()
}

func (p *Player) Volume() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.volume
}

// TogglePause flips pause and reports the new paused state.
func (p *Player) TogglePause() bool {
	p.mu.Lock()
	if p.current == nil {
		p.mu.Unlock()
		return false
	}
	p.paused = !p.paused
	paused := p.paused
	source := p.provider
	if source != nil {
		source.SetPaused(paused)
	}
	p.mu.Unlock()
	return paused
}

func (p *Player) Paused() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.current != nil && p.paused
}

func (p *Player) SetLoop(l LoopType) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.loop = l
}

func (p *Player) Loop() LoopType {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.loop
}

// provider is installed once on the voice Conn. It follows the current track
// source atomically so track changes do not race DisGo's audio sender restart.
type provider struct {
	source atomic.Pointer[trackSource]
}

func (pr *provider) ProvideOpusFrame() ([]byte, error) {
	source := pr.source.Load()
	if source == nil {
		return nil, nil
	}
	return source.read()
}

func (pr *provider) set(source *trackSource) { pr.source.Store(source) }

func (pr *provider) clear(source *trackSource) {
	if source == nil {
		pr.source.Store(nil)
		return
	}
	pr.source.CompareAndSwap(source, nil)
}

func (pr *provider) clearAndClose() {
	if source := pr.source.Swap(nil); source != nil {
		source.close()
	}
}

func (pr *provider) Close() { pr.clearAndClose() }

type trackSource struct {
	reader audio.FrameReader
	log    *slog.Logger
	ended  func(natural bool)

	volume   atomic.Int64
	paused   atomic.Bool
	closed   atomic.Bool
	position atomic.Int64
	once     sync.Once
	readMu   sync.Mutex
	gainer   *audio.Gainer
}

func (s *trackSource) read() ([]byte, error) {
	if s.paused.Load() || s.closed.Load() {
		return nil, nil
	}
	s.readMu.Lock()
	defer s.readMu.Unlock()
	if s.paused.Load() || s.closed.Load() {
		return nil, nil
	}
	frame, err := s.reader.ReadPacket()
	if err != nil {
		if s.closed.Load() {
			return nil, nil
		}
		natural := errors.Is(err, io.EOF)
		if !natural {
			s.log.Warn("read opus packet", "err", err)
		}
		s.once.Do(func() { go s.ended(natural) })
		return nil, nil
	}
	if s.closed.Load() {
		return nil, nil
	}
	s.position.Add(int64(audio.PacketDuration(frame)))

	if volume := s.volume.Load(); volume != 100 {
		out, err := s.gainLocked(frame, float64(volume)/100)
		if err != nil {
			s.log.Warn("volume processing failed, playing dry", "err", err)
			return frame, nil
		}
		return out, nil
	}
	return frame, nil
}

func (s *trackSource) gainLocked(frame []byte, gain float64) ([]byte, error) {
	if s.gainer == nil {
		g, err := audio.NewGainer()
		if err != nil {
			return nil, err
		}
		s.gainer = g
	}
	return s.gainer.Apply(frame, gain)
}

func (s *trackSource) SetVolume(percent int) { s.volume.Store(int64(percent)) }
func (s *trackSource) SetPaused(paused bool) { s.paused.Store(paused) }

func (s *trackSource) Seek(d time.Duration) error {
	s.readMu.Lock()
	defer s.readMu.Unlock()
	if s.closed.Load() {
		return errors.New("provider closed")
	}
	if err := s.reader.Seek(d); err != nil {
		return err
	}
	s.position.Store(int64(s.reader.Position()))
	return nil
}

func (s *trackSource) Position() time.Duration {
	return time.Duration(s.position.Load())
}

func (s *trackSource) close() {
	if !s.closed.CompareAndSwap(false, true) {
		return
	}
	go closeReader(s.reader)
}
