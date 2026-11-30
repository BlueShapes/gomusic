package command

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/blueshapes/gomusic/internal/audio"
	"github.com/blueshapes/gomusic/internal/bot"
	"github.com/blueshapes/gomusic/internal/playset"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/handler"
)

const (
	playsetPageSize     = 10
	playsetMessageLimit = 2000
)

func playsetOptions() []discord.ApplicationCommandOption {
	fieldChoices := []discord.ApplicationCommandOptionChoiceString{
		{Name: "name", Value: "name"},
		{Name: "url", Value: "url"},
		{Name: "shuffle", Value: "shuffle"},
	}
	return []discord.ApplicationCommandOption{
		discord.ApplicationCommandOptionSubCommand{
			Name:        "register",
			Description: "再生リストを登録します",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{Name: "name", Description: "リスト名", Required: true, MaxLength: ptr(64)},
				discord.ApplicationCommandOptionString{Name: "url", Description: "再生リストまたは曲のURL", Required: true, MaxLength: ptr(6000)},
				discord.ApplicationCommandOptionString{Name: "url2", Description: "追加URL（空白区切りで複数指定可）", MaxLength: ptr(6000)},
				discord.ApplicationCommandOptionBool{Name: "shuffle", Description: "再生時にシャッフルする"},
			},
		},
		discord.ApplicationCommandOptionSubCommand{
			Name:        "edit",
			Description: "登録内容を変更します",
			Options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{Name: "name", Description: "変更する再生リスト", Required: true, MaxLength: ptr(64)},
				discord.ApplicationCommandOptionString{Name: "field", Description: "変更する項目", Required: true, Choices: fieldChoices},
				discord.ApplicationCommandOptionString{Name: "value", Description: "変更後の名前、URL、または true / false", Required: true, MaxLength: ptr(6000)},
			},
		},
		discord.ApplicationCommandOptionSubCommand{
			Name:        "delete",
			Description: "再生リストを削除します",
			Options:     []discord.ApplicationCommandOption{discord.ApplicationCommandOptionString{Name: "name", Description: "再生リスト名", Required: true, MaxLength: ptr(64)}},
		},
		discord.ApplicationCommandOptionSubCommand{
			Name:        "play",
			Description: "登録した再生リストをキューへ追加します",
			Options:     []discord.ApplicationCommandOption{discord.ApplicationCommandOptionString{Name: "name", Description: "再生リスト名", Required: true, MaxLength: ptr(64)}},
		},
		discord.ApplicationCommandOptionSubCommand{
			Name:        "query",
			Description: "登録した再生リストの情報を表示します",
			Options:     []discord.ApplicationCommandOption{discord.ApplicationCommandOptionString{Name: "name", Description: "再生リスト名", Required: true, MaxLength: ptr(64)}},
		},
		discord.ApplicationCommandOptionSubCommand{
			Name:        "list",
			Description: "登録した再生リストを表示します",
			Options:     []discord.ApplicationCommandOption{discord.ApplicationCommandOptionInt{Name: "page", Description: "ページ番号", MinValue: ptr(1)}},
		},
	}
}

func handlePlayset(b *bot.Bot) handler.SlashCommandHandler {
	return func(data discord.SlashCommandInteractionData, e *handler.CommandEvent) error {
		if data.SubCommandName == nil {
			return reply(e, "サブコマンドを選択してください。")
		}
		switch *data.SubCommandName {
		case "register":
			return registerPlayset(b, data, e)
		case "edit":
			return editPlayset(b, data, e)
		case "delete":
			return deletePlayset(b, data, e)
		case "play":
			return playPlayset(b, data, e)
		case "query":
			return queryPlayset(b, data, e)
		case "list":
			return listPlaysets(b, data, e)
		default:
			return reply(e, "サブコマンドが不正です。")
		}
	}
}

func registerPlayset(b *bot.Bot, data discord.SlashCommandInteractionData, e *handler.CommandEvent) error {
	name := data.String("name")
	urls, err := playsetURLs(data.String("url"), data.String("url2"))
	if err != nil {
		return reply(e, err.Error())
	}
	shuffle := data.Bool("shuffle")
	if err := b.Playsets.Register(e.User().ID, name, urls, shuffle); err != nil {
		return reply(e, playsetError(err))
	}
	return playsetReply(e, fmt.Sprintf("再生リスト「%s」を登録しました（URL %d 件）。", displayPlaysetName(name), len(urls)))
}

func editPlayset(b *bot.Bot, data discord.SlashCommandInteractionData, e *handler.CommandEvent) error {
	name := data.String("name")
	field := data.String("field")
	value := data.String("value")
	change := playset.Edit{}
	switch field {
	case "name":
		change.Name = &value
	case "url":
		urls, err := playsetURLs(value)
		if err != nil {
			return reply(e, err.Error())
		}
		change.URLs = &urls
	case "shuffle":
		shuffle, ok := parsePlaysetBool(value)
		if !ok {
			return reply(e, "shuffle の値は true または false にしてください。")
		}
		change.Shuffle = &shuffle
	default:
		return reply(e, "変更する項目は name、url、shuffle から選んでください。")
	}
	if err := b.Playsets.Edit(e.User().ID, name, change); err != nil {
		return reply(e, playsetError(err))
	}
	return playsetReply(e, fmt.Sprintf("再生リスト「%s」を更新しました。", displayPlaysetName(name)))
}

