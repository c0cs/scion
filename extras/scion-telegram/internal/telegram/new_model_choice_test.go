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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testPairs = "dev-claude=dev-codex, bad, =x, a=, test-claude=test-codex"

func TestTemplatePair_EitherSideAndMalformed(t *testing.T) {
	c, x, ok := templatePair(testPairs, "dev-claude")
	assert.True(t, ok)
	assert.Equal(t, [2]string{"dev-claude", "dev-codex"}, [2]string{c, x})
	c, x, ok = templatePair(testPairs, "dev-codex")
	assert.True(t, ok)
	assert.Equal(t, [2]string{"dev-claude", "dev-codex"}, [2]string{c, x})
	c, _, ok = templatePair(testPairs, "test-codex")
	assert.True(t, ok)
	assert.Equal(t, "test-claude", c)
	for _, n := range []string{"bad", "a", "x", "", "other"} {
		_, _, ok = templatePair(testPairs, n)
		assert.False(t, ok, n)
	}
	_, _, ok = templatePair("", "dev-claude")
	assert.False(t, ok)
}

func newDM(text string) *TGMessage {
	return &TGMessage{MessageID: 55, Text: text, Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}}
}

// pressNewChoice presses button n of the only question sent so far.
func pressNewChoice(t *testing.T, h *CommandHandler, tg *fakeTGServerV2, n int, from int64) {
	t.Helper()
	tg.mu.Lock()
	m := tg.sentMessages[len(tg.sentMessages)-1]
	tg.mu.Unlock()
	require.NotNil(t, m.ReplyMarkup)
	data := m.ReplyMarkup.InlineKeyboard[0][n-1].CallbackData
	h.handleNewChoice(context.Background(), &CallbackQuery{ID: "cb", From: &TGUser{ID: from}, Data: data,
		Message: &TGMessage{MessageID: 9, Chat: TGChat{ID: m.ChatID, Type: "private"}}})
}

