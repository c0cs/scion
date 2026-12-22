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
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/plugin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestV2_DMMirror_OnlyThePrivateChatOfTheTopicUser(t *testing.T) {
	b, tgSrv, hub, principal := newDMScopeBroker(t)
	hub.userProjects = map[string][]ProjectOption{principal: {{ID: "proj-1", Slug: "alpha"}}}
	ctx := context.Background()
	mapping, err := b.store.GetUserMappingByEmail(ctx, "alice@example.com")
	require.NoError(t, err)
	require.NotNil(t, mapping)
	alice := mapping.ScionUserID
	require.NotEmpty(t, alice)
	// A remembered group and metadata must not redirect the mirror.
	require.NoError(t, b.store.SaveConversationContext(ctx, &ConversationContext{
		TelegramUserID: "456", ProjectID: "proj-1", AgentSlug: "coder", LastChatID: -100999, LastMessageAt: time.Now()}))
	fromAgent := func(text string) *messages.StructuredMessage {
		return &messages.StructuredMessage{Sender: "agent:coder", Recipient: "user:Alice", Msg: text, Type: messages.TypeInstruction,
			Timestamp: time.Now().Format(time.RFC3339Nano), Metadata: map[string]string{"telegram_chat_id": "-100777"},
			Attachments: []string{"/etc/passwd"}}
	}
	topic := eventbus.TopicUserMirror("proj-1", alice)

	require.NoError(t, b.Publish(ctx, topic, fromAgent("done")))
	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Equal(t, int64(456), sent[0].ChatID)
	assert.Contains(t, sent[0].Text, "done")
	assert.Contains(t, sent[0].Text, "📎 passwd")
	assert.Equal(t, "coder", extractAgentFromBotMessage(sent[0].Text))

	require.NoError(t, b.Publish(ctx, topic, &messages.StructuredMessage{Sender: "user:Alice", Recipient: "agent:coder",
		Msg: "from the web", Type: messages.TypeInstruction, Timestamp: time.Now().Format(time.RFC3339Nano)}))
	sent = tgSrv.getSentMessages()
	require.Len(t, sent, 2)
	assert.Equal(t, int64(456), sent[1].ChatID)
	assert.Equal(t, "🤖 coder ← you (web)\n\nfrom the web", sent[1].Text)
	assert.Equal(t, "coder", extractAgentFromBotMessage(sent[1].Text), "a reply reaches the agent")
	target, ok := b.dmLastTarget.Load("456")
	require.True(t, ok)
	assert.Equal(t, dmTarget{"proj-1", "coder"}, target)

	require.NoError(t, b.Publish(ctx, eventbus.TopicUserMirror("proj-1", "someone-else"), fromAgent("a")))
	require.NoError(t, b.Publish(ctx, eventbus.TopicUserMirror("proj-2", alice), fromAgent("b")))
	assert.Len(t, tgSrv.getSentMessages(), 2, "unlinked user and unreadable project get nothing")

	info, err := b.GetInfo()
	require.NoError(t, err)
	assert.Contains(t, info.Capabilities, plugin.CapabilityDMMirror)
}

func TestV2_DirectMessage_MetadataCannotPickTheChat(t *testing.T) {
	b, tgSrv, hub, principal := newDMScopeBroker(t)
	hub.userProjects = map[string][]ProjectOption{principal: {{ID: "proj-1", Slug: "alpha"}}}
	msg := &messages.StructuredMessage{Sender: "agent:coder", Recipient: "user:alice@example.com", Msg: "private", Type: messages.TypeInstruction,
		Timestamp: time.Now().Format(time.RFC3339Nano), Metadata: map[string]string{"telegram_chat_id": "-100777"},
		Conversation: &messages.Conversation{Kind: "direct", Surface: "native"}}
	require.NoError(t, b.Publish(context.Background(), "scion.project.proj-1.user.u1.messages", msg))
	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Equal(t, int64(456), sent[0].ChatID)
}

func TestV2_LeadSplit_EveryLeadTemplateOfTheProject(t *testing.T) {
	for mode, want := range map[string]int{modeMain: 0, modeLead: 2} {
		b, tgSrv, hub, principal := newDMScopeBroker(t)
		b.mode, b.leadTemplates = mode, "alpha=lead-hub:b,alpha=lead-codex-hub:b"
		b.projectSlugMap = map[string]string{"proj-1": "alpha"}
		hub.userProjects = map[string][]ProjectOption{principal: {{ID: "proj-1", Slug: "alpha"}}}
		hub.agents["proj-1"] = []AgentInfo{{Slug: "one", Template: "lead-hub"}, {Slug: "two", Template: "lead-codex-hub"}}
		for _, slug := range []string{"one", "two"} {
			m := stateChangeFor("user:alice@example.com")
			m.Sender = "agent:" + slug
			require.NoError(t, b.Publish(context.Background(), "scion.project.proj-1.agent."+slug+".messages", m))
		}
		assert.Len(t, tgSrv.getSentMessages(), want, mode)
	}
}
