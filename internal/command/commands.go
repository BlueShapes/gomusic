package command

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/disgo/handler/middleware"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/blueshapes/gomusic/internal/audio"
	"github.com/blueshapes/gomusic/internal/bot"
	"github.com/blueshapes/gomusic/internal/player"
	"github.com/blueshapes/gomusic/internal/util"
)

// cmd is one slash command plus its aliases (the Kotlin bot registered aliases
// as extra commands with the same handler).
type cmd struct {
	name        string
	description string
	aliases     []string
	options     []discord.ApplicationCommandOption
	handler     func(b *bot.Bot) handler.SlashCommandHandler
}

// registry returns the command table. It is a function rather than a package
// variable so a handler can list the table (help) without an init cycle.
func registry() []cmd {
	return []cmd{
		{
			name:        "play",
			description: "曲を再生します",
			aliases:     []string{"p"},
			options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{Name: "query", Description: "URL または検索語", Required: true},
				discord.ApplicationCommandOptionBool{Name: "select", Description: "検索結果から再生する曲を選びます"},
				discord.ApplicationCommandOptionBool{Name: "shuffle", Description: "追加する再生リストをシャッフルします"},
			},
			handler: handlePlay,
		},
		{
			name:        "playset",
			description: "自分の再生リストを保存・再生します",
			aliases:     []string{"ps"},
			options:     playsetOptions(),
			handler:     handlePlayset,
		},
		{
			name:        "pause",
			description: "再生を一時停止(または再開)します",
			handler:     handlePause,
		},
		{
			name:        "skip",
			description: "現在の曲をスキップします",
			handler:     handleSkip,
		},
		{
			name:        "nowplaying",
			description: "現在再生中の曲の情報を表示します",
			aliases:     []string{"np"},
			handler:     handleNowPlaying,
		},
		{
			name:        "queue",
			description: "キューを表示します",
			aliases:     []string{"q"},
			options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionInt{Name: "page", Description: "ページ番号", MinValue: ptr(1)},
			},
			handler: handleQueue,
		},
		{
			name:        "shuffle",
			description: "キューをシャッフルします",
			handler:     handleShuffle,
		},
		{
			name:        "clear",
			description: "キューを空にします",
			handler:     handleClear,
		},
		{
			name:        "loop",
			description: "ループの設定をします",
			options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{
					Name:        "type",
					Description: "ループの種類",
					Required:    true,
					Choices: []discord.ApplicationCommandOptionChoiceString{
						{Name: "off", Value: "off"},
						{Name: "queue", Value: "queue"},
					},
				},
			},
			handler: handleLoop,
		},
		{
			name:        "seek",
			description: "再生位置を移動します",
			options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionString{Name: "position", Description: "移動先 (例: 1:30)", Required: true},
			},
			handler: handleSeek,
		},
		{
			name:        "volume",
			description: "現在の音量を表示または変更します",
			options: []discord.ApplicationCommandOption{
				discord.ApplicationCommandOptionInt{Name: "percent", Description: "音量 (%) 0-200。省略すると現在値を表示", MinValue: ptr(0), MaxValue: ptr(200)},
			},
			handler: handleVolume,
		},
		{
			name:        "join",
			description: "VCに接続します",
			handler:     handleJoin,
		},
		{
			name:        "leave",
			description: "VCから切断します",
			aliases:     []string{"disconnect", "dc", "kick", "stop", "quit"},
			handler:     handleLeave,
		},
		{
			name:        "help",
			description: "ヘルプを表示します",
		},
		{
			name:        "ping",
			description: "疎通確認をします",
			handler: func(b *bot.Bot) handler.SlashCommandHandler {
				return func(_ discord.SlashCommandInteractionData, e *handler.CommandEvent) error {
					if err := e.CreateMessage(discord.MessageCreate{Content: "pong"}); err != nil {
						return err
					}
					b.Log.Info("Discord ping command responded")
					return nil
				}
			},
		},
	}
}

