package command

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blueshapes/gomusic/internal/audio"
	"github.com/blueshapes/gomusic/internal/bot"
	"github.com/blueshapes/gomusic/internal/player"
	"github.com/blueshapes/gomusic/internal/playset"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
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
	players, err := player.NewManager(nil, nil, slog.Default(), filepath.Join(t.TempDir(), "volumes.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := players.SetVolume(1, 75); err != nil {
		t.Fatal(err)
	}

	query := discord.SlashCommandInteractionData{}
	if got, err := volumeResponse(players, 1, query); err != nil || got != "現在の音量は 75% です。" || players.Volume(1) != 75 {
		t.Fatalf("query response = %q, volume = %d, error = %v", got, players.Volume(1), err)
	}
	var mute discord.SlashCommandInteractionData
	if err := json.Unmarshal([]byte(`{"options":[{"name":"percent","type":4,"value":0}]}`), &mute); err != nil {
		t.Fatal(err)
	}
	if got, err := volumeResponse(players, 1, mute); err != nil || got != "音量を 0% にしました。" || players.Volume(1) != 0 {
		t.Fatalf("mute response = %q, volume = %d, error = %v", got, players.Volume(1), err)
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

func TestPlaylistShuffleQuery(t *testing.T) {
	const playlist = "https://www.youtube.com/playlist?list=example"
	for _, tc := range []struct {
		input   string
		option  bool
		query   string
		shuffle bool
	}{
		{playlist, false, playlist, false},
		{playlist, true, playlist, true},
		{"  " + playlist + "  shuffle  ", false, playlist, true},
		{playlist + "\tSHUFFLE", false, playlist, true},
		{"dance shuffle", false, "dance shuffle", false},
	} {
		query, shuffle := parsePlayQuery(tc.input, tc.option)
		if query != tc.query || shuffle != tc.shuffle {
			t.Errorf("parsePlayQuery(%q, %t) = %q, %t; want %q, %t", tc.input, tc.option, query, shuffle, tc.query, tc.shuffle)
		}
	}
}

func TestPlayAliasesExposeTheShuffleOption(t *testing.T) {
	found := map[string]bool{"play": false, "p": false}
	for _, def := range Definitions() {
		slash, ok := def.(discord.SlashCommandCreate)
		if !ok {
			continue
		}
		if _, ok := found[slash.Name]; !ok {
			continue
		}
		for _, option := range slash.Options {
			if boolean, ok := option.(discord.ApplicationCommandOptionBool); ok && boolean.Name == "shuffle" {
				found[slash.Name] = !boolean.Required
			}
		}
	}
	for name, ok := range found {
		if !ok {
			t.Errorf("/%s must offer optional shuffle", name)
		}
	}
}

func TestPlaysetCommandsFollowTheUserAcrossGuilds(t *testing.T) {
	const userID snowflake.ID = 200
	const sources = `[{"name":"name","type":3,"value":"Radio"},{"name":"url","type":3,"value":"https://example.com/first"},{"name":"url2","type":3,"value":"https://example.com/second"},{"name":"shuffle","type":5,"value":true}]`
	store := playset.New(filepath.Join(t.TempDir(), "playsets"))
	mux := Register(&bot.Bot{Log: slog.Default(), Playsets: store}, nil)

	if got := dispatchPlayset(t, mux, 101, userID, "playset", "register", sources); !strings.Contains(got, "登録しました") {
		t.Fatalf("register response = %q", got)
	}
	set, err := store.Get(userID, "Radio")
	if err != nil || !set.Shuffle || len(set.URLs) != 2 {
		t.Fatalf("registered playset = %+v, error = %v", set, err)
	}
	err = store.SaveCache(userID, set.Name, set.URLs, []audio.Track{{ID: "one"}, {ID: "two"}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if got := dispatchPlayset(t, mux, 102, userID, "ps", "list", "[]"); !strings.Contains(got, "Radio") || !strings.Contains(got, "2 曲") {
		t.Fatalf("owner's list in the other guild = %q", got)
	}
	const query = `[{"name":"name","type":3,"value":"Radio"}]`
	details := dispatchPlaysetMessage(t, mux, 102, userID, "ps", "query", query)
	for _, text := range []string{"Radio", "シャッフル ON", "2 曲", "[登録元 1](https://example.com/first)", "[登録元 2](https://example.com/second)"} {
		if !strings.Contains(details.Content, text) {
			t.Errorf("query response is missing %q: %q", text, details.Content)
		}
	}
	if details.Flags&discord.MessageFlagSuppressEmbeds == 0 || len(details.Embeds) != 0 {
		t.Fatalf("query should suppress link previews: %+v", details)
	}
	for _, command := range []string{"ps", "playset"} {
		show := dispatchPlaysetMessage(t, mux, 102, userID, command, "show", query)
		if show.Content != details.Content || show.Flags != details.Flags {
			t.Fatalf("/%s show differs from /ps query: %+v", command, show)
		}
	}
	if got := dispatchPlayset(t, mux, 102, userID+1, "playset", "query", query); !strings.Contains(got, "見つかりません") {
		t.Fatalf("another user's query = %q", got)
	}
	if got := dispatchPlayset(t, mux, 102, userID+1, "ps", "list", "[]"); !strings.Contains(got, "まだ登録されていません") {
		t.Fatalf("another user's list = %q", got)
	}
	rename := `[{"name":"name","type":3,"value":"Radio"},{"name":"field","type":3,"value":"name"},{"name":"value","type":3,"value":"Weekend"}]`
	if got := dispatchPlayset(t, mux, 102, userID, "ps", "edit", rename); !strings.Contains(got, "更新しました") {
		t.Fatalf("owner's rename = %q", got)
	}
	if got := dispatchPlayset(t, mux, 101, userID, "playset", "list", "[]"); !strings.Contains(got, "Weekend") || !strings.Contains(got, "2 曲") {
		t.Fatalf("owner's list after rename = %q", got)
	}
	deleteOptions := `[{"name":"name","type":3,"value":"Weekend"}]`
	if got := dispatchPlayset(t, mux, 102, userID+1, "ps", "delete", deleteOptions); !strings.Contains(got, "見つかりません") {
		t.Fatalf("another user's delete = %q", got)
	}
	if got := dispatchPlayset(t, mux, 102, userID, "ps", "delete", deleteOptions); !strings.Contains(got, "削除しました") {
		t.Fatalf("owner's delete = %q", got)
	}
	if got := dispatchPlayset(t, mux, 101, userID, "playset", "list", "[]"); !strings.Contains(got, "まだ登録されていません") {
		t.Fatalf("owner's list after deletion = %q", got)
	}
}

func dispatchPlayset(t *testing.T, mux *handler.Mux, guildID, userID snowflake.ID, command, subcommand, options string) string {
	t.Helper()
	return dispatchPlaysetMessage(t, mux, guildID, userID, command, subcommand, options).Content
}

func TestPlaysetAddAndRemoveByNumberAndURL(t *testing.T) {
	const owner snowflake.ID = 220
	const options = `[{"name":"name","type":3,"value":"Music"}]`
	const targetFormat = `[{"name":"name","type":3,"value":"Music"},{"name":"target","type":3,"value":%q}]`
	store := playset.New(t.TempDir())
	if err := store.Register(owner, "Music", []string{"https://example.com/first"}, false); err != nil {
		t.Fatal(err)
	}
	mux := Register(&bot.Bot{Log: slog.Default(), Playsets: store}, nil)
	add := `[{"name":"name","type":3,"value":"Music"},{"name":"url","type":3,"value":"https://example.com/second"}]`
	if got := dispatchPlayset(t, mux, 102, owner, "ps", "add", add); !strings.Contains(got, "[登録元 2](https://example.com/second)") {
		t.Fatalf("add response = %q", got)
	}
	if got := dispatchPlayset(t, mux, 101, owner+1, "playset", "remove", fmt.Sprintf(targetFormat, "2")); !strings.Contains(got, "再生リストが見つかりません") {
		t.Fatalf("non-owner remove response = %q", got)
	}
	if got := dispatchPlayset(t, mux, 101, owner, "playset", "remove", fmt.Sprintf(targetFormat, "1")); !strings.Contains(got, "[登録元 1](https://example.com/first)") {
		t.Fatalf("remove by number response = %q", got)
	}
	if got := dispatchPlayset(t, mux, 102, owner, "ps", "query", options); !strings.Contains(got, "[登録元 2](https://example.com/second)") || strings.Contains(got, "first") {
		t.Fatalf("query after remove = %q", got)
	}
	if got := dispatchPlayset(t, mux, 102, owner, "ps", "remove", fmt.Sprintf(targetFormat, "https://example.com/second")); !strings.Contains(got, "[登録元 2](https://example.com/second)") {
		t.Fatalf("remove by URL response = %q", got)
	}
	if got := dispatchPlayset(t, mux, 102, owner, "ps", "play", options); !strings.Contains(got, "/ps add") {
		t.Fatalf("the empty playset did not explain how to add a URL: %q", got)
	}
}

func dispatchPlaysetMessage(t *testing.T, mux *handler.Mux, guildID, userID snowflake.ID, command, subcommand, options string) discord.MessageCreate {
	t.Helper()
	interaction, err := discord.UnmarshalInteraction([]byte(fmt.Sprintf(
		`{"type":2,"guild_id":%q,"member":{"user":{"id":%q}},"data":{"type":1,"name":%q,"options":[{"type":1,"name":%q,"options":%s}]}}`,
		guildID.String(), userID.String(), command, subcommand, options,
	)))
	if err != nil {
		t.Fatal(err)
	}
	responses := make(chan *discord.InteractionResponse, 1)
	mux.OnEvent(&events.InteractionCreate{
		GenericEvent: events.NewGenericEvent(nil, 0, 0),
		Interaction:  interaction,
		Respond: func(kind discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
			responses <- &discord.InteractionResponse{Type: kind, Data: data}
			return nil
		},
	})
	select {
	case response := <-responses:
		message, ok := response.Data.(discord.MessageCreate)
		if response.Type != discord.InteractionResponseTypeCreateMessage || !ok || message.Flags&discord.MessageFlagEphemeral == 0 {
			t.Fatalf("/%s %s should respond privately: %+v", command, subcommand, response)
		}
		return message
	case <-time.After(2 * time.Second):
		t.Fatalf("/%s %s did not respond", command, subcommand)
		return discord.MessageCreate{}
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
