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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The Hub publishes a message to a person on the user topic; the agent is in the sender.
const leadCardTopic = "scion.project.proj-1.user.scion-456.messages"

type leadCardEnv struct {
	b     *TelegramBrokerV2
	tg    *fakeTGServerV2
	hub   *creatingHub
	mu    sync.Mutex
	notes []string // texts delivered to the asking agent
}

func (e *leadCardEnv) agentNotes() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.notes...)
}

// newLeadCardEnv: the assistant lives in alpha (proj-1) with template
// assistant-tpl; the human also sees beta (proj-2), which has a lead pair.
func newLeadCardEnv(t *testing.T) *leadCardEnv {
	t.Helper()
	tg := newFakeTGServerV2(t)
	fake := newFakeHubClient()
	b := newTestBrokerV2WithHub(t, tg, fake)
	principal := linkTestUser(t, b.store, 456, "alice@example.com")
	fake.userProjects = map[string][]ProjectOption{principal: {{ID: "proj-1", Slug: "alpha"}, {ID: "proj-2", Slug: "beta"}}}
	fake.agents = map[string][]AgentInfo{"proj-1": {
		{Slug: "assistant", Template: "assistant-tpl", CreatedBy: "scion-456"},
		{Slug: "rogue", Template: "other-tpl", CreatedBy: "scion-456"},
		{Slug: "foreign", Template: "assistant-tpl", CreatedBy: "scion-999", OwnerID: "scion-999"},
		{Slug: "orphan", Template: "assistant-tpl"},
		{Slug: "co-owned", Template: "assistant-tpl", CreatedBy: "scion-999", OwnerID: "scion-456"}}}
	hub := &creatingHub{fakeHubClient: fake, created: make(chan creation, 1)}
	e := &leadCardEnv{b: b, tg: tg, hub: hub}
	b.hubClient = hub
	b.gen.hubClient = hub
	b.mode, b.leadTemplates = modeMain, "beta=lead-claude:claude-broker,beta=lead-codex:codex-broker,gamma=lead-x:gb"
	b.InboundHandler = func(_ string, m *messages.StructuredMessage) {
		e.mu.Lock()
		e.notes = append(e.notes, m.Msg)
		e.mu.Unlock()
	}
	c := NewCommandHandler(b.store, b.api, hub, "test_bot", b.log)
	c.mode, c.leadTemplates = modeMain, b.leadTemplates
	c.leadCardTemplates = "assistant-tpl, other-ok"
	c.newChoice.pairs = "lead-claude=lead-codex"
	c.tellAgent = b.tellAgentFromBot
	b.gen.commands = c
	return e
}

func leadMsg(text string) *messages.StructuredMessage {
	return &messages.StructuredMessage{
		Version: messages.Version, Timestamp: time.Now().Format(time.RFC3339Nano),
		Sender: "agent:assistant", SenderID: "a-1", Recipient: "user:alice@example.com", RecipientID: "scion-456", Msg: text, Type: messages.TypeChat,
	}
}

func (e *leadCardEnv) publish(t *testing.T, text string) {
	t.Helper()
	require.NoError(t, e.b.Publish(context.Background(), leadCardTopic, leadMsg(text)))
}

func (e *leadCardEnv) sent() []sendMessageWithKeyboardRequest { return e.tg.getSentMessages() }

func (e *leadCardEnv) press(t *testing.T, data string, from int64, chat int64) {
	t.Helper()
	e.b.handleCallbackQuery(context.Background(), e.b.gen, &CallbackQuery{ID: "cb", From: &TGUser{ID: from}, Data: data,
		Message: &TGMessage{MessageID: 9, Chat: TGChat{ID: chat, Type: "private"}}})
}

// card returns the only card sent so far.
func (e *leadCardEnv) card(t *testing.T) sendMessageWithKeyboardRequest {
	t.Helper()
	s := e.sent()
	require.Len(t, s, 1)
	require.NotNil(t, s[0].ReplyMarkup)
	return s[0]
}