func noCreation(t *testing.T, hub *creatingHub) {
	t.Helper()
	select {
	case c := <-hub.created:
		t.Fatalf("unexpected creation %+v", c)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestNewChoice_NoPairsCreatesAtOnce(t *testing.T) {
	t.Setenv(newAgentDefaultsEnv, "alpha=dev-claude:gpu")
	h, tg, hub, _ := newCreatingHandler(t)
	h.HandleCommand(newDM("/new alpha bug do it"))
	assert.Equal(t, "dev-claude", waitCreation(t, hub).req.Template)
	tg.mu.Lock()
	defer tg.mu.Unlock()
	for _, m := range tg.sentMessages {
		assert.Nil(t, m.ReplyMarkup)
	}
}

func TestNewChoice_AsksAndCreatesChosenTemplate(t *testing.T) {
	t.Setenv(newAgentDefaultsEnv, "alpha=dev-claude:gpu")
	t.Setenv(templateRolesEnv, "dev-codex=readonly")
	h, tg, hub, principal := newCreatingHandler(t)
	h.newChoice.pairs = "dev-claude=dev-codex"
	h.templateBrokers = "dev-codex=codex-broker"

	h.HandleCommand(newDM("/new alpha bug do it"))
	noCreation(t, hub)
	tg.mu.Lock()
	require.Len(t, tg.sentMessages, 1)
	q := tg.sentMessages[0]
	tg.mu.Unlock()
	assert.Equal(t, "Which model?", q.Text)
	assert.Equal(t, int64(55), q.ReplyToMessageID)
	btns := q.ReplyMarkup.InlineKeyboard[0]
	require.Len(t, btns, 2)
	assert.Equal(t, "1. Claude", btns[0].Text)
	assert.Equal(t, "2. Codex", btns[1].Text)
	assert.True(t, strings.HasPrefix(btns[0].CallbackData, "newtpl:") && strings.HasSuffix(btns[0].CallbackData, ":1"))
	assert.Less(t, len(btns[1].CallbackData), 64)

	pressNewChoice(t, h, tg, 2, 456)
	c := waitCreation(t, hub)
	assert.Equal(t, principal, c.onBehalfOf)
	assert.Equal(t, CreateAgentRequest{Name: "bug", Template: "dev-codex", RuntimeBrokerID: "codex-broker", Task: "do it", Notify: true, AgentRole: "readonly"}, c.req)
	tg.mu.Lock()
	assert.Equal(t, "Model: Codex", tg.editedTexts[0].Text)
	tg.mu.Unlock()

	h.handleNewChoice(context.Background(), &CallbackQuery{ID: "cb", From: &TGUser{ID: 456}, Data: btns[1].CallbackData,
		Message: &TGMessage{MessageID: 9, Chat: TGChat{ID: 456, Type: "private"}}}) // second press
	noCreation(t, hub)
}

func TestNewChoice_ClaudeButton(t *testing.T) {
	t.Setenv(newAgentDefaultsEnv, "alpha=dev-codex:gpu")
	h, tg, hub, _ := newCreatingHandler(t)
	h.newChoice.pairs = "dev-claude=dev-codex"
	h.HandleCommand(newDM("/new alpha bug do it"))
	pressNewChoice(t, h, tg, 1, 456)
	c := waitCreation(t, hub)
	assert.Equal(t, "dev-claude", c.req.Template)
	assert.Equal(t, "gpu", c.req.RuntimeBrokerID, "project default broker kept")
	tg.mu.Lock()
	assert.Equal(t, "Model: Claude", tg.editedTexts[0].Text)
	tg.mu.Unlock()
}

func TestNewChoice_OtherUserCannotChoose(t *testing.T) {
	t.Setenv(newAgentDefaultsEnv, "alpha=dev-claude")
	h, tg, hub, _ := newCreatingHandler(t)
	h.newChoice.pairs = "dev-claude=dev-codex"
	h.HandleCommand(newDM("/new alpha bug do it"))
	pressNewChoice(t, h, tg, 1, 999)
	noCreation(t, hub)
	tg.mu.Lock()
	assert.True(t, tg.answeredCallbacks[0].ShowAlert)
	tg.mu.Unlock()
	pressNewChoice(t, h, tg, 1, 456) // the owner can still choose
	assert.Equal(t, "dev-claude", waitCreation(t, hub).req.Template)
}

func TestNewChoice_ExpiredChoice(t *testing.T) {
	t.Setenv(newAgentDefaultsEnv, "alpha=dev-claude")
	h, tg, hub, _ := newCreatingHandler(t)
	h.newChoice.pairs = "dev-claude=dev-codex"
	h.HandleCommand(newDM("/new alpha bug do it"))
	h.newChoice.mu.Lock()
	for _, p := range h.newChoice.pending {
		p.created = time.Now().Add(-newChoiceTTL - time.Second)
	}
	h.newChoice.mu.Unlock()
	pressNewChoice(t, h, tg, 1, 456)
	noCreation(t, hub)
	tg.mu.Lock()
	assert.Equal(t, "This choice expired, send /new again.", tg.answeredCallbacks[0].Text)
	assert.Empty(t, tg.editedTexts, "an expired press must not edit the message")
	tg.mu.Unlock()
}

func TestNewChoice_LeadTemplateInPairAsksNothing(t *testing.T) {
	t.Setenv(modeEnv, modeMain)
	t.Setenv(leadTemplatesEnv, "alpha=lead-x:b")
	t.Setenv(newAgentDefaultsEnv, "alpha=worker")
	h, tg, hub, _ := newCreatingHandler(t)
	h.newChoice.pairs = "worker=lead-x"
	h.HandleCommand(newDM("/new alpha bug do it"))
	assert.Equal(t, "worker", waitCreation(t, hub).req.Template)
	tg.mu.Lock()
	defer tg.mu.Unlock()
	for _, m := range tg.sentMessages {
		assert.Nil(t, m.ReplyMarkup)
	}
}

func TestNewChoice_ForgedLeadSideRefused(t *testing.T) {
	h, tg, hub, _ := newCreatingHandler(t)
	id := h.newChoice.add(&pendingNewChoice{chatID: 456, userID: 456, projectID: "proj-1", projectSlug: "alpha",
		name: "bug", task: "x", mode: modeMain, leadSpec: "alpha=lead-x:b", claude: "worker", codex: "lead-x"})
	h.handleNewChoice(context.Background(), &CallbackQuery{ID: "cb", From: &TGUser{ID: 456}, Data: newChoicePrefix + id + ":2",
		Message: &TGMessage{MessageID: 9, Chat: TGChat{ID: 456, Type: "private"}}})
	noCreation(t, hub)
	tg.mu.Lock()
	defer tg.mu.Unlock()
	require.NotEmpty(t, tg.sentMessages)
	assert.Equal(t, "Lead agents start in the lead bot.", tg.sentMessages[len(tg.sentMessages)-1].Text)
}

func TestNewChoice_GroupLinkChangedExpires(t *testing.T) {
	h, tg, hub, _ := newCreatingHandler(t)
	ctx := context.Background()
	require.NoError(t, h.store.SaveGroupLink(ctx, &GroupLink{ChatID: -200, ProjectID: "proj-2", ProjectSlug: "beta", LinkedAt: time.Now().UTC(), Active: true}))
	id := h.newChoice.add(&pendingNewChoice{chatID: -200, userID: 456, projectID: "proj-1", projectSlug: "alpha",
		name: "bug", task: "x", mode: modeMain, claude: "a", codex: "b"})
	h.handleNewChoice(ctx, &CallbackQuery{ID: "cb", From: &TGUser{ID: 456}, Data: newChoicePrefix + id + ":1",
		Message: &TGMessage{MessageID: 9, Chat: TGChat{ID: -200, Type: "supergroup"}}})
	noCreation(t, hub)
	tg.mu.Lock()
	defer tg.mu.Unlock()
	assert.Equal(t, "This choice expired, send /new again.", tg.sentMessages[len(tg.sentMessages)-1].Text)
}

func TestNewChoice_ExplicitTemplateAsksNothing(t *testing.T) {
	t.Setenv(newAgentDefaultsEnv, "alpha=dev-claude")
	h, tg, hub, _ := newCreatingHandler(t)
	h.newChoice.pairs = "dev-claude=dev-codex"
	h.HandleCommand(newDM("/new alpha bug template=dev-claude do it"))
	assert.Equal(t, "dev-claude", waitCreation(t, hub).req.Template)
	tg.mu.Lock()
	defer tg.mu.Unlock()
	for _, m := range tg.sentMessages {
		assert.Nil(t, m.ReplyMarkup)
	}
}

func TestNewChoice_PairsFromEnv(t *testing.T) {
	t.Setenv(newAgentDefaultsEnv, "alpha=dev-codex")
	t.Setenv(templatePairsEnv, "dev-claude=dev-codex")
	h, tg, hub, _ := newCreatingHandler(t)
	h.HandleCommand(newDM("/new alpha bug do it"))
	noCreation(t, hub)
	tg.mu.Lock()
	assert.Len(t, tg.sentMessages[0].ReplyMarkup.InlineKeyboard[0], 2)
	tg.mu.Unlock()
}

func TestNewChoice_CapDropsOldest(t *testing.T) {
	var s newChoiceState
	first := s.add(&pendingNewChoice{})
	for i := 0; i < newChoiceMax; i++ {
		s.add(&pendingNewChoice{})
	}
	assert.Nil(t, s.peek(first))
	assert.LessOrEqual(t, len(s.pending), newChoiceMax)
}

const leadPairSpec = "alpha=lead-claude:claude-broker,alpha=lead-codex:codex-broker"

func leadDM(text string) *TGMessage { return newDM(text) }

func leadHandler(t *testing.T, spec, pairs string) (*CommandHandler, *fakeTGServerV2, *creatingHub) {
	t.Helper()
	h, tg, hub, _ := newCreatingHandler(t)
	h.mode, h.leadTemplates = modeLead, spec
	h.newChoice.pairs = pairs
	t.Setenv(templateRolesEnv, "lead-codex=readonly")
	return h, tg, hub
}

func TestLeadChoice_AsksAndCreatesChosen(t *testing.T) {
	for n, want := range map[int][2]string{1: {"lead-claude", "claude-broker"}, 2: {"lead-codex", "codex-broker"}} {
		h, tg, hub := leadHandler(t, leadPairSpec, "lead-claude=lead-codex")
		h.HandleCommand(leadDM("/new alpha what is up"))
		noCreation(t, hub)
		tg.mu.Lock()
		require.Len(t, tg.sentMessages, 1)
		assert.Equal(t, "Which model?", tg.sentMessages[0].Text)
		data := tg.sentMessages[0].ReplyMarkup.InlineKeyboard[0][n-1].CallbackData
		tg.mu.Unlock()
		pressNewChoice(t, h, tg, n, 456)
		c := waitCreation(t, hub)
		assert.Equal(t, want[0], c.req.Template)
		assert.Equal(t, want[1], c.req.RuntimeBrokerID)
		assert.Equal(t, "full", c.req.AgentRole)
		assert.Equal(t, "what is up", c.req.Task)
		assert.True(t, strings.HasPrefix(c.req.Name, "lead-"))
		h.handleNewChoice(context.Background(), &CallbackQuery{ID: "cb2", From: &TGUser{ID: 456}, Data: data,
			Message: &TGMessage{MessageID: 9, Chat: TGChat{ID: 456, Type: "private"}}}) // second press
		noCreation(t, hub)
	}
}

func TestLeadChoice_OtherUserCannotChoose(t *testing.T) {
	h, tg, hub := leadHandler(t, leadPairSpec, "lead-claude=lead-codex")
	h.HandleCommand(leadDM("/new alpha what is up"))
	pressNewChoice(t, h, tg, 1, 999)
	noCreation(t, hub)
}

func TestLeadChoice_TwinNotInLeadListAsksNothing(t *testing.T) {
	h, tg, hub := leadHandler(t, "alpha=lead-claude:claude-broker", "lead-claude=lead-codex")
	h.HandleCommand(leadDM("/new alpha what is up"))
	c := waitCreation(t, hub)
	assert.Equal(t, "lead-claude", c.req.Template)
	assert.Equal(t, "claude-broker", c.req.RuntimeBrokerID)
	assert.Equal(t, "full", c.req.AgentRole)
	tg.mu.Lock()
	defer tg.mu.Unlock()
	for _, m := range tg.sentMessages {
		assert.Nil(t, m.ReplyMarkup)
	}
}

func TestLeadChoice_ExplicitTemplateAndNoPairsAskNothing(t *testing.T) {
	for _, tc := range []struct{ text, pairs, want string }{
		{"/new alpha template=lead-codex go on", "lead-claude=lead-codex", "lead-codex"},
		{"/new alpha go on", "", "lead-claude"},
	} {
		h, tg, hub := leadHandler(t, leadPairSpec, tc.pairs)
		h.HandleCommand(leadDM(tc.text))
		c := waitCreation(t, hub)
		assert.Equal(t, tc.want, c.req.Template, tc.text)
		assert.Equal(t, "full", c.req.AgentRole)
		tg.mu.Lock()
		for _, m := range tg.sentMessages {
			assert.Nil(t, m.ReplyMarkup)
		}
		tg.mu.Unlock()
	}
}

func TestLeadChoice_ForgedNonLeadSideRefused(t *testing.T) {
	h, tg, hub := leadHandler(t, "alpha=lead-claude:claude-broker", "")
	id := h.newChoice.add(&pendingNewChoice{chatID: 456, userID: 456, projectID: "proj-1", projectSlug: "alpha",
		name: "lead-x", task: "x", mode: modeLead, leadSpec: "alpha=lead-claude:b,alpha=worker:b", claude: "lead-claude", codex: "worker"})
	h.handleNewChoice(context.Background(), &CallbackQuery{ID: "cb", From: &TGUser{ID: 456}, Data: newChoicePrefix + id + ":2",
		Message: &TGMessage{MessageID: 9, Chat: TGChat{ID: 456, Type: "private"}}})
	noCreation(t, hub)
	tg.mu.Lock()
	defer tg.mu.Unlock()
	require.NotEmpty(t, tg.sentMessages)
	assert.Contains(t, tg.sentMessages[len(tg.sentMessages)-1].Text, "not allowed")
}
