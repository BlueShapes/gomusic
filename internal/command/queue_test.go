package command

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	disgobot "github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"

	"github.com/blueshapes/gomusic/internal/audio"
	"github.com/blueshapes/gomusic/internal/bot"
	"github.com/blueshapes/gomusic/internal/player"
)

func TestQueueButtonsUpdateTheOriginalMessage(t *testing.T) {
	const guildID, owner snowflake.ID = 100, 200
	channel := snowflake.ID(300)
	log := slog.Default()
	players, err := player.NewManager(nil, waitingQueueSource{}, log, filepath.Join(t.TempDir(), "volumes.json"))
	if err != nil {
		t.Fatal(err)
	}
	b := &bot.Bot{
		Client: &disgobot.Client{
			Caches:       cache.New(cache.WithCaches(cache.FlagVoiceStates)),
			VoiceManager: voice.NewManager(nil, 400),
		},
		Log:     log,
		Players: players,
	}
	b.Client.Caches.AddVoiceState(discord.VoiceState{GuildID: guildID, UserID: owner, ChannelID: &channel})
	p := b.Players.GetOrCreate(guildID)
	t.Cleanup(p.Stop)
	tracks := make([]audio.Track, 22)
	for i := range tracks {
		tracks[i].Title = fmt.Sprintf("Track %d", i+1)
	}
	if !p.Enqueue(channel, tracks...) {
		t.Fatal("queue was rejected")
	}
	mux := Register(b, nil)
	first := renderQueuePage(p.Queue(), 1, owner)
	row := first.Components[0].(discord.ActionRowComponent)
	previous := row.Components[0].(discord.ButtonComponent)
	next := row.Components[1].(discord.ButtonComponent)
	if !previous.Disabled || next.Disabled {
		t.Fatalf("first page buttons = %+v", row.Components)
	}

	denied := clickQueueButton(t, mux, guildID, owner+1, next.CustomID)
	if msg, ok := denied.Data.(discord.MessageCreate); denied.Type != discord.InteractionResponseTypeCreateMessage || !ok || msg.Flags != discord.MessageFlagEphemeral {
		t.Fatalf("another user's click should be rejected privately: %+v", denied)
	}

	second := clickQueueButton(t, mux, guildID, owner, next.CustomID)
	update, ok := second.Data.(discord.MessageUpdate)
	if second.Type != discord.InteractionResponseTypeUpdateMessage || !ok || update.Embeds == nil || update.Components == nil {
		t.Fatalf("expected an edit to the original queue message: %+v", second)
	}
	embed := (*update.Embeds)[0]
	if !strings.Contains(embed.Title, "2 / 3") || !strings.HasPrefix(embed.Description, "11: Track 12\n") || !strings.HasSuffix(embed.Description, "20: Track 21") {
		t.Fatalf("second page = %+v", embed)
	}
	row = (*update.Components)[0].(discord.ActionRowComponent)
	last := clickQueueButton(t, mux, guildID, owner, row.Components[1].(discord.ButtonComponent).CustomID)
	update = last.Data.(discord.MessageUpdate)
	row = (*update.Components)[0].(discord.ActionRowComponent)
	if !strings.Contains((*update.Embeds)[0].Title, "3 / 3") || !row.Components[1].(discord.ButtonComponent).Disabled {
		t.Fatalf("last page = %+v, buttons = %+v", *update.Embeds, row.Components)
	}

	p.Clear()
	empty := clickQueueButton(t, mux, guildID, owner, row.Components[0].(discord.ButtonComponent).CustomID)
	update = empty.Data.(discord.MessageUpdate)
	if update.Content == nil || *update.Content != "キューは空です。" || update.Embeds == nil || len(*update.Embeds) != 0 || update.Components == nil || len(*update.Components) != 0 {
		t.Fatalf("cleared queue should remove the old embed and buttons: %+v", update)
	}
}

func TestQueuePageClampsAfterQueueShrinks(t *testing.T) {
	view := renderQueuePage([]audio.Track{{Title: "残りの曲"}}, 3, 200)
	if !strings.Contains(view.Embeds[0].Title, "1 / 1") || view.Embeds[0].Description != "1: 残りの曲" {
		t.Fatalf("page after queue shrank = %+v", view.Embeds[0])
	}
}

func clickQueueButton(t *testing.T, mux *handler.Mux, guildID, userID snowflake.ID, customID string) *discord.InteractionResponse {
	t.Helper()
	interaction, err := discord.UnmarshalInteraction([]byte(fmt.Sprintf(
		`{"type":3,"guild_id":%q,"member":{"user":{"id":%q}},"data":{"component_type":2,"custom_id":%q}}`,
		guildID.String(), userID.String(), customID,
	)))
	if err != nil {
		t.Fatal(err)
	}
	response := make(chan *discord.InteractionResponse, 1)
	mux.OnEvent(&events.InteractionCreate{
		GenericEvent: events.NewGenericEvent(nil, 0, 0),
		Interaction:  interaction,
		Respond: func(kind discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			response <- &discord.InteractionResponse{Type: kind, Data: data}
			return nil
		},
	})
	select {
	case result := <-response:
		return result
	case <-time.After(time.Second):
		t.Fatalf("queue button %q did not respond", customID)
		return nil
	}
}

type waitingQueueSource struct {
	player.PlaybackSource
}

func (waitingQueueSource) OpenTrack(ctx context.Context, _ audio.Track) (audio.FrameReader, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