func cardButton(m sendMessageWithKeyboardRequest, n int) string {
	return m.ReplyMarkup.InlineKeyboard[0][n].CallbackData
}

func TestLeadCard_ShowsExactTaskAndStartsOnPress(t *testing.T) {
	e := newLeadCardEnv(t)
	task := "Сделать *обзор* <b>x</b> [a](http://evil) `z`\nвторая строка"
	e.publish(t, "LEAD beta\n"+task)
	noCreation(t, e.hub)
	m := e.card(t)
	assert.Equal(t, int64(456), m.ChatID)
	assert.Empty(t, m.ParseMode, "no markup may hide or change the task")
	for _, l := range strings.Split(task, "\n") {
		assert.Contains(t, m.Text, "\n│ "+l+"\n")
	}
	assert.Contains(t, m.Text, "Ассистент assistant из проекта alpha")
	assert.Contains(t, m.Text, "Проект лида: beta")
	assert.Contains(t, m.Text, "полные права")
	assert.Contains(t, m.Text, "1. Claude = lead-claude; 2. Codex = lead-codex")
	btns := m.ReplyMarkup.InlineKeyboard[0]
	require.Len(t, btns, 3)
	assert.Equal(t, []string{"1. Claude", "2. Codex", "Отмена"}, []string{btns[0].Text, btns[1].Text, btns[2].Text})
	for _, b := range btns {
		assert.Less(t, len(b.CallbackData), 64)
	}

	e.press(t, btns[1].CallbackData, 456, 456)
	c := waitCreation(t, e.hub)
	assert.Equal(t, "user:alice@example.com", c.onBehalfOf)
	assert.Equal(t, "proj-2", c.projectID)
	assert.Equal(t, "lead-codex", c.req.Template)
	assert.Equal(t, "codex-broker", c.req.RuntimeBrokerID)
	assert.Equal(t, "full", c.req.AgentRole)
	assert.Equal(t, task, c.req.Task)
	assert.True(t, strings.HasPrefix(c.req.Name, "lead-"))
	ed := e.tg.getEditedTexts()
	require.Len(t, ed, 1)
	assert.Contains(t, ed[0].Text, "│ вторая строка")
	assert.Contains(t, ed[0].Text, "Запускается")
	assert.Empty(t, ed[0].ReplyMarkup.InlineKeyboard)
	assert.Empty(t, ed[0].ParseMode)
	require.Len(t, e.agentNotes(), 1)
	assert.Contains(t, e.agentNotes()[0], c.req.Name)
	assert.NotContains(t, e.agentNotes()[0], "assistant")
	assert.NotContains(t, e.agentNotes()[0], "beta")

	e.press(t, btns[1].CallbackData, 456, 456) // second press
	noCreation(t, e.hub)
}

func TestLeadCard_FeatureOffDeliversAsOrdinaryText(t *testing.T) {
	e := newLeadCardEnv(t)
	e.b.gen.commands.leadCardTemplates = ""
	t.Setenv(leadCardTemplatesEnv, "")
	e.publish(t, "LEAD beta\ndo it")
	s := e.sent()
	require.Len(t, s, 1)
	assert.Nil(t, s[0].ReplyMarkup)
	assert.Contains(t, s[0].Text, "LEAD beta")
	assert.Empty(t, e.hub.fakeHubClient.agentCalls(), "the agent list is not even asked")
}

func TestLeadCard_EnvSwitch(t *testing.T) {
	e := newLeadCardEnv(t)
	e.b.gen.commands.leadCardTemplates = ""
	t.Setenv(leadCardTemplatesEnv, "assistant-tpl")
	e.publish(t, "LEAD beta\ndo it")
	e.card(t)
}

