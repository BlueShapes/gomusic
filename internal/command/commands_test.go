package command

import (
	"testing"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/disgo/rest"
)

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
