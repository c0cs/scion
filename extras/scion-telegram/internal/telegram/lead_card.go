// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package telegram

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
)

// A personal assistant agent has no right to start agents. It sends its human
// a message "LEAD <project>\n<task>"; the main bot shows the human a card with
// the task and the buttons, and only the human's press starts a lead agent,
// in the human's name.

const (
	// leadCardTemplatesEnv lists the agent templates (comma separated) whose
	// "LEAD" messages become a card. Empty: the feature is off.
	leadCardTemplatesEnv = "SCION_TELEGRAM_LEAD_CARD_TEMPLATES"

	leadCardPrefix = "leadcard:"
	leadCardMaxLen = 4096 // Telegram message limit, UTF-16 units
)

func (h *CommandHandler) leadCardSpec() string {
	if h.leadCardTemplates != "" {
		return h.leadCardTemplates
	}
	return os.Getenv(leadCardTemplatesEnv)
}

func leadCardAllowed(spec, template string) bool {
	if template == "" {
		return false
	}
	for _, t := range strings.Split(spec, ",") {
		if strings.TrimSpace(t) == template {
			return true
		}
	}
	return false
}

// leadCardRequest parses "LEAD <project-slug>\n<task>".
func leadCardRequest(text string) (project, task string, ok bool) {
	first, rest, found := strings.Cut(text, "\n")
	project, isLead := strings.CutPrefix(first, "LEAD ")
	if !found || !isLead || project == "" {
		return "", "", false
	}
	for _, r := range project {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '_' && r != '.' {
			return "", "", false
		}
	}
	task = strings.TrimSpace(rest)
	return project, task, task != ""
}

// leadCardHiddenRune returns an invisible or direction-changing character of s
// (or a broken byte), which the card must not carry.
func leadCardHiddenRune(s string) (rune, bool) {
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t':
		case r == utf8.RuneError, unicode.In(r, unicode.Cc, unicode.Cf, unicode.Co, unicode.Cs, unicode.Zl, unicode.Zp),
			r == 0x115F, r == 0x1160, r == 0x3164, r == 0xFFA0:
			return r, true
		}
	}
	return 0, false
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}

// leadCardText is what the human sees, built by the bot; the task is verbatim.
func leadCardText(asker, project, task, footer string) string {
	return fmt.Sprintf("Агент %s просит запустить лид-агента.\nПроект: %s\n\n----- начало задачи (дословно) -----\n%s\n----- конец задачи -----\n\n%s", asker, project, task, footer)
}

const leadCardAsk = "Запуск произойдёт только по вашему нажатию."

func (h *CommandHandler) toAgent(projectID, agentSlug string, mapping *TelegramUserMapping, text string) {
	if h.tellAgent != nil {
		h.tellAgent(projectID, agentSlug, mapping, text)
	}
}