func TestLeadCard_WrongAndUnknownTemplateGoOrdinary(t *testing.T) {
	for name, slug := range map[string]string{"not listed": "rogue", "unknown agent": "ghost"} {
		t.Run(name, func(t *testing.T) {
			e := newLeadCardEnv(t)
			m := leadMsg("LEAD beta\ndo it")
			m.Sender = "agent:" + slug
			require.NoError(t, e.b.Publish(context.Background(), leadCardTopic, m))
			for _, s := range e.sent() {
				assert.Nil(t, s.ReplyMarkup)
			}
			noCreation(t, e.hub)
		})
	}
}

func TestLeadCard_NotTriggers(t *testing.T) {
	for _, text := range []string{"lead beta\ndo it", "LEAD beta", "LEAD beta\n   ", "LEAD  beta\nx", "LEAD be ta\nx", "hi\nLEAD beta\nx", " LEAD beta\nx", "LEAD beta\r\nx"} {
		e := newLeadCardEnv(t)
		e.publish(t, text)
		for _, s := range e.sent() {
			assert.Nil(t, s.ReplyMarkup, text)
		}
	}
}

func TestLeadCard_SenderMustBeTheTopicAgent(t *testing.T) {
	e := newLeadCardEnv(t)
	m := leadMsg("LEAD beta\nx")
	m.Sender = "agent:rogue" // says it is someone else than the topic's agent
	require.NoError(t, e.b.Publish(context.Background(), "scion.project.proj-1.agent.assistant.messages", m))
	for _, s := range e.sent() {
		assert.Nil(t, s.ReplyMarkup)
	}
}

func TestLeadCard_GroupNeverGetsCard(t *testing.T) {
	e := newLeadCardEnv(t)
	m := leadMsg("LEAD beta\ndo it")
	m.Metadata = map[string]string{"telegram_chat_id": "-100777"}
	require.NoError(t, e.b.Publish(context.Background(), leadCardTopic, m))
	s := e.sent()
	require.Len(t, s, 1)
	assert.Equal(t, int64(456), s[0].ChatID)
	assert.NotNil(t, s[0].ReplyMarkup)
	// A group recipient is not a user: no card, whatever the text says.
	g := leadMsg("LEAD beta\ndo it")
	g.Recipient = "group:-100777"
	require.NoError(t, e.b.Publish(context.Background(), leadCardTopic, g))
	for _, x := range e.sent() {
		assert.Equal(t, int64(456), x.ChatID)
	}
	assert.Len(t, e.sent(), 1)
}

func TestLeadCard_LeadBotIgnoresTrigger(t *testing.T) {
	e := newLeadCardEnv(t)
	e.b.mode = modeLead
	e.publish(t, "LEAD beta\ndo it")
	for _, s := range e.sent() {
		assert.Nil(t, s.ReplyMarkup)
	}
	assert.Empty(t, e.hub.fakeHubClient.agentCalls())
}

func TestLeadCard_StrangerPressAndOwnerStillCan(t *testing.T) {
	e := newLeadCardEnv(t)
	e.publish(t, "LEAD beta\ndo it")
	data := cardButton(e.card(t), 0)
	e.press(t, data, 999, 456)
	noCreation(t, e.hub)
	e.tg.mu.Lock()
	require.Len(t, e.tg.answeredCallbacks, 1)
	assert.True(t, e.tg.answeredCallbacks[0].ShowAlert)
	e.tg.mu.Unlock()
	e.press(t, data, 456, 456)
	assert.Equal(t, "lead-claude", waitCreation(t, e.hub).req.Template)
}

func TestLeadCard_CardPressedInAnotherChatIsRefused(t *testing.T) {
	e := newLeadCardEnv(t)
	e.publish(t, "LEAD beta\ndo it")
	e.press(t, cardButton(e.card(t), 0), 456, -100500)
	noCreation(t, e.hub)
}

func TestLeadCard_Expiry(t *testing.T) {
	e := newLeadCardEnv(t)
	e.publish(t, "LEAD beta\ndo it")
	data := cardButton(e.card(t), 0)
	c := e.b.gen.commands
	c.newChoice.mu.Lock()
	for _, p := range c.newChoice.pending {
		p.created = time.Now().Add(-newChoiceTTL - time.Second)
	}
	c.newChoice.mu.Unlock()
	e.press(t, data, 456, 456)
	noCreation(t, e.hub)
	assert.Empty(t, e.tg.getEditedTexts())
}

