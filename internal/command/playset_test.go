package command

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/blueshapes/gomusic/internal/audio"
	"github.com/blueshapes/gomusic/internal/playset"
	"github.com/disgoorg/disgo/discord"
)

func TestPlaysetDefinitionsIncludeEveryOperationAndShuffle(t *testing.T) {
	subcommands := make(map[string]discord.ApplicationCommandOptionSubCommand)
	for _, option := range playsetOptions() {
		subcommand, ok := option.(discord.ApplicationCommandOptionSubCommand)
		if !ok {
			t.Fatalf("top-level option has type %T, want subcommand", option)
		}
		subcommands[subcommand.Name] = subcommand
	}
	for _, name := range []string{"register", "edit", "add", "remove", "delete", "play", "query", "show", "list"} {
		if _, ok := subcommands[name]; !ok {
			t.Errorf("missing /playset %s subcommand", name)
		}
	}

	register := subcommands["register"]
	var foundShuffle bool
	for _, option := range register.Options {
		if option.OptionName() != "shuffle" {
			continue
		}
		shuffle, ok := option.(discord.ApplicationCommandOptionBool)
		if !ok || shuffle.Required {
			t.Fatalf("register shuffle should be an optional boolean, got %+v", option)
		}
		foundShuffle = true
	}
	if !foundShuffle {
		t.Fatal("register subcommand is missing the shuffle option")
	}
}

func TestPlaysetSourceMessageKeepsLinksWithNoPreview(t *testing.T) {
	longURL := "https://example.com/" + strings.Repeat("a", playsetMessageLimit)
	msg := playsetSourceMessage(discord.LocaleJapanese, "再生リスト", []playset.Source{
		{Number: 1, URL: "https://example.com/a(b)?x=1&y=2"},
		{Number: 3, URL: longURL},
		{Number: 4, URL: "https://example.com/third"},
	})
	if !strings.Contains(msg.Content, "登録元 1 <https://example.com/a(b)?x=1&y=2>") || len(msg.Content) > playsetMessageLimit {
		t.Fatalf("message has an invalid text link or exceeds Discord's limit: %q", msg.Content)
	}
	if msg.Flags != discord.MessageFlagEphemeral|discord.MessageFlagSuppressEmbeds || len(msg.Embeds) != 0 {
		t.Fatalf("link reply flags = %v, embeds = %v", msg.Flags, msg.Embeds)
	}
	if len(msg.Files) != 1 {
		t.Fatalf("overflow attachments = %d, want 1", len(msg.Files))
	}
	body, err := io.ReadAll(msg.Files[0].Reader)
	if err != nil || !strings.Contains(string(body), "[登録元 3]("+longURL+")") || !strings.Contains(string(body), "[登録元 4](https://example.com/third)") {
		t.Fatalf("overflow links were not retained, error = %v", err)
	}
}

func TestPlaysetURLsPreserveOrderAndRejectInvalidSchemes(t *testing.T) {
	urls, err := playsetURLs(" https://www.youtube.com/playlist?list=abc ", "https://youtu.be/song1\nhttps://youtu.be/song2")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"https://www.youtube.com/playlist?list=abc",
		"https://youtu.be/song1",
		"https://youtu.be/song2",
	}
	if !reflect.DeepEqual(urls, want) {
		t.Fatalf("URLs = %#v, want %#v", urls, want)
	}

	for _, input := range []string{"", "ytsearch:music", "javascript:alert(1)", "https:///missing-host"} {
		if _, err := playsetURLs(input); err == nil {
			t.Errorf("playsetURLs(%q) accepted invalid input", input)
		}
	}
}

func TestResolvePlaysetPreservesSourceOrderAndDiscardsPartialResults(t *testing.T) {
	urls := []string{"https://source.test/first", "https://source.test/second"}
	calls := make([]string, 0, len(urls))
	tracks, err := resolvePlayset(context.Background(), urls, func(_ context.Context, target string) ([]audio.Track, error) {
		calls = append(calls, target)
		return []audio.Track{{ID: target, Title: target}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(calls, urls) || len(tracks) != 2 || tracks[0].ID != urls[0] || tracks[1].ID != urls[1] {
		t.Fatalf("resolve order = %v, tracks = %+v", calls, tracks)
	}

	calls = calls[:0]
	tracks, err = resolvePlayset(context.Background(), urls, func(_ context.Context, target string) ([]audio.Track, error) {
		calls = append(calls, target)
		if len(calls) == 2 {
			return nil, errors.New("failed")
		}
		return []audio.Track{{ID: target}}, nil
	})
	if err == nil || !strings.Contains(err.Error(), "source 2") || tracks != nil {
		t.Fatalf("failed refresh = tracks %v, error %v", tracks, err)
	}
	if sourceIndex(err) != 2 {
		t.Fatalf("failed source index = %d, want 2", sourceIndex(err))
	}
}

func TestPlaysetShuffleValueMustBeBoolean(t *testing.T) {
	for _, test := range []struct {
		value string
		want  bool
		valid bool
	}{
		{value: "true", want: true, valid: true},
		{value: " FALSE ", valid: true},
		{value: "1"},
		{value: "yes"},
	} {
		got, valid := parsePlaysetBool(test.value)
		if got != test.want || valid != test.valid {
			t.Errorf("parsePlaysetBool(%q) = (%t, %t)", test.value, got, valid)
		}
	}
}