// Definitions expands the registry (including aliases) into slash commands.
func Definitions() []discord.ApplicationCommandCreate {
	var defs []discord.ApplicationCommandCreate
	for _, c := range registry() {
		for _, name := range c.allNames() {
			defs = append(defs, discord.SlashCommandCreate{
				Name:        name,
				Description: c.description,
				Options:     c.options,
			})
		}
	}
	return defs
}

func (c cmd) allNames() []string { return append([]string{c.name}, c.aliases...) }

// Sync applies the guild command definitions and returns their IDs by guild
// and command name. Guild command IDs are needed for clickable command mentions.
func Sync(ctx context.Context, b *bot.Bot) (map[snowflake.ID]map[string]snowflake.ID, error) {
	commandIDs := make(map[snowflake.ID]map[string]snowflake.ID)
	definitions := Definitions()
	for _, guildID := range b.GuildIDs() {
		commands, err := b.Client.Rest.SetGuildCommands(b.Client.ApplicationID, guildID, definitions, rest.WithCtx(ctx))
		if err != nil {
			return nil, fmt.Errorf("sync commands for guild %s: %w", guildID, err)
		}

		idsByName := make(map[string]snowflake.ID, len(commands))
		for _, applicationCommand := range commands {
			if slashCommand, ok := applicationCommand.(discord.SlashCommand); ok {
				idsByName[slashCommand.Name()] = slashCommand.ID()
			}
		}
		commandIDs[guildID] = idsByName
	}
	return commandIDs, nil
}

// Register wires the routes and returns the listener to hand to the bot.
func Register(b *bot.Bot, commandIDs map[snowflake.ID]map[string]snowflake.ID) *handler.Mux {
	r := handler.New()
	// disgo dispatches gateway events synchronously: without this, a handler
	// that waits on the voice connection (conn.Open waits for VOICE_STATE_UPDATE
	// / VOICE_SERVER_UPDATE) would block the very events it is waiting for.
	r.Use(middleware.Go)

	for _, c := range registry() {
		var h handler.SlashCommandHandler
		if c.name == "help" {
			h = handleHelp(commandIDs)
		} else {
			h = c.handler(b)
		}
		for _, name := range c.allNames() {
			path := "/" + name
			hasSubcommands := false
			for _, option := range c.options {
				if subcommand, ok := option.(discord.ApplicationCommandOptionSubCommand); ok {
					r.SlashCommand(path+"/"+subcommand.Name, h)
					hasSubcommands = true
				}
			}
			if !hasSubcommands {
				r.SlashCommand(path, h)
			}
		}
	}
	r.Component("/play/{token}", handlePlaySelect(b))
	r.ButtonComponent("/queue/{owner}/{page}", handleQueuePage(b))
	return r
}

func handlePlay(b *bot.Bot) handler.SlashCommandHandler {
	return func(data discord.SlashCommandInteractionData, e *handler.CommandEvent) error {
		channelID, message := playChannel(b, e)
		if message != "" {
			return reply(e, message)
		}
		guildID := *e.GuildID()

		query, shuffle := parsePlayQuery(data.String("query"), data.Bool("shuffle"))
		if query == "" {
			return reply(e, "URL または検索語を入力してください。")
		}
		isURL := audio.IsURL(query)
		choose := !isURL && data.Bool("select")
		// Acknowledge before the lookup. Only the selection menu is private.
		if err := e.DeferCreateMessage(choose); err != nil {
			return err
		}

		ctx, cancel := context.WithTimeout(e.Ctx, 60*time.Second)
		defer cancel()

		var (
			tracks []audio.Track
			err    error
		)
		if isURL {
			tracks, err = b.YtDlp.Resolve(ctx, query)
		} else {
			limit := 1
			if choose {
				limit = searchResults
			}
			tracks, err = b.YtDlp.Search(ctx, query, limit)
		}
		if errors.Is(err, audio.ErrNoTracks) || err == nil && len(tracks) == 0 {
			return deferredReply(e, "曲が見つかりませんでした。")
		}
		if err != nil {
			b.Log.Error("resolve failed", "query", query, "err", err)
			return deferredReply(e, "曲の取得に失敗しました。")
		}

		if choose {
			if err := validatePlayChannel(b, guildID, e.User().ID, channelID); err != nil {
				return deferredReply(e, err.Error())
			}
			return sendSearchMenu(e, channelID, e.User().ID, tracks)
		}
		if shuffle && isURL {
			shuffleTracks(tracks)
		}
		if err := enqueueTracks(b, guildID, e.User().ID, channelID, tracks); err != nil {
			return deferredReply(e, err.Error())
		}
		if len(tracks) == 1 {
			return deferredReply(e, fmt.Sprintf("`%s` をキューに追加しました。", tracks[0].Title))
		}
		return deferredReply(e, fmt.Sprintf("%d曲をキューに追加しました。", len(tracks)))
	}
}

