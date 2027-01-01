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

const leadCardTopic = "scion.project.proj-1.agent.assistant.messages"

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
	fake.agents = map[string][]AgentInfo{"proj-1": {{Slug: "assistant", Template: "assistant-tpl"}, {Slug: "rogue", Template: "other-tpl"}}}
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
		Sender: "agent:assistant", Recipient: "user:alice@example.com", Msg: text, Type: messages.TypeChat,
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
	assert.Contains(t, m.Text, "\n"+task+"\n")
	assert.Contains(t, m.Text, "assistant")
	assert.Contains(t, m.Text, "beta")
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
	assert.Contains(t, ed[0].Text, task)
	assert.Contains(t, ed[0].Text, "Запускается")
	assert.Empty(t, ed[0].ReplyMarkup.InlineKeyboard)
	assert.Empty(t, ed[0].ParseMode)
	require.Len(t, e.agentNotes(), 1)
	assert.Contains(t, e.agentNotes()[0], c.req.Name)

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
			require.NoError(t, e.b.Publish(context.Background(), "scion.project.proj-1.agent."+slug+".messages", m))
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
	require.NoError(t, e.b.Publish(context.Background(), leadCardTopic, m))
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
	assert.Contains(t, ed[0].Text, "do it")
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
	for name, r := range map[string]string{"bidi override": "\u202e", "zero width": "\u200b", "bidi isolate": "\u2066", "nul": "\x00", "escape": "\x1b", "filler": "\u3164", "bom": "\ufeff", "cr": "\r", "bad utf8": "\xff"} {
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
	head := utf16Len(leadCardText("assistant", "beta", "", leadCardAsk))
	task := strings.Repeat("😀", (leadCardMaxLen-head)/2) // astral runes are two units
	e2.publish(t, "LEAD beta\n"+task)
	m := e2.card(t)
	assert.LessOrEqual(t, utf16Len(m.Text), leadCardMaxLen)
	assert.Contains(t, m.Text, task)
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