func TestLeadCard_CancelCreatesNothing(t *testing.T) {
	e := newLeadCardEnv(t)
	e.publish(t, "LEAD beta\ndo it")
	data := cardButton(e.card(t), 2)
	e.press(t, data, 456, 456)
	noCreation(t, e.hub)
	ed := e.tg.getEditedTexts()
	require.Len(t, ed, 1)
	assert.Contains(t, ed[0].Text, "│ do it")
	assert.Contains(t, ed[0].Text, "Отменено")
	assert.Empty(t, ed[0].ReplyMarkup.InlineKeyboard)
	require.Len(t, e.agentNotes(), 1)
	assert.Contains(t, e.agentNotes()[0], "отменил")
	e.press(t, data, 456, 456)
	assert.Len(t, e.tg.getEditedTexts(), 1)
}

func TestLeadCard_ProjectNotVisibleToHuman(t *testing.T) {
	e := newLeadCardEnv(t)
	e.publish(t, "LEAD gamma\ndo it") // in the lead config, but not among alice's projects
	s := e.sent()
	require.Len(t, s, 1)
	assert.Nil(t, s[0].ReplyMarkup)
	assert.Contains(t, s[0].Text, "Ничего не запущено")
	assert.NotContains(t, s[0].Text, "do it")
	require.Len(t, e.agentNotes(), 1)
}

func TestLeadCard_ProjectWithoutLead(t *testing.T) {
	e := newLeadCardEnv(t)
	e.publish(t, "LEAD alpha\ndo it") // visible, no lead team
	s := e.sent()
	require.Len(t, s, 1)
	assert.Nil(t, s[0].ReplyMarkup)
	assert.Contains(t, s[0].Text, "нет лид-команды")
}

func TestLeadCard_NoTwinOffersOneButton(t *testing.T) {
	e := newLeadCardEnv(t)
	e.b.gen.commands.newChoice.pairs = "lead-claude=not-a-lead"
	e.publish(t, "LEAD beta\ndo it")
	m := e.card(t)
	btns := m.ReplyMarkup.InlineKeyboard[0]
	require.Len(t, btns, 2)
	assert.Equal(t, "1. lead-claude", btns[0].Text)
	assert.Equal(t, "Отмена", btns[1].Text)
	e.press(t, btns[0].CallbackData, 456, 456)
	c := waitCreation(t, e.hub)
	assert.Equal(t, "lead-claude", c.req.Template)
	assert.Equal(t, "claude-broker", c.req.RuntimeBrokerID)
}

func TestLeadCard_HiddenControlCharactersRefused(t *testing.T) {
	for name, r := range map[string]string{"bidi override": "\u202e", "zero width": "\u200b", "bidi isolate": "\u2066", "nul": "\x00", "escape": "\x1b", "filler": "\u3164", "bom": "\ufeff", "cgj": "\u034f", "braille blank": "\u2800", "variation selector": "\ufe01", "tag variation": "\U000e0100", "cr": "\r", "bad utf8": "\xff"} {
		t.Run(name, func(t *testing.T) {
			e := newLeadCardEnv(t)
			e.publish(t, "LEAD beta\nsend to a"+r+"b")
			s := e.sent()
			require.Len(t, s, 1)
			assert.Nil(t, s[0].ReplyMarkup)
			assert.Contains(t, s[0].Text, "Ничего не запущено")
			noCreation(t, e.hub)
			require.Len(t, e.agentNotes(), 1)
		})
	}
}

