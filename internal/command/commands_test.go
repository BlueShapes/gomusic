package command

import (
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/blueshapes/gomusic/internal/player"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/disgo/rest"
)

func TestVolumeCommandHasAnOptionalPercent(t *testing.T) {
	for _, definition := range Definitions() {
		if slash, ok := definition.(discord.SlashCommandCreate); ok && slash.Name == "volume" {
			if len(slash.Options) != 1 {
				t.Fatalf("volume options = %v", slash.Options)
			}
			percent, ok := slash.Options[0].(discord.ApplicationCommandOptionInt)
			if !ok || percent.Name != "percent" || percent.Required {
				t.Fatalf("volume percent should be optional: %+v", slash.Options[0])
			}
			return
		}
	}
	t.Fatal("volume command missing")
}

func TestVolumeQueryPreservesTheValueAndZeroCanStillBeSet(t *testing.T) {
	p := player.New(1, nil, nil, slog.Default())
	t.Cleanup(p.Stop)
	p.SetVolume(75)

	query := discord.SlashCommandInteractionData{}
	if got := volumeResponse(p, query); got != "現在の音量は 75% です。" || p.Volume() != 75 {
		t.Fatalf("query response = %q, volume = %d", got, p.Volume())
	}
	var mute discord.SlashCommandInteractionData
	if err := json.Unmarshal([]byte(`{"options":[{"name":"percent","type":4,"value":0}]}`), &mute); err != nil {
		t.Fatal(err)
	}
	if got := volumeResponse(p, mute); got != "音量を 0% にしました。" || p.Volume() != 0 {
		t.Fatalf("mute response = %q, volume = %d", got, p.Volume())
	}
}

func TestMusicordSlashCommandsAreRegistered(t *testing.T) {
	names := make(map[string]bool)
	for _, definition := range Definitions() {
		if slash, ok := definition.(discord.SlashCommandCreate); ok {
			if names[slash.Name] {
				t.Fatalf("duplicate slash command: %s", slash.Name)
			}
			names[slash.Name] = true
		}
	}
	for _, name := range []string{
		"play", "p", "pause", "leave", "disconnect", "dc", "kick", "stop", "quit",
		"nowplaying", "np", "shuffle", "loop", "queue", "q", "skip", "clear", "help",
	} {
		if !names[name] {
			t.Errorf("legacy command missing: %s", name)
		}
	}
}

func TestDeniedSkipRepliesWithoutTouchingPlayer(t *testing.T) {
	replies := 0
	event := &handler.CommandEvent{
		ApplicationCommandInteractionCreate: &events.ApplicationCommandInteractionCreate{
			Respond: func(kind discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
				replies++
				reply, ok := data.(discord.MessageCreate)
				if kind != discord.InteractionResponseTypeCreateMessage || !ok || reply.Flags != discord.MessageFlagEphemeral {
					t.Fatalf("unexpected rejection: %v %+v", kind, data)
				}
				return nil
			},
		},
		Ctx: t.Context(),
	}
	if err := handleSkip(nil)(discord.SlashCommandInteractionData{}, event); err != nil {
		t.Fatal(err)
	}
	if replies != 1 {
		t.Fatalf("rejection replies = %d", replies)
	}
}
