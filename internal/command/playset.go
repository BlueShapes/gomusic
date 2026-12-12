package command

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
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
	sourceName := discord.ApplicationCommandOptionString{
		Name: "name", Description: "再生リスト名", DescriptionLocalizations: playsetEnglishDescriptions("Playset name"),
		Required: true, MaxLength: ptr(64),
	}
	query := discord.ApplicationCommandOptionSubCommand{
		Name: "query", Description: "登録元の番号とリンク、再生リストの設定を表示します",
		DescriptionLocalizations: playsetEnglishDescriptions("Show source numbers, links, and playset settings"),
		Options:                  []discord.ApplicationCommandOption{sourceName},
	}
	show := query
	show.Name = "show"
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
			Name: "add", Description: "再生リストに URL を1件追加します",
			DescriptionLocalizations: playsetEnglishDescriptions("Add one URL to a playset"),
			Options: []discord.ApplicationCommandOption{
				sourceName,
				discord.ApplicationCommandOptionString{
					Name: "url", Description: "追加する曲や再生リストの URL",
					DescriptionLocalizations: playsetEnglishDescriptions("URL of the track or playlist to add"),
					Required:                 true, MaxLength: ptr(6000),
				},
			},
		},
		discord.ApplicationCommandOptionSubCommand{
			Name: "remove", Description: "再生リストから登録元を1件取り除きます",
			DescriptionLocalizations: playsetEnglishDescriptions("Remove one source from a playset"),
			Options: []discord.ApplicationCommandOption{
				sourceName,
				discord.ApplicationCommandOptionString{
					Name: "target", Description: "query に表示される番号、または登録時の URL",
					DescriptionLocalizations: playsetEnglishDescriptions("Source number shown by query, or the original URL"),
					Required:                 true, MaxLength: ptr(6000),
				},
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
		query,
		show,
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
		case "add":
			return addPlaysetSource(b, data, e)
		case "remove":
			return removePlaysetSource(b, data, e)
		case "delete":
			return deletePlayset(b, data, e)
		case "play":
			return playPlayset(b, data, e)
		case "query", "show":
			return queryPlayset(b, data, e)
		case "list":
			return listPlaysets(b, data, e)
		default:
			return reply(e, "サブコマンドが不正です。")
		}
	}
}

func addPlaysetSource(b *bot.Bot, data discord.SlashCommandInteractionData, e *handler.CommandEvent) error {
	locale := e.Locale()
	urls, err := playsetURLs(data.String("url"))
	if err != nil || len(urls) != 1 {
		return playsetReply(e, playsetCopy(locale, "追加する URL を1件入力してください。", "Enter one track or playlist URL."))
	}
	name := data.String("name")
	source, err := b.Playsets.AddURL(e.User().ID, name, urls[0])
	if err != nil {
		return playsetReply(e, playsetSourceError(locale, err))
	}
	text := fmt.Sprintf(playsetCopy(locale, "再生リスト「%s」に追加しました。", "Added to playset “%s”."), displayPlaysetName(name))
	return e.CreateMessage(playsetSourceMessage(locale, text, []playset.Source{source}))
}

func removePlaysetSource(b *bot.Bot, data discord.SlashCommandInteractionData, e *handler.CommandEvent) error {
	locale := e.Locale()
	target := strings.TrimSpace(data.String("target"))
	number, err := strconv.Atoi(strings.TrimPrefix(target, "#"))
	sourceURL := ""
	if err != nil || number <= 0 {
		urls, err := playsetURLs(target)
		if err != nil || len(urls) != 1 {
			return playsetReply(e, playsetCopy(locale,
				"`/ps query` に表示される番号か、登録時の URL を1件入力してください。",
				"Enter a source number from `/ps query` or one original URL."))
		}
		number, sourceURL = 0, urls[0]
	}
	name := data.String("name")
	source, err := b.Playsets.RemoveURL(e.User().ID, name, number, sourceURL)
	if err != nil {
		return playsetReply(e, playsetSourceError(locale, err))
	}
	text := fmt.Sprintf(playsetCopy(locale, "再生リスト「%s」から取り除きました。", "Removed from playset “%s”."), displayPlaysetName(name))
	return e.CreateMessage(playsetSourceMessage(locale, text, []playset.Source{source}))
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
	sources := set.Sources()
	if len(sources) == 0 {
		return playsetReply(e, playsetCopy(e.Locale(),
			"登録元がありません。`/ps add` で URL を追加してください。",
			"This playset is empty. Add a URL with `/ps add`."))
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
		if index > 0 && index <= len(sources) {
			return deferredPlaysetSourceReply(e, fmt.Sprintf("登録元 %d から曲を取得できませんでした。", sources[index-1].Number), sources)
		}
		return deferredPlaysetSourceReply(e, "再生リスト内の曲を取得できませんでした。", sources)
	}
	cacheErr := b.Playsets.SaveCache(e.User().ID, set.Name, set.URLs, tracks, startedAt)
	if cacheErr != nil {
		b.Log.Error("save playset cache", "user_id", e.User().ID, "source_count", len(set.URLs), "err", cacheErr)
	}
	if set.Shuffle {
		shuffleTracks(tracks)
	}
	if err := enqueueTracks(b, *e.GuildID(), e.User().ID, channelID, tracks); err != nil {
		return deferredPlaysetSourceReply(e, err.Error(), sources)
	}
	messageText := fmt.Sprintf("再生リスト「%s」から %d 曲をキューに追加しました。", displayPlaysetName(set.Name), len(tracks))
	if cacheErr != nil {
		messageText += " 再生リストのキャッシュは更新できませんでした。"
	}
	return deferredPlaysetSourceReply(e, messageText, sources)
}