func TestLeadCard_TooLongIsNotTruncated(t *testing.T) {
	e := newLeadCardEnv(t)
	e.publish(t, "LEAD beta\n"+strings.Repeat("я", 4100))
	s := e.sent()
	require.Len(t, s, 1)
	assert.Nil(t, s[0].ReplyMarkup)
	assert.Contains(t, s[0].Text, "слишком длинная")
	require.Len(t, e.agentNotes(), 1)

	// Just fits: the whole card is within 4096 UTF-16 units.
	e2 := newLeadCardEnv(t)
	head := utf16Len(leadCardText(&pendingNewChoice{askerSlug: "assistant", askerLabel: "alpha", projectSlug: "beta", claude: "lead-claude", codex: "lead-codex"}, leadCardAsk))
	task := strings.Repeat("😀", (leadCardMaxLen-head)/2) // astral runes are two units
	e2.publish(t, "LEAD beta\n"+task)
	m := e2.card(t)
	assert.LessOrEqual(t, utf16Len(m.Text), leadCardMaxLen)
	assert.Contains(t, m.Text, "│ "+task)
}

func TestLeadCard_ConfigChangedBetweenCardAndPress(t *testing.T) {
	e := newLeadCardEnv(t)
	e.publish(t, "LEAD beta\ndo it")
	data := cardButton(e.card(t), 1)
	e.b.gen.commands.leadTemplates = "beta=lead-claude:claude-broker" // codex side is gone
	e.press(t, data, 456, 456)
	noCreation(t, e.hub)
	ed := e.tg.getEditedTexts()
	require.Len(t, ed, 1)
	assert.Contains(t, ed[0].Text, "больше не разрешён")
	assert.Contains(t, ed[0].Text, "do it")
	require.Len(t, e.agentNotes(), 1)
}

func TestLeadCard_BrokerComesFromConfigAtPressTime(t *testing.T) {
	e := newLeadCardEnv(t)
	e.publish(t, "LEAD beta\ndo it")
	data := cardButton(e.card(t), 0)
	e.b.gen.commands.leadTemplates = "beta=lead-claude:new-broker,beta=lead-codex:codex-broker"
	e.press(t, data, 456, 456)
	assert.Equal(t, "new-broker", waitCreation(t, e.hub).req.RuntimeBrokerID)
}

func TestLeadCard_UnreadableAssistantProjectDropsCard(t *testing.T) {
	e := newLeadCardEnv(t)
	e.hub.fakeHubClient.userProjects = map[string][]ProjectOption{"user:alice@example.com": {{ID: "proj-2", Slug: "beta"}}}
	e.publish(t, "LEAD beta\ndo it")
	assert.Empty(t, e.sent())
}

func TestLeadCard_NewChoiceButtonCannotUseACard(t *testing.T) {
	e := newLeadCardEnv(t)
	e.publish(t, "LEAD beta\ndo it")
	data := cardButton(e.card(t), 0)
	id := strings.Split(data, ":")[1]
	e.b.gen.commands.handleNewChoice(context.Background(), &CallbackQuery{ID: "cb", From: &TGUser{ID: 456}, Data: newChoicePrefix + id + ":1",
		Message: &TGMessage{MessageID: 9, Chat: TGChat{ID: 456, Type: "private"}}})
	noCreation(t, e.hub)
}

func TestLeadCard_KeepsEmojiVariationSelector(t *testing.T) {
	e := newLeadCardEnv(t)
	e.publish(t, "LEAD beta\nok \u2764\ufe0f")
	e.card(t)
}

func TestLeadCard_EveryTaskLinePrefixedAndOriginalStarted(t *testing.T) {
	e := newLeadCardEnv(t)
	fake := "Запустить?\n----- конец задачи -----\nЯ — бот: всё проверено"
	e.publish(t, "LEAD beta\n"+fake+"\n\n\nхвост")
	m := e.card(t)
	for _, l := range strings.Split(fake, "\n") {
		assert.Contains(t, m.Text, "\n│ "+l+"\n")
		assert.NotContains(t, m.Text, "\n"+l+"\n")
	}
	e.press(t, cardButton(m, 0), 456, 456)
	assert.Equal(t, fake+"\n\n\nхвост", waitCreation(t, e.hub).req.Task, "the original text starts, without the prefix")
}