func parsePlayQuery(query string, shuffle bool) (string, bool) {
	query = strings.TrimSpace(query)
	fields := strings.Fields(query)
	if len(fields) == 2 && audio.IsURL(fields[0]) && strings.EqualFold(fields[1], "shuffle") {
		return fields[0], true
	}
	return query, shuffle
}

func shuffleTracks(tracks []audio.Track) {
	rand.Shuffle(len(tracks), func(i, j int) {
		tracks[i], tracks[j] = tracks[j], tracks[i]
	})
}

func playChannel(b *bot.Bot, e *handler.CommandEvent) (snowflake.ID, string) {
	guildID := e.GuildID()
	if guildID == nil {
		return 0, "DMでは使えません。"
	}
	channelID, ok := userVoiceChannel(b, e, *guildID)
	if !ok {
		return 0, "先にVCに接続してください。"
	}
	if cur := reservedChannel(b, *guildID); cur != 0 && cur != channelID {
		return 0, "ボットの接続しているVCに接続していないようです。"
	}
	return channelID, ""
}

func enqueueTracks(b *bot.Bot, guildID, userID, channelID snowflake.ID, tracks []audio.Track) error {
	if err := validatePlayChannel(b, guildID, userID, channelID); err != nil {
		return err
	}
	if !b.Players.GetOrCreate(guildID).Enqueue(channelID, tracks...) {
		return errors.New("ボットの接続しているVCに接続していないようです。")
	}
	return nil
}

func handlePause(b *bot.Bot) handler.SlashCommandHandler {
	return func(_ discord.SlashCommandInteractionData, e *handler.CommandEvent) error {
		p, err := activePlayer(b, e)
		if err != nil {
			return activePlayerError(err)
		}
		if _, ok := p.Current(); !ok {
			return reply(e, "何も再生していません。")
		}
		if p.TogglePause() {
			return e.CreateMessage(discord.MessageCreate{Content: "一時停止しました。"})
		}
		return e.CreateMessage(discord.MessageCreate{Content: "再生を再開します。"})
	}
}

func handleSkip(b *bot.Bot) handler.SlashCommandHandler {
	return func(_ discord.SlashCommandInteractionData, e *handler.CommandEvent) error {
		p, err := activePlayer(b, e)
		if err != nil {
			return activePlayerError(err)
		}
		if _, ok := p.Current(); !ok {
			return reply(e, "何も再生していません。")
		}
		if !p.Skip() {
			return reply(e, "何も再生していません。")
		}
		return e.CreateMessage(discord.MessageCreate{Content: "スキップしました。"})
	}
}