// offerLeadCard checks the request as the human and shows the card in the
// human's own private chat. The caller has already checked the sender, the
// template and the read access.
func (h *CommandHandler) offerLeadCard(ctx context.Context, mapping *TelegramUserMapping, chatID int64, askerProject, asker, project, task string) {
	fail := func(human string) {
		h.reply(chatID, human+" Ничего не запущено.")
		h.toAgent(askerProject, asker, mapping, "[бот] Карточка не показана: "+human+" Ничего не запущено.")
	}
	mode, spec := h.modeAndLeadSpec()
	principal := linkedUserPrincipal(mapping)
	if mode != modeMain || principal == "" {
		return
	}
	projects, err := h.hubClient.ListProjectsForUser(ctx, principal)
	if err != nil {
		h.log.Warn("Lead card: cannot list projects", "error", err)
		fail("Не удалось получить список ваших проектов.")
		return
	}
	var proj *ProjectOption
	for i := range projects {
		if projects[i].Slug == project {
			proj = &projects[i]
			break
		}
	}
	if proj == nil {
		fail(fmt.Sprintf("Проекта %s нет среди ваших.", project))
		return
	}
	def, _, ok := leadTemplateFor(spec, proj.Slug)
	if !ok {
		fail(fmt.Sprintf("У проекта %s нет лид-команды.", proj.Slug))
		return
	}
	claude, codex := def, ""
	buttons := []InlineKeyboardButton{{Text: "1. " + def}}
	if c, x, paired := templatePair(h.newChoice.pairSpec(), def); paired &&
		leadCardAllowed(strings.Join(leadTemplatesOf(spec, proj.Slug), ","), c) &&
		leadCardAllowed(strings.Join(leadTemplatesOf(spec, proj.Slug), ","), x) {
		claude, codex = c, x
		buttons = []InlineKeyboardButton{{Text: "1. Claude"}, {Text: "2. Codex"}}
	}
	if r, bad := leadCardHiddenRune(task); bad {
		fail(fmt.Sprintf("В тексте задачи есть скрытый или управляющий символ U+%04X.", r))
		return
	}
	text := leadCardText(asker, proj.Slug, task, leadCardAsk)
	if utf16Len(text) > leadCardMaxLen {
		fail("Задача слишком длинная для карточки (предел сообщения Telegram 4096).")
		return
	}
	tgID, err := strconv.ParseInt(mapping.TelegramUserID, 10, 64)
	if err != nil || tgID != chatID {
		return
	}
	id := h.newChoice.add(&pendingNewChoice{chatID: chatID, userID: tgID, projectID: proj.ID, projectSlug: proj.Slug,
		task: task, mode: modeMain, claude: claude, codex: codex,
		card: true, askerSlug: asker, askerProject: askerProject, pr: principal})
	for i := range buttons {
		buttons[i].CallbackData = leadCardPrefix + id + ":" + strconv.Itoa(i+1)
	}
	buttons = append(buttons, InlineKeyboardButton{Text: "Отмена", CallbackData: leadCardPrefix + id + ":0"})
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := h.api.SendMessageWithKeyboard(sctx, chatID, text, "", &InlineKeyboardMarkup{InlineKeyboard: [][]InlineKeyboardButton{buttons}}, 0); err != nil {
		h.log.Error("Failed to send lead card", "chat_id", chatID, "error", err)
		h.newChoice.take(id)
		h.toAgent(askerProject, asker, mapping, "[бот] Карточка не доставлена. Ничего не запущено.")
	}
}

// handleLeadCard handles a press of a leadcard:<id>:<0|1|2> button.
func (h *CommandHandler) handleLeadCard(ctx context.Context, cb *CallbackQuery) {
	answer := func(text string, alert bool) {
		if err := h.api.AnswerCallbackQuery(ctx, cb.ID, text, alert); err != nil {
			h.log.Error("Failed to answer callback query", "error", err)
		}
	}
	parts := strings.Split(strings.TrimPrefix(cb.Data, leadCardPrefix), ":")
	if len(parts) != 2 || cb.Message == nil || cb.From == nil || (parts[1] != "0" && parts[1] != "1" && parts[1] != "2") {
		answer("Карточка устарела.", false)
		return
	}
	p := h.newChoice.peek(parts[0])
	if p == nil || !p.card || cb.Message.Chat.ID != p.chatID {
		answer("Карточка устарела.", false)
		return
	}
	if cb.From.ID != p.userID {
		answer("Эта карточка адресована другому человеку.", true)
		return
	}
	if p = h.newChoice.take(parts[0]); p == nil {
		answer("Карточка устарела.", false)
		return
	}
	answer("", false)
	mapping, _ := h.store.GetUserMapping(ctx, strconv.FormatInt(cb.From.ID, 10))
	finish := func(result string) {
		text := leadCardText(p.askerSlug, p.projectSlug, p.task, result)
		if _, err := h.api.EditMessageText(ctx, p.chatID, cb.Message.MessageID, text, "", &InlineKeyboardMarkup{InlineKeyboard: [][]InlineKeyboardButton{}}); err != nil {
			h.log.Warn("Failed to edit lead card", "error", err)
		}
	}
	if parts[1] == "0" {
		finish("Отменено. Ничего не запущено.")
		h.toAgent(p.askerProject, p.askerSlug, mapping, "[бот] Человек отменил запуск лид-агента. Ничего не запущено.")
		return
	}
	template := p.claude
	if parts[1] == "2" {
		template = p.codex
	}
	failed := func(why string) {
		finish(why + " Ничего не запущено.")
		h.toAgent(p.askerProject, p.askerSlug, mapping, "[бот] Запуск лид-агента не удался: "+why)
	}
	// The config is checked again now; the template and broker come from it.
	curMode, curSpec := h.modeAndLeadSpec()
	var broker string
	var ok bool
	if curMode == modeMain && template != "" {
		_, broker, ok = leadTemplateNamed(curSpec, p.projectSlug, template)
	}
	if !ok {
		failed("Шаблон больше не разрешён для проекта.")
		return
	}
	creator, isCreator := h.hubClient.(AgentCreator)
	if !isCreator || linkedUserPrincipal(mapping) != p.pr {
		failed("Создание агента недоступно или ваша привязка изменилась.")
		return
	}
	name := fmt.Sprintf("lead-%s", strconv.FormatInt(time.Now().Unix(), 36))
	finish(fmt.Sprintf("Запускается: %s (шаблон %s).", name, template))
	h.toAgent(p.askerProject, p.askerSlug, mapping, fmt.Sprintf("[бот] Человек подтвердил: запускается лид-агент %s в проекте %s. Сбой создания бот покажет человеку.", name, p.projectSlug))
	cctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	h.createNewAgent(cctx, p.chatID, creator, mapping, p.pr, p.projectID, p.projectSlug, name, template, p.task, "full", broker)
}