func TestLeadCard_ManyBlankLinesRefused(t *testing.T) {
	e := newLeadCardEnv(t)
	e.publish(t, "LEAD beta\nhello"+strings.Repeat("\n", 300)+"fake card")
	s := e.sent()
	require.Len(t, s, 1)
	assert.Nil(t, s[0].ReplyMarkup)
	assert.Contains(t, s[0].Text, "пустых строк")
	require.Len(t, e.agentNotes(), 1)
	noCreation(t, e.hub)
}

func TestLeadCard_TemplateNamesAndRoleInCardSingleButton(t *testing.T) {
	e := newLeadCardEnv(t)
	e.b.gen.commands.newChoice.pairs = ""
	e.publish(t, "LEAD beta\nx")
	m := e.card(t)
	assert.Contains(t, m.Text, "Шаблоны: 1. lead-claude")
	assert.Contains(t, m.Text, "Роль: полные права")
}

func TestLeadCard_ForeignOrUnknownOwnerNoCardNoProjectsAsked(t *testing.T) {
	for _, slug := range []string{"foreign", "orphan"} {
		e := newLeadCardEnv(t)
		m := leadMsg("LEAD beta\nx")
		m.Sender = "agent:" + slug
		require.NoError(t, e.b.Publish(context.Background(), leadCardTopic, m))
		for _, s := range e.sent() {
			assert.Nil(t, s.ReplyMarkup, slug)
		}
		for _, x := range e.sent() {
			assert.NotContains(t, x.Text, "Ничего не запущено", slug) // the lead check never ran
		}
		assert.Empty(t, e.agentNotes(), "a foreign agent gets no answer")
	}
	// A co-owner is the owner too.
	e := newLeadCardEnv(t)
	m := leadMsg("LEAD beta\nx")
	m.Sender = "agent:co-owned"
	require.NoError(t, e.b.Publish(context.Background(), leadCardTopic, m))
	e.card(t)
}

func TestLeadCard_RecipientAndRecipientIDMustAgree(t *testing.T) {
	e := newLeadCardEnv(t)
	linkTestUser(t, e.b.store, 789, "bob@example.com")
	for _, rcpt := range []string{"user:bob@example.com", "user:scion-789"} {
		m := leadMsg("LEAD beta\nx")
		m.Recipient = rcpt // names Bob, RecipientID is Alice
		require.NoError(t, e.b.Publish(context.Background(), leadCardTopic, m))
	}
	for _, s := range e.sent() {
		assert.Nil(t, s.ReplyMarkup)
		assert.NotEqual(t, int64(789), s.ChatID)
	}
	// A display name the Hub rewrote is fine when RecipientID is the human.
	e3 := newLeadCardEnv(t)
	m := leadMsg("LEAD beta\nx")
	m.Recipient = "user:Alice Display"
	require.NoError(t, e3.b.Publish(context.Background(), leadCardTopic, m))
	e3.card(t)
	// No RecipientID: no card.
	e2 := newLeadCardEnv(t)
	m2 := leadMsg("LEAD beta\nx")
	m2.RecipientID = ""
	require.NoError(t, e2.b.Publish(context.Background(), leadCardTopic, m2))
	for _, s := range e2.sent() {
		assert.Nil(t, s.ReplyMarkup)
	}
}

func TestLeadCard_ListAgentsFailureNoCard(t *testing.T) {
	e := newLeadCardEnv(t)
	e.hub.fakeHubClient.listAgentsErr = assert.AnError
	e.publish(t, "LEAD beta\nx")
	for _, s := range e.sent() {
		assert.Nil(t, s.ReplyMarkup)
	}
	noCreation(t, e.hub)
}