func deferredPlaysetSourceReply(e *handler.CommandEvent, text string, sources []playset.Source) error {
	response := playsetSourceMessage(e.Locale(), text, sources)
	_, err := e.UpdateInteractionResponse(discord.MessageUpdate{
		Content:         &response.Content,
		Files:           response.Files,
		Flags:           ptr(discord.MessageFlagSuppressEmbeds),
		AllowedMentions: response.AllowedMentions,
	})
	return err
}

func queryPlayset(b *bot.Bot, data discord.SlashCommandInteractionData, e *handler.CommandEvent) error {
	locale := e.Locale()
	set, err := b.Playsets.Get(e.User().ID, data.String("name"))
	if err != nil {
		return playsetReply(e, playsetSourceError(locale, err))
	}
	cache := playsetCopy(locale, "未取得", "Not fetched")
	if !set.CachedAt.IsZero() {
		cache = fmt.Sprintf(playsetCopy(locale, "%d 曲（<t:%d:f>）", "%d tracks (<t:%d:f>)"), len(set.Tracks), set.CachedAt.Unix())
	}
	text := fmt.Sprintf(
		playsetCopy(locale, "再生リスト「%s」\nシャッフル %s\n最終取得 %s", "Playset “%s”\nShuffle %s\nLast fetched %s"),
		displayPlaysetName(set.Name), playsetShuffleLabel(set.Shuffle), cache,
	)
	sources := set.Sources()
	if len(sources) == 0 {
		text += playsetCopy(locale, "\n登録元がありません。`/ps add` で URL を追加できます。",
			"\nThis playset is empty. Add a URL with `/ps add`.")
	}
	return e.CreateMessage(playsetSourceMessage(locale, text, sources))
}

func playsetShuffleLabel(shuffle bool) string {
	if shuffle {
		return "ON"
	}
	return "OFF"
}

// Use masked text links for stored sources. Retain links beyond the message
// limit in an attachment to the same private response.
func playsetSourceMessage(locale discord.Locale, text string, sources []playset.Source) discord.MessageCreate {
	overflowNotice := playsetCopy(locale, "\n残りの登録元は添付の playset-links.md にあります。",
		"\nThe remaining sources are in the attached playset-links.md.")
	response := discord.MessageCreate{
		Content:         text,
		Flags:           discord.MessageFlagEphemeral | discord.MessageFlagSuppressEmbeds,
		AllowedMentions: noMentions,
	}
	var overflow strings.Builder
	escapeAngles := strings.NewReplacer("<", "%3C", ">", "%3E")
	for _, source := range sources {
		sourceURL := escapeAngles.Replace(source.URL)
		label := fmt.Sprintf(playsetCopy(locale, "登録元 %d", "Source %d"), source.Number)
		link := fmt.Sprintf("[%s](%s)", label, sourceURL)
		if strings.ContainsAny(sourceURL, "()\\") {
			// Angle-bracket autolinks keep parentheses in signed URLs intact.
			link = fmt.Sprintf("%s <%s>", label, sourceURL)
		}
		if overflow.Len() == 0 && len(response.Content)+len(link)+1+len(overflowNotice) <= playsetMessageLimit {
			response.Content += "\n" + link
		} else {
			overflow.WriteString(link + "\n")
		}
	}
	if overflow.Len() > 0 {
		response.Content += overflowNotice
		response.Files = []*discord.File{discord.NewFile("playset-links.md",
			playsetCopy(locale, "再生リストの登録元", "Playset sources"), strings.NewReader(overflow.String()))}
	}
	return response
}

func playsetSourceError(locale discord.Locale, err error) string {
	switch {
	case errors.Is(err, playset.ErrSourceNotFound):
		return playsetCopy(locale, "指定した登録元が見つかりません。`/ps query` で確認できます。",
			"Source not found. Check the playset with `/ps query`.")
	case errors.Is(err, playset.ErrSourceAmbiguous):
		return playsetCopy(locale, "同じ URL が複数あります。`/ps query` に表示される番号で指定してください。",
			"That URL appears more than once. Use a source number from `/ps query`.")
	case errors.Is(err, playset.ErrNotFound):
		return playsetCopy(locale, "再生リストが見つかりません。", "Playset not found.")
	case errors.Is(err, playset.ErrInvalidName):
		return playsetCopy(locale, "再生リスト名を確認してください。", "Check the playset name.")
	default:
		return playsetCopy(locale, "再生リストを読み書きできませんでした。", "Could not access the playset.")
	}
}

func playsetEnglishDescriptions(text string) map[discord.Locale]string {
	return map[discord.Locale]string{discord.LocaleEnglishUS: text, discord.LocaleEnglishGB: text}
}

func playsetCopy(locale discord.Locale, ja, en string) string {
	if locale == discord.LocaleEnglishUS || locale == discord.LocaleEnglishGB {
		return en
	}
	return ja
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