func deletePlayset(b *bot.Bot, data discord.SlashCommandInteractionData, e *handler.CommandEvent) error {
	name := data.String("name")
	if err := b.Playsets.Delete(e.User().ID, name); err != nil {
		return reply(e, playsetError(err))
	}
	return playsetReply(e, fmt.Sprintf("再生リスト「%s」を削除しました。", displayPlaysetName(name)))
}

func listPlaysets(b *bot.Bot, data discord.SlashCommandInteractionData, e *handler.CommandEvent) error {
	sets, err := b.Playsets.List(e.User().ID)
	if err != nil {
		b.Log.Error("read user playsets", slog.String("user_id", e.User().ID.String()), slog.Any("err", err))
		return reply(e, "再生リストを読み込めませんでした。")
	}
	if len(sets) == 0 {
		return reply(e, "再生リストはまだ登録されていません。")
	}

	page := max(data.Int("page"), 1)
	pages := (len(sets) + playsetPageSize - 1) / playsetPageSize
	if page > pages {
		return reply(e, "ページ数が範囲外です。")
	}
	start := (page - 1) * playsetPageSize
	end := min(start+playsetPageSize, len(sets))
	lines := make([]string, 0, end-start)
	for _, set := range sets[start:end] {
		cache := "未取得"
		if !set.CachedAt.IsZero() {
			cache = fmt.Sprintf("%d 曲", set.CacheCount)
		}
		lines = append(lines, fmt.Sprintf("• %s — URL %d 件 / シャッフル %s / 保存済み %s", displayPlaysetName(set.Name), len(set.URLs), playsetShuffleLabel(set.Shuffle), cache))
	}
	content := fmt.Sprintf("登録済み再生リスト（%d / %d ページ）\n%s", page, pages, strings.Join(lines, "\n"))
	return playsetReply(e, content)
}

func playPlayset(b *bot.Bot, data discord.SlashCommandInteractionData, e *handler.CommandEvent) error {
	startedAt := time.Now()
	set, err := b.Playsets.Get(e.User().ID, data.String("name"))
	if err != nil {
		return reply(e, playsetError(err))
	}
	channelID, message := playChannel(b, e)
	if message != "" {
		return reply(e, message)
	}
	if err := e.DeferCreateMessage(true); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(e.Ctx, 10*time.Minute)
	defer cancel()
	tracks, err := resolvePlayset(ctx, set.URLs, b.YtDlp.Resolve)
	if err != nil {
		index := sourceIndex(err)
		b.Log.Error("resolve playset failed", "user_id", e.User().ID, "source_index", index)
		if index > 0 {
			return deferredPlaysetSourceReply(e, fmt.Sprintf("再生リストの%d件目のURLを取得できませんでした。キューは変更していません。", index), set.URLs)
		}
		return deferredPlaysetSourceReply(e, "再生リスト内の曲を取得できませんでした。キューは変更していません。", set.URLs)
	}
	cacheErr := b.Playsets.SaveCache(e.User().ID, set.Name, set.URLs, tracks, startedAt)
	if cacheErr != nil {
		b.Log.Error("save playset cache", "user_id", e.User().ID, "source_count", len(set.URLs), "err", cacheErr)
	}
	if set.Shuffle {
		shuffleTracks(tracks)
	}
	if err := enqueueTracks(b, *e.GuildID(), e.User().ID, channelID, tracks); err != nil {
		return deferredPlaysetSourceReply(e, err.Error(), set.URLs)
	}
	messageText := fmt.Sprintf("再生リスト「%s」から %d 曲をキューに追加しました。", displayPlaysetName(set.Name), len(tracks))
	if cacheErr != nil {
		messageText += " 再生リストのキャッシュは更新できませんでした。"
	}
	return deferredPlaysetSourceReply(e, messageText, set.URLs)
}

func deferredPlaysetSourceReply(e *handler.CommandEvent, text string, urls []string) error {
	response := playsetSourceMessage(text, urls)
	_, err := e.UpdateInteractionResponse(discord.MessageUpdate{
		Content:         &response.Content,
		Files:           response.Files,
		Flags:           ptr(discord.MessageFlagSuppressEmbeds),
		AllowedMentions: response.AllowedMentions,
	})
	return err
}

func queryPlayset(b *bot.Bot, data discord.SlashCommandInteractionData, e *handler.CommandEvent) error {
	set, err := b.Playsets.Get(e.User().ID, data.String("name"))
	if err != nil {
		return reply(e, playsetError(err))
	}
	cache := "未取得"
	if !set.CachedAt.IsZero() {
		cache = fmt.Sprintf("%d 曲（<t:%d:f>）", len(set.Tracks), set.CachedAt.Unix())
	}
	text := fmt.Sprintf("再生リスト「%s」\nシャッフル %s\n最終取得 %s", displayPlaysetName(set.Name), playsetShuffleLabel(set.Shuffle), cache)
	return e.CreateMessage(playsetSourceMessage(text, set.URLs))
}