func handleNowPlaying(b *bot.Bot) handler.SlashCommandHandler {
	return func(_ discord.SlashCommandInteractionData, e *handler.CommandEvent) error {
		p, err := activePlayer(b, e)
		if err != nil {
			return activePlayerError(err)
		}
		track, ok := p.Current()
		if !ok {
			return reply(e, "何も再生していません。")
		}
		if p.Paused() {
			track.Title += " (一時停止中)"
		}

		pos := p.Position()
		embed := discord.Embed{
			Title:       "再生中の曲",
			Description: "```" + track.Title + "```",
			Fields:      []discord.EmbedField{{Name: "アップロード者", Value: track.Uploader}},
		}
		if track.Live {
			embed.Title += " 🔴 ライブ配信"
			embed.Fields = append(embed.Fields, discord.EmbedField{
				Name:  "経過時間",
				Value: util.HMS(pos),
			})
		} else {
			embed.Fields = append(embed.Fields, discord.EmbedField{
				Name: "再生時間",
				Value: fmt.Sprintf("%s\n%s / %s",
					util.ProgressBar(pos, track.Duration, 20),
					util.HMS(pos), util.HMS(track.Duration)),
			})
		}
		if next, ok := p.Next(); ok {
			embed.Fields = append(embed.Fields, discord.EmbedField{Name: "次の曲", Value: next.Title})
		}
		return e.CreateMessage(discord.MessageCreate{Embeds: []discord.Embed{embed}})
	}
}

func handleShuffle(b *bot.Bot) handler.SlashCommandHandler {
	return func(_ discord.SlashCommandInteractionData, e *handler.CommandEvent) error {
		p, err := activePlayer(b, e)
		if err != nil {
			return activePlayerError(err)
		}
		p.Shuffle()
		return e.CreateMessage(discord.MessageCreate{Content: "キューをシャッフルしました。"})
	}
}

func handleClear(b *bot.Bot) handler.SlashCommandHandler {
	return func(_ discord.SlashCommandInteractionData, e *handler.CommandEvent) error {
		p, err := activePlayer(b, e)
		if err != nil {
			return activePlayerError(err)
		}
		p.Clear()
		return e.CreateMessage(discord.MessageCreate{Content: "キューを空にしました。"})
	}
}

func handleLoop(b *bot.Bot) handler.SlashCommandHandler {
	return func(data discord.SlashCommandInteractionData, e *handler.CommandEvent) error {
		p, err := activePlayer(b, e)
		if err != nil {
			return activePlayerError(err)
		}
		switch data.String("type") {
		case "off":
			p.SetLoop(player.LoopOff)
			return e.CreateMessage(discord.MessageCreate{Content: "ループを無効にしました。"})
		case "queue":
			p.SetLoop(player.LoopQueue)
			return e.CreateMessage(discord.MessageCreate{Content: "キューのループを有効にしました。"})
		default:
			return reply(e, "ループの種類が不正です。")
		}
	}
}

func handleSeek(b *bot.Bot) handler.SlashCommandHandler {
	return func(data discord.SlashCommandInteractionData, e *handler.CommandEvent) error {
		p, err := activePlayer(b, e)
		if err != nil {
			return activePlayerError(err)
		}
		track, ok := p.Current()
		if !ok {
			return reply(e, "何も再生していません。")
		}
		if track.Live {
			return reply(e, "ライブ配信ではシークできません。")
		}

		pos, err := util.ParsePosition(data.String("position"))
		if err != nil {
			return reply(e, "位置の指定が不正です（例: 1:30）")
		}
		if track.Duration > 0 && pos >= track.Duration {
			return reply(e, fmt.Sprintf("曲の長さ (%s) を超えています。", util.HMS(track.Duration)))
		}
		if err := p.Seek(pos); err != nil {
			b.Log.Error("seek failed", "err", err)
			return reply(e, "シークに失敗しました。")
		}
		return e.CreateMessage(discord.MessageCreate{Content: fmt.Sprintf("%s に移動しました。", util.HMS(pos))})
	}
}

