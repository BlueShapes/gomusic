package command

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/handler"
	"github.com/disgoorg/snowflake/v2"

	"github.com/blueshapes/gomusic/internal/audio"
	"github.com/blueshapes/gomusic/internal/bot"
)

const queuePageSize = 10

func handleQueue(b *bot.Bot) handler.SlashCommandHandler {
	return func(data discord.SlashCommandInteractionData, e *handler.CommandEvent) error {
		p, err := activePlayer(b, e)
		if err != nil {
			return activePlayerError(err)
		}
		items := p.Queue()
		if len(items) == 0 {
			return reply(e, "キューは空です。")
		}

		page, _ := data.OptInt("page")
		page = max(page, 1)
		if page > queuePageCount(items) {
			return reply(e, "ページ数が範囲外です。")
		}
		return e.CreateMessage(renderQueuePage(items, page, e.User().ID))
	}
}

func handleQueuePage(b *bot.Bot) handler.ButtonComponentHandler {
	return func(_ discord.ButtonInteractionData, e *handler.ComponentEvent) error {
		reject := func(message string) error {
			return e.CreateMessage(discord.MessageCreate{Content: message, Flags: discord.MessageFlagEphemeral})
		}
		guildID := e.GuildID()
		if guildID == nil {
			return reject("DMでは使えません。")
		}
		userID := e.User().ID
		if userID.String() != e.Vars["owner"] {
			return reject("ページをめくれるのは /queue を実行したユーザーだけです。")
		}
		page, err := strconv.Atoi(e.Vars["page"])
		if err != nil || page < 1 {
			return reject("ページ数が不正です。")
		}
		p, message := playerInVoice(b, *guildID, userID)
		if message != "" {
			return reject(message)
		}

		view := renderQueuePage(p.Queue(), page, userID)
		return e.UpdateMessage(discord.MessageUpdate{
			Content:         &view.Content,
			Embeds:          &view.Embeds,
			Components:      &view.Components,
			AllowedMentions: noMentions,
		})
	}
}

func queuePageCount(items []audio.Track) int {
	return (len(items) + queuePageSize - 1) / queuePageSize
}

func renderQueuePage(items []audio.Track, page int, owner snowflake.ID) discord.MessageCreate {
	if len(items) == 0 {
		return discord.MessageCreate{
			Content:    "キューは空です。",
			Embeds:     []discord.Embed{},
			Components: []discord.LayoutComponent{},
		}
	}
	pages := queuePageCount(items)
	// The queue may have shrunk since the original message was sent.
	page = min(max(page, 1), pages)
	start := (page - 1) * queuePageSize
	end := min(start+queuePageSize, len(items))
	lines := make([]string, 0, end-start)
	for i, item := range items[start:end] {
		lines = append(lines, fmt.Sprintf("%d: %.80s", start+i+1, item.Title))
	}
	button := func(label string, target int, disabled bool) discord.ButtonComponent {
		return discord.NewSecondaryButton(label, fmt.Sprintf("/queue/%s/%d", owner, target)).WithDisabled(disabled)
	}
	return discord.MessageCreate{
		AllowedMentions: noMentions,
		Embeds: []discord.Embed{{
			Title:       fmt.Sprintf("キューリスト（%d / %d ページ）", page, pages),
			Description: strings.Join(lines, "\n"),
			Footer:      &discord.EmbedFooter{Text: fmt.Sprintf("待機中 %d 曲", len(items))},
		}},
		Components: []discord.LayoutComponent{
			discord.NewActionRow(button("前へ", page-1, page == 1), button("次へ", page+1, page == pages)),
		},
	}
}
