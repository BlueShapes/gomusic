package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"github.com/disgoorg/disgo"
	"github.com/disgoorg/disgo/bot"
	discocache "github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"
	"github.com/thomas-vilte/dave-go/session"

	"github.com/blueshapes/gomusic/internal/audio"
	"github.com/blueshapes/gomusic/internal/config"
	"github.com/blueshapes/gomusic/internal/player"
	"github.com/blueshapes/gomusic/internal/playset"
)

// Bot owns the disgo client and every guild's voice connection.
type Bot struct {
	cfg      config.Config
	Client   *bot.Client
	Log      *slog.Logger
	YtDlp    *audio.YtDlp
	Cache    *audio.Cache
	Players  *player.Manager
	Playsets *playset.Store

	voiceOpsMu sync.Mutex
	voiceOps   map[snowflake.ID]*guildVoiceOp
}

type guildVoiceOp struct {
	mu                  sync.Mutex
	stateMu             sync.Mutex
	sequence            uint64
	cancel              context.CancelFunc
	leaving             bool
	leaveDone           chan struct{}
	channelID           snowflake.ID
	disconnectAck       chan struct{}
	disconnectInitiated bool
}

func New(cfg config.Config, log *slog.Logger) (*Bot, error) {
	yt := &audio.YtDlp{
		Bin:         cfg.YtDlp.Bin,
		Cookies:     cfg.YtDlp.Cookies,
		ExtraArgs:   cfg.YtDlp.ExtraArgs,
		MaxPlaylist: cfg.YtDlp.MaxPlaylist,
		Log:         log,
	}
	audioCache, err := audio.NewCache(cfg.Audio.CacheDir, cfg.Audio.Ffmpeg, cfg.Audio.MaxCacheMB, cfg.Audio.Concurrency, yt, log)
	if err != nil {
		return nil, err
	}

	client, err := disgo.New(cfg.Discord.Token,
		bot.WithLogger(log),
		bot.WithGatewayConfigOpts(
			gateway.WithIntents(gateway.IntentGuilds|gateway.IntentGuildVoiceStates),
		),
		// disgo caches nothing by default (CacheFlags is zero), so voice states
		// and members have to be enabled explicitly.
		bot.WithCacheConfigOpts(
			discocache.WithCaches(discocache.FlagVoiceStates, discocache.FlagMembers),
		),
		bot.WithVoiceManagerConfigOpts(
			voice.WithLogger(log),
			// DAVE (E2EE) is required to join voice channels since 2026.
			voice.WithDaveSessionCreateFunc(session.CreateFunc()),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("create client: %w", err)
	}
	b := &Bot{
		cfg: cfg, Client: client, Log: log, YtDlp: yt, Cache: audioCache,
		Playsets: playset.New(filepath.Join("state", "playsets")),
		voiceOps: make(map[snowflake.ID]*guildVoiceOp),
	}
	b.Players, err = player.NewManager(b, audioCache, log, filepath.Join("state", "volumes.json"))
	if err != nil {
		return nil, err
	}
	return b, nil
}

func (b *Bot) GuildIDs() []snowflake.ID {
	ids := make([]snowflake.ID, 0, len(b.cfg.Discord.GuildIDs))
	for _, id := range b.cfg.Discord.GuildIDs {
		ids = append(ids, snowflake.ID(id))
	}
	return ids
}

// SelfID is the bot's own user id.
func (b *Bot) SelfID() snowflake.ID {
	if self, ok := b.Client.Caches.SelfUser(); ok {
		return self.ID
	}
	return b.Client.ApplicationID
}

func (b *Bot) Open(ctx context.Context) error {
	return b.Client.OpenGateway(ctx)
}

func (b *Bot) Close(ctx context.Context) {
	if b.Client != nil {
		b.Client.Close(ctx)
	}
}

// Join connects to channelID and keeps the connection open with silence until a
// player takes over.
func (b *Bot) Join(ctx context.Context, guildID, channelID snowflake.ID) (voice.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	op := b.voiceOp(guildID)
	sequence, err := b.lockVoiceOp(ctx, guildID, op)
	if err != nil {
		return nil, err
	}
	defer op.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b.humansIn(guildID, channelID) == 0 {
		return nil, errors.New("no human users are in the requested voice channel")
	}
	if p, ok := b.Players.Get(guildID); ok {
		if reserved := p.ChannelID(); reserved != 0 && reserved != channelID {
			return nil, fmt.Errorf("music session is reserved for voice channel %s", reserved)
		}
	}

	conn := b.Client.VoiceManager.GetConn(guildID)
	if conn != nil {
		if current := conn.ChannelID(); current != nil {
			if *current == channelID {
				op.stateMu.Lock()
				op.channelID = channelID
				op.stateMu.Unlock()
				return conn, nil
			}
			return nil, fmt.Errorf("bot is already connected to voice channel %s", *current)
		}
		b.Client.VoiceManager.RemoveConn(guildID)
	}
	conn = b.Client.VoiceManager.CreateConn(guildID)

	start := time.Now()
	openCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	if err := b.registerVoiceJoin(op, sequence, cancel); err != nil {
		cancel()
		b.Client.VoiceManager.RemoveConn(guildID)
		return nil, err
	}
	openErr := conn.Open(openCtx, channelID, false, false)
	cancel()
	b.clearVoiceJoin(op, sequence)
	if openErr == nil && ctx.Err() == nil {
		if current := conn.ChannelID(); current != nil && *current == channelID {
			op.stateMu.Lock()
			op.channelID = channelID
			op.stateMu.Unlock()
			b.Log.Info("voice connection established", "guild_id", guildID, "channel_id", channelID, "took", time.Since(start))
			return conn, nil
		}
		openErr = errors.New("voice connection opened on a different channel")
	}
	if openErr == nil {
		openErr = ctx.Err()
	}
	b.closeVoiceConn(guildID, conn, channelID)
	return nil, fmt.Errorf("open voice conn: %w", openErr)
}

// Leave disconnects from the guild's voice channel, if connected.
func (b *Bot) Leave(ctx context.Context, guildID snowflake.ID) {
	b.leaveVoice(ctx, guildID, nil, false)
}

// LeaveChannel disconnects only if the current session still belongs to the
// channel the caller observed.
func (b *Bot) LeaveChannel(ctx context.Context, guildID, expectedChannel snowflake.ID) bool {
	return b.leaveVoice(ctx, guildID, &expectedChannel, false)
}

func (b *Bot) voiceOp(guildID snowflake.ID) *guildVoiceOp {
	b.voiceOpsMu.Lock()
	defer b.voiceOpsMu.Unlock()
	if op := b.voiceOps[guildID]; op != nil {
		return op
	}
	op := &guildVoiceOp{}
	b.voiceOps[guildID] = op
	return op
}

// lockVoiceOp orders voice work for one guild. The short state lock is never
// held while waiting for Discord or holding the per-guild operation lock.
func (b *Bot) lockVoiceOp(ctx context.Context, guildID snowflake.ID, op *guildVoiceOp) (uint64, error) {
	for {
		op.stateMu.Lock()
		// DisGo removes a closed Conn before Discord echoes our leave state. Do
		// not create a replacement Conn until that echo has reached its handler.
		if op.channelID != 0 && b.Client.VoiceManager.GetConn(guildID) == nil && op.disconnectAck == nil {
			op.disconnectAck = make(chan struct{})
			go b.reconcileDisconnect(guildID, op, op.disconnectAck, op.channelID)
		}
		if ack := op.disconnectAck; ack != nil {
			op.stateMu.Unlock()
			select {
			case <-ack:
				continue
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}
		if op.leaving {
			done := op.leaveDone
			op.stateMu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}
		sequence := op.sequence
		op.stateMu.Unlock()

		op.mu.Lock()
		op.stateMu.Lock()
		stale := sequence != op.sequence || op.leaving || op.disconnectAck != nil
		leaving := op.leaving
		done := op.leaveDone
		ack := op.disconnectAck
		op.stateMu.Unlock()
		if !stale {
			return sequence, nil
		}
		op.mu.Unlock()
		if leaving {
			select {
			case <-done:
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		} else if ack != nil {
			select {
			case <-ack:
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}
	}
}

func (b *Bot) registerVoiceJoin(op *guildVoiceOp, sequence uint64, cancel context.CancelFunc) error {
	op.stateMu.Lock()
	defer op.stateMu.Unlock()
	if op.leaving || op.sequence != sequence {
		return errors.New("voice join was superseded by a leave")
	}
	op.cancel = cancel
	return nil
}

func (b *Bot) clearVoiceJoin(op *guildVoiceOp, sequence uint64) {
	op.stateMu.Lock()
	if op.sequence == sequence {
		op.cancel = nil
	}
	op.stateMu.Unlock()
}

// leaveVoice invalidates any in-flight join before waiting for its per-guild
// lock. This lets the join return promptly and prevents an old request from
// reconnecting after the leave.
func (b *Bot) leaveVoice(ctx context.Context, guildID snowflake.ID, expectedChannel *snowflake.ID, requireEmpty bool) bool {
	op := b.voiceOp(guildID)
	conn := b.Client.VoiceManager.GetConn(guildID)
	channelID := channelOf(conn)
	var reserved snowflake.ID
	if p, ok := b.Players.Get(guildID); ok {
		reserved = p.ChannelID()
	}
	if expectedChannel != nil && !matchesChannel(channelID, reserved, *expectedChannel) {
		return false
	}
	if requireEmpty && (expectedChannel == nil || b.humansIn(guildID, *expectedChannel) > 0) {
		return false
	}
	op.stateMu.Lock()
	if op.leaving {
		done := op.leaveDone
		op.stateMu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
		}
		return false
	}
	op.leaving = true
	op.leaveDone = make(chan struct{})
	op.sequence++
	cancel := op.cancel
	op.cancel = nil
	op.stateMu.Unlock()
	if cancel != nil {
		cancel()
	}

	op.mu.Lock()
	conn = b.Client.VoiceManager.GetConn(guildID)
	channelID = channelOf(conn)
	reserved = 0
	if p, ok := b.Players.Get(guildID); ok {
		reserved = p.ChannelID()
	}
	shouldLeave := true
	if expectedChannel != nil && !matchesChannel(channelID, reserved, *expectedChannel) {
		shouldLeave = false
	}
	if requireEmpty && (expectedChannel == nil || b.humansIn(guildID, *expectedChannel) > 0) {
		shouldLeave = false
	}
	if shouldLeave {
		if expectedChannel == nil || reserved == *expectedChannel || reserved == 0 || (channelID != nil && *channelID == *expectedChannel) {
			b.Players.Remove(guildID)
		}
		if conn != nil {
			if expectedChannel == nil || (channelID != nil && *channelID == *expectedChannel) {
				b.closeVoiceConn(guildID, conn, 0)
			}
		}
	}
	op.mu.Unlock()

	op.stateMu.Lock()
	op.leaving = false
	close(op.leaveDone)
	op.leaveDone = nil
	op.stateMu.Unlock()
	return shouldLeave
}

func channelOf(conn voice.Conn) *snowflake.ID {
	if conn == nil {
		return nil
	}
	return conn.ChannelID()
}

func matchesChannel(current *snowflake.ID, reserved, expected snowflake.ID) bool {
	if current != nil {
		return *current == expected
	}
	return reserved == expected
}

// CurrentChannel reports the channel held by DisGo's active connection.
func (b *Bot) CurrentChannel(guildID snowflake.ID) *snowflake.ID {
	return channelOf(b.Client.VoiceManager.GetConn(guildID))
}

func (b *Bot) closeVoiceConn(guildID snowflake.ID, conn voice.Conn, requestedChannel snowflake.ID) {
	expected := requestedChannel
	if current := channelOf(conn); current != nil {
		expected = *current
	}
	op := b.voiceOp(guildID)
	var ack chan struct{}
	if expected != 0 {
		op.stateMu.Lock()
		if op.disconnectAck == nil {
			op.disconnectAck = make(chan struct{})
		}
		op.disconnectInitiated = true
		ack = op.disconnectAck
		op.stateMu.Unlock()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn.Close(ctx)
	b.Client.VoiceManager.RemoveConn(guildID)
	if expected != 0 {
		go b.reconcileDisconnect(guildID, op, ack, expected)
	}
}

func (b *Bot) reconcileDisconnect(guildID snowflake.ID, op *guildVoiceOp, ack chan struct{}, expected snowflake.ID) {
	timer := time.NewTimer(6 * time.Second)
	defer timer.Stop()
	select {
	case <-ack:
		return
	case <-timer.C:
	}
	// Do not send a second leave: its echo could close the next connection.
	// Let normal joins recover after a lost or delayed gateway event.
	if state, exists := b.Client.Caches.VoiceState(guildID, b.SelfID()); exists && state.ChannelID != nil && *state.ChannelID == expected {
		b.Log.Warn("voice disconnect acknowledgement timed out", "guild_id", guildID, "channel_id", expected)
	}
	b.resolveDisconnect(op, ack, 0)
}

func (b *Bot) resolveDisconnect(op *guildVoiceOp, ack chan struct{}, channelID snowflake.ID) {
	op.stateMu.Lock()
	defer op.stateMu.Unlock()
	if op.disconnectAck != ack {
		return
	}
	op.disconnectAck = nil
	op.disconnectInitiated = false
	op.channelID = channelID
	close(ack)
}

// OnEvent keeps the voice manager honest: disconnect when Discord drops us, and
// leave when the last human walks out of the channel.
func (b *Bot) OnEvent(event bot.Event) {
	switch e := event.(type) {
	case *events.GuildVoiceStateUpdate:
		if e.VoiceState.UserID == b.SelfID() {
			b.handleOwnVoiceState(e.VoiceState.GuildID, e.OldVoiceState.ChannelID, e.VoiceState.ChannelID)
		}
	case *events.GuildVoiceLeave:
		if e.VoiceState.UserID != b.SelfID() {
			go b.leaveIfEmpty(e.VoiceState.GuildID, e.OldVoiceState.ChannelID)
		}
	case *events.GuildVoiceMove:
		if e.VoiceState.UserID != b.SelfID() {
			go b.leaveIfEmpty(e.VoiceState.GuildID, e.OldVoiceState.ChannelID)
		}
	}
}

func (b *Bot) handleOwnVoiceState(guildID snowflake.ID, oldChannel, newChannel *snowflake.ID) {
	op := b.voiceOp(guildID)
	op.stateMu.Lock()
	if newChannel == nil {
		lastChannel := op.channelID
		op.channelID = 0
		if ack := op.disconnectAck; ack != nil {
			op.disconnectAck = nil
			initiated := op.disconnectInitiated
			op.disconnectInitiated = false
			close(ack)
			if initiated {
				op.stateMu.Unlock()
				return
			}
			if oldChannel == nil && lastChannel != 0 {
				id := lastChannel
				oldChannel = &id
			}
		}
		if op.leaving {
			op.stateMu.Unlock()
			return
		}
		op.leaving = true
		op.leaveDone = make(chan struct{})
		op.sequence++
		cancel := op.cancel
		op.cancel = nil
		done := op.leaveDone
		op.stateMu.Unlock()
		if cancel != nil {
			cancel()
		}
		go b.finishUnexpectedDisconnect(guildID, oldChannel, op, done)
		return
	}
	op.channelID = *newChannel
	if ack := op.disconnectAck; ack != nil {
		op.disconnectAck = nil
		op.disconnectInitiated = false
		close(ack)
	}
	op.stateMu.Unlock()
	if oldChannel != nil && *oldChannel != *newChannel {
		b.invalidateMovedPlayer(guildID, *oldChannel, op)
	}
}

func (b *Bot) finishUnexpectedDisconnect(guildID snowflake.ID, oldChannel *snowflake.ID, op *guildVoiceOp, done chan struct{}) {
	op.mu.Lock()
	if p, ok := b.Players.Get(guildID); ok && (oldChannel == nil || p.ChannelID() == *oldChannel) {
		b.Players.Remove(guildID)
	}
	op.mu.Unlock()
	op.stateMu.Lock()
	if op.leaveDone == done {
		op.leaving = false
		close(done)
		op.leaveDone = nil
	}
	op.stateMu.Unlock()
}

func (b *Bot) invalidateMovedPlayer(guildID, oldChannel snowflake.ID, op *guildVoiceOp) {
	op.stateMu.Lock()
	if op.leaving {
		op.stateMu.Unlock()
		return
	}
	op.leaving = true
	op.leaveDone = make(chan struct{})
	op.sequence++
	done := op.leaveDone
	cancel := op.cancel
	op.cancel = nil
	op.stateMu.Unlock()
	if cancel != nil {
		cancel()
	}
	go func() {
		op.mu.Lock()
		if p, ok := b.Players.Get(guildID); ok && p.ChannelID() == oldChannel {
			b.Players.Remove(guildID)
		}
		op.mu.Unlock()
		op.stateMu.Lock()
		if op.leaveDone == done {
			op.leaving = false
			close(done)
			op.leaveDone = nil
		}
		op.stateMu.Unlock()
	}()
}

// leaveIfEmpty disconnects when no human is left in the bot's channel (the
// Kotlin bot did the same).
func (b *Bot) leaveIfEmpty(guildID snowflake.ID, oldChannelID *snowflake.ID) {
	if oldChannelID == nil {
		return
	}
	channelID := *oldChannelID
	connChannel := b.CurrentChannel(guildID)
	var reserved snowflake.ID
	if p, ok := b.Players.Get(guildID); ok {
		reserved = p.ChannelID()
	}
	if !matchesChannel(connChannel, reserved, channelID) {
		return // they left a channel we are not in
	}
	if b.humansIn(guildID, channelID) > 0 {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	b.Log.Info("last human left the voice channel, disconnecting", "guild_id", guildID, "channel_id", channelID)
	b.leaveVoice(ctx, guildID, &channelID, true)
}

// humansIn counts non-bot users in a voice channel.
func (b *Bot) humansIn(guildID, channelID snowflake.ID) int {
	self := b.SelfID()
	humans := 0
	for vs := range b.Client.Caches.VoiceStates(guildID) {
		if vs.ChannelID == nil || *vs.ChannelID != channelID || vs.UserID == self {
			continue
		}
		if m, ok := b.Client.Caches.Member(guildID, vs.UserID); ok && m.User.Bot {
			continue
		}
		humans++
	}
	return humans
}