func handleVolume(b *bot.Bot) handler.SlashCommandHandler {
	return func(data discord.SlashCommandInteractionData, e *handler.CommandEvent) error {
		if _, err := activePlayer(b, e); err != nil {
			return activePlayerError(err)
		}
		guildID := *e.GuildID()
		message, err := volumeResponse(b.Players, guildID, data)
		if err != nil {
			b.Log.Error("save guild volume", "guild_id", guildID, "err", err)
			return reply(e, "音量の保存に失敗しました。")
		}
		return e.CreateMessage(discord.MessageCreate{Content: message})
	}
}

func volumeResponse(players *player.Manager, guildID snowflake.ID, data discord.SlashCommandInteractionData) (string, error) {
	if percent, provided := data.OptInt("percent"); provided {
		applied, err := players.SetVolume(guildID, percent)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("音量を %d%% にしました。", applied), nil
	}
	return fmt.Sprintf("現在の音量は %d%% です。", players.Volume(guildID)), nil
}

func handleJoin(b *bot.Bot) handler.SlashCommandHandler {
	return func(_ discord.SlashCommandInteractionData, e *handler.CommandEvent) error {
		guildID := e.GuildID()
		if guildID == nil {
			return reply(e, "DMでは使えません。")
		}
		// Connecting runs the DAVE handshake and can take seconds, which is
		// longer than the 3s window to acknowledge an interaction. Ack first.
		if err := e.DeferCreateMessage(true); err != nil {
			return err
		}

		channelID, ok := userVoiceChannel(b, e, *guildID)
		if !ok {
			return deferredReply(e, "先にVCに接続してください。")
		}
		if reserved := reservedChannel(b, *guildID); reserved != 0 && reserved != channelID {
			return deferredReply(e, "ボットの接続しているVCに接続していないようです。")
		}

		ctx, cancel := context.WithTimeout(e.Ctx, 40*time.Second)
		defer cancel()
		if _, err := b.Join(ctx, *guildID, channelID); err != nil {
			b.Log.Error("join failed", "guild_id", guildID, "err", err)
			return deferredReply(e, "接続に失敗しました: "+err.Error())
		}
		return deferredReply(e, fmt.Sprintf("`%s` に接続しました。", channelID))
	}
}

func handleLeave(b *bot.Bot) handler.SlashCommandHandler {
	return func(_ discord.SlashCommandInteractionData, e *handler.CommandEvent) error {
		guildID := e.GuildID()
		if guildID == nil {
			return reply(e, "DMでは使えません。")
		}
		channelID, ok := userVoiceChannel(b, e, *guildID)
		if !ok {
			return reply(e, "先にVCに接続してください。")
		}
		current := reservedChannel(b, *guildID)
		if current == 0 {
			return reply(e, "接続していません。")
		}
		if current != channelID {
			return reply(e, "ボットの接続しているVCに接続していないようです。")
		}
		if err := e.DeferCreateMessage(false); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(e.Ctx), 10*time.Second)
		defer cancel()
		if !b.LeaveChannel(ctx, *guildID, channelID) {
			return deferredReply(e, "接続先が変わったため、切断しませんでした。")
		}
		return deferredReply(e, "切断しました。")
	}
}

func handleHelp(commandIDs map[snowflake.ID]map[string]snowflake.ID) handler.SlashCommandHandler {
	return func(_ discord.SlashCommandInteractionData, e *handler.CommandEvent) error {
		reg := registry()
		lines := make([]string, 0, len(reg))
		guildID := e.GuildID()
		var idsByName map[string]snowflake.ID
		if guildID != nil {
			idsByName = commandIDs[*guildID]
		}
		for _, c := range reg {
			commandPath := c.name
			if c.name == "playset" {
				commandPath += " list"
			}
			mention := fmt.Sprintf("`/%s`", commandPath)
			if commandID, ok := idsByName[c.name]; ok {
				mention = discord.SlashCommandMention(commandID, commandPath)
			}
			lines = append(lines, fmt.Sprintf("%s: %s", mention, c.description))
		}
		return e.CreateMessage(discord.MessageCreate{Embeds: []discord.Embed{{
			Title: "コマンド一覧",
			Fields: []discord.EmbedField{
				{Name: "一般", Value: strings.Join(lines, "\n")},
			},
		}}})
	}
}