func playsetShuffleLabel(shuffle bool) string {
	if shuffle {
		return "ON"
	}
	return "OFF"
}

// Use masked text links for stored sources. Retain links beyond the message
// limit in an attachment to the same private response.
func playsetSourceMessage(text string, urls []string) discord.MessageCreate {
	const overflowNotice = "\n残りの登録元は添付の playset-links.md にあります。"
	response := discord.MessageCreate{
		Content:         text,
		Flags:           discord.MessageFlagEphemeral | discord.MessageFlagSuppressEmbeds,
		AllowedMentions: noMentions,
	}
	var overflow strings.Builder
	escapeAngles := strings.NewReplacer("<", "%3C", ">", "%3E")
	for i, sourceURL := range urls {
		sourceURL = escapeAngles.Replace(sourceURL)
		link := fmt.Sprintf("[登録元 %d](%s)", i+1, sourceURL)
		if strings.ContainsAny(sourceURL, "()\\") {
			// Angle-bracket autolinks keep parentheses in signed URLs intact.
			link = fmt.Sprintf("登録元 %d <%s>", i+1, sourceURL)
		}
		if overflow.Len() == 0 && len(response.Content)+len(link)+1+len(overflowNotice) <= playsetMessageLimit {
			response.Content += "\n" + link
		} else {
			overflow.WriteString(link + "\n")
		}
	}
	if overflow.Len() > 0 {
		response.Content += overflowNotice
		response.Files = []*discord.File{discord.NewFile("playset-links.md", "再生リストの登録元", strings.NewReader(overflow.String()))}
	}
	return response
}

func playsetURLs(values ...string) ([]string, error) {
	urls := make([]string, 0, len(values))
	for _, value := range values {
		for _, candidate := range strings.Fields(value) {
			parsed, err := url.Parse(candidate)
			if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
				return nil, errors.New("URL は http:// または https:// から始まる形式で入力してください。")
			}
			urls = append(urls, candidate)
		}
	}
	if len(urls) == 0 {
		return nil, errors.New("URLを1件以上入力してください。")
	}
	return urls, nil
}

func parsePlaysetBool(value string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "true":
		return true, true
	case "false":
		return false, true
	default:
		return false, false
	}
}

func playsetError(err error) string {
	switch {
	case errors.Is(err, playset.ErrNotFound):
		return "再生リストが見つかりません。"
	case errors.Is(err, playset.ErrExists):
		return "同じ名前の再生リストがすでにあります。"
	case errors.Is(err, playset.ErrInvalidName):
		return "再生リスト名を確認してください。"
	default:
		return "再生リストの保存に失敗しました。"
	}
}

func playsetReply(e *handler.CommandEvent, content string) error {
	return e.CreateMessage(discord.MessageCreate{
		Content:         content,
		Flags:           discord.MessageFlagEphemeral | discord.MessageFlagSuppressEmbeds,
		AllowedMentions: noMentions,
	})
}

func displayPlaysetName(name string) string {
	return strings.NewReplacer(
		"\r", " ", "\n", " ", "\\", "\\\\", "[", "\\[", "]", "\\]", "(", "\\(", ")", "\\)",
		"*", "\\*", "_", "\\_", "~", "\\~", "`", "\\`", "|", "\\|", "<", "\\<", ">", "\\>",
	).Replace(strings.TrimSpace(name))
}

type playsetResolveError struct {
	index int
	err   error
}

func (e playsetResolveError) Error() string {
	return fmt.Sprintf("source %d: %v", e.index, e.err)
}

func (e playsetResolveError) Unwrap() error {
	return e.err
}

func (e playsetResolveError) SourceIndex() int {
	return e.index
}

func resolvePlayset(
	ctx context.Context,
	urls []string,
	resolve func(context.Context, string) ([]audio.Track, error),
) ([]audio.Track, error) {
	if len(urls) == 0 {
		return nil, errors.New("empty playset")
	}
	var tracks []audio.Track
	for index, sourceURL := range urls {
		if err := ctx.Err(); err != nil {
			return nil, playsetResolveError{index: index + 1, err: err}
		}
		resolved, err := resolve(ctx, sourceURL)
		if err != nil {
			return nil, playsetResolveError{index: index + 1, err: err}
		}
		tracks = append(tracks, resolved...)
	}
	if len(tracks) == 0 {
		return nil, audio.ErrNoTracks
	}
	return tracks, nil
}

func sourceIndex(err error) int {
	var sourceErr interface{ SourceIndex() int }
	if errors.As(err, &sourceErr) {
		return sourceErr.SourceIndex()
	}
	var index int
	_, _ = fmt.Sscanf(err.Error(), "source %d:", &index)
	return index
}
