package bot

import (
	"context"
	"errors"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/gateway"

	"github.com/blueshapes/gomusic/internal/audio"
)

const (
	youtubeCheckInterval = 5 * time.Minute
	youtubeRetryInterval = time.Minute
	youtubeFailureLimit  = 2
)

var youtubeProbeURLs = [...]string{
	"https://www.youtube.com/watch?v=jNQXAC9IVRw",
	"https://www.youtube.com/watch?v=aqz-KE-bpKQ",
}

// MonitorYouTube reports whether the configured downloader can fetch YouTube audio.
// Run it after the Gateway opens and cancel its context before closing the client.
func (b *Bot) MonitorYouTube(ctx context.Context) {
	reconnected := make(chan struct{}, 1)
	wake := func() {
		select {
		case reconnected <- struct{}{}:
		default:
		}
	}
	listener := &events.ListenerAdapter{
		OnReady:   func(*events.Ready) { wake() },
		OnResumed: func(*events.Resumed) { wake() },
	}
	b.Client.AddEventListeners(listener)
	defer b.Client.RemoveEventListeners(listener)

	timer := time.NewTimer(0)
	defer timer.Stop()
	var health youtubeHealth
	pending := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-reconnected:
			pending = health.status != ""
		case <-timer.C:
			err := checkYouTube(ctx, b.Cache.ProbeSource)
			if ctx.Err() != nil {
				return
			}
			if health.observe(err) {
				pending = true
				if health.status == discord.OnlineStatusDND {
					b.Log.Warn("YouTube audio unavailable", "err", err)
				} else {
					b.Log.Info("YouTube audio available")
				}
			}
			interval := youtubeCheckInterval
			if errors.Is(err, audio.ErrProbeBusy) || health.failures == 1 {
				interval = youtubeRetryInterval
			}
			timer.Reset(interval)
		}
		if pending {
			sendCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := b.Client.SetPresence(sendCtx, gateway.WithOnlineStatus(health.status), func(p *gateway.MessageDataPresenceUpdate) {
				p.Activities = []discord.Activity{}
			})
			cancel()
			if err == nil {
				pending = false
			} else if ctx.Err() == nil {
				b.Log.Warn("set YouTube presence", "status", health.status, "err", err)
			}
		}
	}
}

// A single available source is enough. A foreground job can interrupt any
// part of the check, in which case the round says nothing about availability.
func checkYouTube(ctx context.Context, probe func(context.Context, string) error) error {
	var failures []error
	for _, url := range youtubeProbeURLs {
		err := probe(ctx, url)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil || errors.Is(err, audio.ErrProbeBusy) {
			return err
		}
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

type youtubeHealth struct {
	status   discord.OnlineStatus
	failures int
}

func (h *youtubeHealth) observe(err error) bool {
	previous := h.status
	switch {
	case errors.Is(err, audio.ErrProbeBusy):
		return false
	case err == nil:
		h.failures = 0
		h.status = discord.OnlineStatusOnline
	case h.failures < youtubeFailureLimit:
		h.failures++
		if h.failures == youtubeFailureLimit {
			h.status = discord.OnlineStatusDND
		}
	}
	return h.status != previous
}