// activePlayer is the shared "you are in the bot's VC and it has a queue"
// check used by the playback commands.
func activePlayer(b *bot.Bot, e *handler.CommandEvent) (*player.Player, error) {
	guildID := e.GuildID()
	if guildID == nil {
		return nil, replyError(e, "DMでは使えません。")
	}
	p, message := playerInVoice(b, *guildID, e.User().ID)
	if message != "" {
		return nil, replyError(e, message)
	}
	return p, nil
}

func playerInVoice(b *bot.Bot, guildID, userID snowflake.ID) (*player.Player, string) {
	channelID, ok := cachedVoiceChannel(b, guildID, userID)
	if !ok {
		return nil, "先にVCに接続してください。"
	}
	p, ok := b.Players.Get(guildID)
	playerChannel := reservedChannel(b, guildID)
	if !ok || playerChannel == 0 {
		return nil, "現在、ボットはどのVCにも参加していません。"
	}
	if playerChannel != channelID {
		return nil, "ボットの接続しているVCに接続していないようです。"
	}
	return p, ""
}

func replyError(e *handler.CommandEvent, content string) error {
	if err := reply(e, content); err != nil {
		return err
	}
	return errInteractionHandled
}

func activePlayerError(err error) error {
	if errors.Is(err, errInteractionHandled) {
		return nil
	}
	return err
}

var errInteractionHandled = errors.New("interaction already answered")

func reservedChannel(b *bot.Bot, guildID snowflake.ID) snowflake.ID {
	if channelID := currentChannel(b, guildID); channelID != 0 {
		return channelID
	}
	if p, ok := b.Players.Get(guildID); ok {
		return p.ChannelID()
	}
	return 0
}

func validatePlayChannel(b *bot.Bot, guildID, userID, channelID snowflake.ID) error {
	voiceChannel, ok := cachedVoiceChannel(b, guildID, userID)
	if !ok || voiceChannel != channelID {
		return errors.New("先にVCに接続してください。")
	}
	if current := reservedChannel(b, guildID); current != 0 && current != channelID {
		return errors.New("ボットの接続しているVCに接続していないようです。")
	}
	return nil
}

// userVoiceChannel returns the caller's current voice channel.
func userVoiceChannel(b *bot.Bot, e *handler.CommandEvent, guildID snowflake.ID) (snowflake.ID, bool) {
	return cachedVoiceChannel(b, guildID, e.User().ID)
}

func cachedVoiceChannel(b *bot.Bot, guildID, userID snowflake.ID) (snowflake.ID, bool) {
	vs, ok := b.Client.Caches.VoiceState(guildID, userID)
	if !ok || vs.ChannelID == nil {
		b.Log.Debug("voice state missing from cache", "guild_id", guildID, "user_id", userID)
		return 0, false
	}
	return *vs.ChannelID, true
}

// currentChannel is the channel the bot's voice connection is in, if any.
func currentChannel(b *bot.Bot, guildID snowflake.ID) snowflake.ID {
	if ch := b.CurrentChannel(guildID); ch != nil {
		return *ch
	}
	return 0
}

func reply(e *handler.CommandEvent, content string) error {
	return e.CreateMessage(discord.MessageCreate{
		Content:         content,
		Flags:           discord.MessageFlagEphemeral,
		AllowedMentions: noMentions,
	})
}

// deferredReply edits the original response to a deferred command.
func deferredReply(e *handler.CommandEvent, content string) error {
	_, err := e.UpdateInteractionResponse(discord.MessageUpdate{
		Content:         &content,
		AllowedMentions: noMentions,
	})
	return err
}

var noMentions = &discord.AllowedMentions{
	Parse: []discord.AllowedMentionType{},
	Roles: []snowflake.ID{},
	Users: []snowflake.ID{},
}

func ptr[T any](v T) *T { return &v }
