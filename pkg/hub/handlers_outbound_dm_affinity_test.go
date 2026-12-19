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

//go:build !no_sqlite

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A reply sent via conv:<uuid> of the agent's own native direct conversation
// with a user follows reply affinity (the channel the user last spoke from),
// like an untagged reply. Other conversations keep surface routing.

func dmAffinitySetup(t *testing.T) (*Server, store.Store, *store.Project, *store.Agent, *store.User, *store.Conversation) {
	t.Helper()
	srv, s, project, agent, user := def138Setup(t)
	ctx := context.Background()

	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	require.NoError(t, wcs.Init())
	srv.SetWebChatStore(wcs)

	fanout := eventbus.NewFanOutEventBus([]eventbus.NamedEventBus{
		{Name: eventbus.InProcessBusName, Bus: eventbus.NewInProcessEventBus(slog.Default())},
		{Name: "web", Bus: NewWebChannelBus(slog.Default(), wcs)},
		{Name: "telegram-lead", Bus: nullSpokeEventBus{}},
	}, slog.Default())
	events := NewChannelEventPublisher()
	t.Cleanup(events.Close)
	proxy := NewMessageBrokerProxy(fanout, s, events,
		func() AgentDispatcher { return nil }, slog.Default())
	proxy.Start()
	t.Cleanup(proxy.Stop)
	srv.SetMessageBrokerProxy(proxy)
	srv.mu.RLock()
	proxy.webChatStore = srv.webChatStore
	srv.mu.RUnlock()
	proxy.subscribeProjectUserMessages(project.ID)

	dmKey, err := messages.DMConversationKey("agent", agent.ID, "user", user.ID)
	require.NoError(t, err)
	dm, err := s.UpsertConversationByExternalRef(ctx, &store.Conversation{
		Kind: "direct", Surface: "native", ExternalRef: dmKey, DriftState: "active",
	})
	require.NoError(t, err)

	require.NoError(t, wcs.RecordChannel(ctx, user.ID, project.ID, agent.ID, "telegram-lead", time.Now()))
	return srv, s, project, agent, user, dm
}

func storedChannel(t *testing.T, s store.Store, convID, body string) string {
	t.Helper()
	var ch string
	require.Eventually(t, func() bool {
		msgs, err := s.ListMessages(context.Background(), store.MessageFilter{ConversationID: convID},
			store.ListOptions{Limit: 20})
		if err != nil {
			return false
		}
		for _, m := range msgs.Items {
			if m.Msg == body {
				ch = m.Channel
				return true
			}
		}
		return false
	}, 5*time.Second, 50*time.Millisecond, "message not persisted")
	return ch
}

func TestDMAffinity_ConvRefOwnDirectFollowsAffinity(t *testing.T) {
	srv, s, project, agent, _, dm := dmAffinitySetup(t)
	rr := postConvRefNoRecipient(t, srv, project.ID, agent.ID, "dm affinity reply", "conv:"+dm.ID)
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	assert.Equal(t, "telegram-lead", storedChannel(t, s, dm.ID, "dm affinity reply"))
}

func TestDMAffinity_NoAffinityStaysWeb(t *testing.T) {
	srv, s, project, agent, user, dm := dmAffinitySetup(t)
	// Different user's affinity must not leak: reset ours to web.
	srv.mu.RLock()
	wcs := srv.webChatStore
	srv.mu.RUnlock()
	require.NoError(t, wcs.RecordChannel(context.Background(), user.ID, project.ID, agent.ID, "web", time.Now()))
	rr := postConvRefNoRecipient(t, srv, project.ID, agent.ID, "dm web reply", "conv:"+dm.ID)
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	assert.Equal(t, "web", storedChannel(t, s, dm.ID, "dm web reply"))
}

func TestDMAffinity_GroupConversationUnchanged(t *testing.T) {
	assert.Empty(t, directAgentUserPeer("group:abc", "a"))
	assert.Empty(t, directAgentUserPeer("thread:p:t", "a"))
	key, err := messages.DMConversationKey("agent", "11111111-1111-4111-8111-111111111111", "agent", "22222222-2222-4222-8222-222222222222")
	require.NoError(t, err)
	assert.Empty(t, directAgentUserPeer(key, "11111111-1111-4111-8111-111111111111"), "agent-agent dm is not user DM")
	key, err = messages.DMConversationKey("agent", "11111111-1111-4111-8111-111111111111", "user", "33333333-3333-4333-8333-333333333333")
	require.NoError(t, err)
	assert.Equal(t, "33333333-3333-4333-8333-333333333333", directAgentUserPeer(key, "11111111-1111-4111-8111-111111111111"))
	assert.Empty(t, directAgentUserPeer(key, "99999999-9999-4999-8999-999999999999"), "other agent")
}

// An agent's own replies never change reply affinity: after the human's
// inbound telegram-lead message, a reply via conv:<dm> and a second reply to
// the user both go to telegram-lead, and affinity stays telegram-lead.
func TestDMAffinity_AgentReplyDoesNotOverwriteAffinity(t *testing.T) {
	srv, s, project, agent, user, dm := dmAffinitySetup(t)
	ctx := context.Background()
	srv.mu.RLock()
	wcs := srv.webChatStore
	srv.mu.RUnlock()

	rr := postConvRefNoRecipient(t, srv, project.ID, agent.ID, "reply one", "conv:"+dm.ID)
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	assert.Equal(t, "telegram-lead", storedChannel(t, s, dm.ID, "reply one"))

	rr = postConvRefNoRecipient(t, srv, project.ID, agent.ID, "reply two", "conv:"+dm.ID)
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())
	assert.Equal(t, "telegram-lead", storedChannel(t, s, dm.ID, "reply two"))

	body, _ := json.Marshal(OutboundMessageRequest{Recipient: "user:" + user.Email, Msg: "reply three"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agent.ID+"/outbound-message", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(contextWithIdentity(req.Context(), &agentIdentityWrapper{&AgentTokenClaims{
		Claims: jwt.Claims{Subject: agent.ID}, ProjectID: project.ID,
	}}))
	rec := httptest.NewRecorder()
	srv.handleAgentOutboundMessage(rec, req, agent.ID)
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	assert.Equal(t, "telegram-lead", storedChannel(t, s, dm.ID, "reply three"))

	last, err := wcs.GetLastChannel(ctx, user.ID, project.ID, agent.ID)
	require.NoError(t, err)
	assert.Equal(t, "telegram-lead", last)
}

// The web spoke must not record "web" affinity for a message an agent sent.
func TestDMAffinity_WebSpokeIgnoresAgentSender(t *testing.T) {
	_, _, project, agent, user, dm := dmAffinitySetup(t)
	ctx := context.Background()
	db := openTestMemorySQLite(t, "sqlite")
	wcs := NewWebChatStore(db, "sqlite")
	require.NoError(t, wcs.Init())
	require.NoError(t, wcs.RecordChannel(ctx, user.ID, project.ID, agent.ID, "telegram-lead", time.Now()))
	bus := NewWebChannelBus(slog.Default(), wcs)
	msg := &messages.StructuredMessage{
		Sender: "agent:a", SenderID: agent.ID, Recipient: "user:" + user.Email, RecipientID: user.ID,
		Msg: "x", Type: messages.TypeInputNeeded, Channel: "web", ConversationID: dm.ID,
	}
	require.NoError(t, bus.Publish(ctx, "project."+project.ID+".user."+user.ID+".message", msg))
	last, err := wcs.GetLastChannel(ctx, user.ID, project.ID, agent.ID)
	require.NoError(t, err)
	assert.Equal(t, "telegram-lead", last)
}