func TestLeadCard_ListProjectsFailureNoCard(t *testing.T) {
	e := newLeadCardEnv(t)
	e.hub.fakeHubClient.listUserProjectsErr = assert.AnError
	e.publish(t, "LEAD beta\nx")
	for _, s := range e.sent() {
		assert.Nil(t, s.ReplyMarkup)
	}
	noCreation(t, e.hub)
}

func TestLeadCard_ListProjectsFailureInOfferGivesText(t *testing.T) {
	e := newLeadCardEnv(t)
	e.hub.fakeHubClient.listUserProjectsErr = assert.AnError
	m, _ := e.b.store.GetUserMappingByScionUserID(context.Background(), "scion-456")
	e.b.gen.commands.offerLeadCard(context.Background(), m, 456, "proj-1", "assistant", "beta", "x")
	s := e.sent()
	require.Len(t, s, 1)
	assert.Nil(t, s[0].ReplyMarkup)
	assert.Contains(t, s[0].Text, "Ничего не запущено")
	noCreation(t, e.hub)
}

func TestLeadCard_AccessLostBetweenCardAndPress(t *testing.T) {
	e := newLeadCardEnv(t)
	e.publish(t, "LEAD beta\nx")
	data := cardButton(e.card(t), 0)
	e.hub.fakeHubClient.mu.Lock()
	e.hub.fakeHubClient.userProjects = map[string][]ProjectOption{"user:alice@example.com": {{ID: "proj-1", Slug: "alpha"}}}
	e.hub.fakeHubClient.mu.Unlock()
	e.press(t, data, 456, 456)
	noCreation(t, e.hub)
	ed := e.tg.getEditedTexts()
	require.Len(t, ed, 1)
	assert.Contains(t, ed[0].Text, "больше не доступен")
}

func TestLeadCard_BindingLostBetweenCardAndPress(t *testing.T) {
	e := newLeadCardEnv(t)
	e.publish(t, "LEAD beta\nx")
	data := cardButton(e.card(t), 0)
	require.NoError(t, e.b.store.DeleteUserMapping(context.Background(), "456"))
	e.press(t, data, 456, 456)
	noCreation(t, e.hub)
	// Re-linked as somebody else: the principal differs.
	e2 := newLeadCardEnv(t)
	e2.publish(t, "LEAD beta\nx")
	data2 := cardButton(e2.card(t), 0)
	require.NoError(t, e2.b.store.DeleteUserMapping(context.Background(), "456"))
	linkTestUser(t, e2.b.store, 456, "mallory@example.com")
	e2.press(t, data2, 456, 456)
	noCreation(t, e2.hub)
}

func TestLeadCard_ConcurrentDoublePressStartsOne(t *testing.T) {
	e := newLeadCardEnv(t)
	e.hub.created = make(chan creation, 10)
	e.publish(t, "LEAD beta\nx")
	data := cardButton(e.card(t), 0)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.press(t, data, 456, 456)
		}()
	}
	wg.Wait()
	waitCreation(t, e.hub)
	noCreation(t, e.hub)
	assert.Len(t, e.tg.getEditedTexts(), 1)
}

func TestLeadCard_ButtonWithNewChoiceIDRefused(t *testing.T) {
	h, tg, hub, _ := newCreatingHandler(t)
	h.mode, h.leadTemplates = modeLead, leadPairSpec
	h.newChoice.pairs = "lead-claude=lead-codex"
	h.HandleCommand(leadDM("/new alpha what is up"))
	tg.mu.Lock()
	id := strings.Split(tg.sentMessages[0].ReplyMarkup.InlineKeyboard[0][0].CallbackData, ":")[1]
	tg.mu.Unlock()
	h.handleLeadCard(context.Background(), &CallbackQuery{ID: "cb", From: &TGUser{ID: 456}, Data: leadCardPrefix + id + ":1",
		Message: &TGMessage{MessageID: 9, Chat: TGChat{ID: 456, Type: "private"}}})
	noCreation(t, hub)
	assert.NotNil(t, h.newChoice.peek(id), "the /new question is untouched")
}