// tryLeadCard handles an agent message to a user in the main bot. It returns
// true when the message was consumed (card shown or refusal sent) and false
// when it must go the ordinary way.
func (b *TelegramBrokerV2) tryLeadCard(ctx context.Context, g *configGen, store Store, hubClient HubClient, msg *messages.StructuredMessage, projectID, agentSlug string) bool {
	if b.mode != modeMain || g == nil || g.commands == nil || store == nil || msg == nil || agentSlug == "" ||
		msg.Type == messages.TypeStateChange || msg.Type == messages.TypeInputNeeded || msg.Type == messages.TypeSystem ||
		msg.Sender != "agent:"+agentSlug || !strings.HasPrefix(msg.Recipient, "user:") {
		return false
	}
	spec := g.commands.leadCardSpec()
	if spec == "" {
		return false
	}
	project, task, ok := leadCardRequest(msg.Msg)
	if !ok {
		return false
	}
	recipientVal := strings.TrimPrefix(msg.Recipient, "user:")
	var mapping *TelegramUserMapping
	var err error
	if strings.Contains(recipientVal, "@") {
		mapping, err = store.GetUserMappingByEmail(ctx, recipientVal)
	} else {
		mapping, err = store.GetUserMappingByScionUserID(ctx, recipientVal)
		if err == nil && mapping == nil {
			mapping, err = store.GetUserMappingByEmail(ctx, recipientVal)
		}
	}
	if err != nil || mapping == nil {
		return false
	}
	// The agent's template is asked as the human, not as the agent; unknown
	// or not listed: the message goes the ordinary way.
	tpl, known := b.agentTemplateAs(ctx, hubClient, projectID, linkedUserPrincipal(mapping), agentSlug)
	if !known || !leadCardAllowed(spec, tpl) {
		return false
	}
	if allowed, reason := b.recipientCanReadProject(ctx, hubClient, mapping, projectID); !allowed {
		b.logReadDenial("Dropping lead card", reason, projectID)
		return true
	}
	chatID, err := strconv.ParseInt(mapping.TelegramUserID, 10, 64)
	if err != nil || chatID <= 0 {
		return true
	}
	g.commands.offerLeadCard(ctx, mapping, chatID, projectID, agentSlug, project, task)
	return true
}

// tellAgentFromBot delivers a bot note about a card to the asking agent.
func (b *TelegramBrokerV2) tellAgentFromBot(projectID, agentSlug string, mapping *TelegramUserMapping, text string) {
	if mapping == nil {
		return
	}
	senderID := mapping.ScionUserID
	b.deliverInbound(projectkeys.AgentTopic(projectID, agentSlug), &messages.StructuredMessage{
		Version:   messages.Version,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Sender:    "user:" + mapping.ScionEmail,
		SenderID:  senderID,
		Recipient: "agent:" + agentSlug,
		Msg:       text,
		Type:      messages.TypeInstruction,
		Channel:   "telegram",
		Metadata:  map[string]string{"project_id": projectID},
	})
}
