package audio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/kazzmir/opus-go/ogg"
)

const liveSlotWait = 30 * time.Second

// openLive pipes the input through FFmpeg and reads Ogg packets as they arrive.
// A live source is never written into the recording cache.
func (c *Cache) openLive(ctx context.Context, track Track) (FrameReader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	waitCtx, cancelWait := context.WithTimeout(ctx, liveSlotWait)
	defer cancelWait()
	if err := c.acquirePlaybackSlot(waitCtx); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("live playback limit reached")
	}

	streamCtx, cancel := context.WithCancel(ctx)
	yt, ff := c.pipeline(streamCtx, track.URL, "pipe:1", true, true)
	var ytErr, ffErr diagnosticTail
	yt.Stderr, ff.Stderr = &ytErr, &ffErr

	output, err := ff.StdoutPipe()
	if err != nil {
		cancel()
		c.releasePlaybackSlot()
		return nil, err
	}
	if err := startPipeline(yt, ff); err != nil {
		cancel()
		output.Close()
		c.releasePlaybackSlot()
		return nil, err
	}

	reader := &liveReader{stop: func(drained bool) error {
		defer cancel()
		if drained {
			// EOF closes the output, but a failing child may be slow to exit.
			kill := time.AfterFunc(2*time.Second, cancel)
			defer kill.Stop()
		} else {
			cancel()
		}
		_ = output.Close()
		ffWait, ytWait := ff.Wait(), yt.Wait()
		c.releasePlaybackSlot()
		if drained && ytWait != nil {
			return fmt.Errorf("live yt-dlp: %w: %s", ytWait, tail(ytErr.String()))
		}
		if drained && ffWait != nil {
			return fmt.Errorf("live ffmpeg: %w: %s", ffWait, tail(ffErr.String()))
		}
		return nil
	}}
	context.AfterFunc(streamCtx, func() { _ = reader.Close() })

	// Limit the wait for audio headers without setting a duration on playback.
	startup := time.AfterFunc(30*time.Second, cancel)
	op, err := ogg.NewOpusReader(output)
	if !startup.Stop() && ctx.Err() == nil {
		_ = reader.Close()
		return nil, errors.New("timed out opening live audio")
	}
	if ctx.Err() != nil {
		_ = reader.Close()
		return nil, ctx.Err()
	}
	if err != nil {
		_ = reader.Close()
		return nil, fmt.Errorf("open live audio: %w (yt-dlp: %s; ffmpeg: %s)", err, tail(ytErr.String()), tail(ffErr.String()))
	}
	reader.op = op
	return reader, nil
}

type liveReader struct {
	op   *ogg.OpusReader
	pos  time.Duration
	once sync.Once
	stop func(drained bool) error
	err  error
}

func (r *liveReader) ReadPacket() ([]byte, error) {
	p, err := r.op.ReadAudioPacket()
	if err != nil {
		if errors.Is(err, io.EOF) {
			if exitErr := r.finish(true); exitErr != nil {
				return nil, exitErr
			}
		}
		return nil, err
	}
	if len(p.Data) > MaxPacketSize || PacketDuration(p.Data) != FrameDur {
		return nil, errors.New("invalid live Opus frame")
	}
	r.pos += FrameDur
	return p.Data, nil
}

func (r *liveReader) Seek(time.Duration) error {
	return errors.New("live streams are not seekable")
}

func (r *liveReader) Position() time.Duration { return r.pos }

func (r *liveReader) Close() error {
	return r.finish(false)
}

func (r *liveReader) finish(drained bool) error {
	r.once.Do(func() { r.err = r.stop(drained) })
	return r.err
}
