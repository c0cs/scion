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
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mirrorCall struct {
	topic string
	msg   messages.StructuredMessage
}

// mirrorSpoke records what a chat plugin would receive.
type mirrorSpoke struct {
	nullSpokeEventBus
	mu    sync.Mutex
	calls []mirrorCall
}

func (m *mirrorSpoke) Publish(_ context.Context, topic string, msg *messages.StructuredMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, mirrorCall{topic, *msg})
	return nil
}

func (m *mirrorSpoke) got() []mirrorCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]mirrorCall(nil), m.calls...)
}

type dmMirrorFixture struct {
	srv        *Server
	s          store.Store
	project    *store.Project
	agent      *store.Agent
	user       *store.User
	conv       *store.Conversation
	main, lead *mirrorSpoke
	old        *mirrorSpoke // a plugin without the capability
}

func dmMirrorSetup(t *testing.T) dmMirrorFixture {
	t.Helper()
	srv, s, _, project, agent, user, conv := dmAffinitySetup(t)
	f := dmMirrorFixture{srv: srv, s: s, project: project, agent: agent, user: user, conv: conv,
		main: &mirrorSpoke{}, lead: &mirrorSpoke{}, old: &mirrorSpoke{}}
	fanout := srv.GetMessageBrokerProxy().bus.(*eventbus.FanOutEventBus)
	require.NoError(t, fanout.RemoveSpoke("telegram"))
	require.NoError(t, fanout.AddSpoke(eventbus.NamedEventBus{Name: "telegram", Bus: f.main, DMMirror: true}))
	require.NoError(t, fanout.AddSpoke(eventbus.NamedEventBus{Name: "telegram-lead", Bus: f.lead, DMMirror: true}))
	require.NoError(t, fanout.AddSpoke(eventbus.NamedEventBus{Name: "discord", Bus: f.old}))
	srv.SetDMMirror(true)
	return f
}

func (f dmMirrorFixture) seed(t *testing.T, channel string, ago time.Duration) {
	t.Helper()
	seedUserDMMessage(t, f.s, f.project, f.agent, f.user, f.conv.ID, channel, time.Now().Add(-ago))
}

func (f dmMirrorFixture) reply(t *testing.T, text string) string {
	t.Helper()
	return replyChannel(t, f.srv, f.s, f.project.ID, f.agent.ID, f.conv.ID, text)
}

func TestDMMirror_AgentReplyGoesToTheBotOfTheConversation(t *testing.T) {
	f := dmMirrorSetup(t)
	f.seed(t, "telegram", 3*time.Minute)
	f.seed(t, "telegram-lead", 2*time.Minute)
	f.seed(t, "web", time.Minute)

	require.Equal(t, "web", f.reply(t, "answer"))
	calls := f.lead.got()
	require.Len(t, calls, 1)
	assert.Equal(t, eventbus.TopicUserMirror(f.project.ID, f.user.ID), calls[0].topic)
	assert.Equal(t, "answer", calls[0].msg.Msg)
	assert.Equal(t, "agent:"+f.agent.Slug, calls[0].msg.Sender)
	assert.Empty(t, calls[0].msg.Metadata)
	assert.Empty(t, f.main.got(), "only one bot gets the reply")
	assert.Empty(t, f.old.got())

	res, err := f.s.ListMessages(context.Background(), store.MessageFilter{ConversationID: f.conv.ID, SenderID: f.agent.ID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Len(t, res.Items, 1, "the mirror is not stored")
}

func TestDMMirror_NoCopyOfAReplyAlreadySentToTheBot(t *testing.T) {
	f := dmMirrorSetup(t)
	f.seed(t, "telegram-lead", time.Minute)
	require.Equal(t, "telegram-lead", f.reply(t, "answer"))
	calls := f.lead.got()
	require.Len(t, calls, 1)
	assert.Equal(t, eventbus.TopicUserMessages(f.project.ID, f.user.ID), calls[0].topic)
	assert.Empty(t, f.main.got())
}

func TestDMMirror_NothingWithoutBindingOrSetting(t *testing.T) {
	f := dmMirrorSetup(t)
	f.seed(t, "discord", 2*time.Minute) // cannot mirror
	f.seed(t, "web", time.Minute)
	f.reply(t, "one")
	f.srv.SetDMMirror(false)
	f.seed(t, "telegram-lead", 3*time.Minute)
	f.reply(t, "two")
	assert.Empty(t, f.main.got())
	assert.Empty(t, f.lead.got())
	assert.Empty(t, f.old.got())
}

func TestDMMirror_CreationChannelOnlyForTheCreator(t *testing.T) {
	f := dmMirrorSetup(t)
	ctx := context.Background()
	agent := *f.agent
	agent.Annotations = map[string]string{annotationDMMirrorChannel: "telegram-lead"}
	assert.Empty(t, f.srv.dmMirrorTarget(ctx, &agent, f.user.ID, f.conv.ID), "not the creator")
	agent.CreatedBy = f.user.ID
	assert.Equal(t, "telegram-lead", f.srv.dmMirrorTarget(ctx, &agent, f.user.ID, f.conv.ID))
	agent.Annotations[annotationDMMirrorChannel] = "discord"
	assert.Empty(t, f.srv.dmMirrorTarget(ctx, &agent, f.user.ID, f.conv.ID), "a channel that cannot mirror")

	next := keepPersistenceStamp(map[string]string{annotationDMMirrorChannel: "telegram"}, map[string]string{annotationDMMirrorChannel: "telegram-lead"})
	assert.Equal(t, "telegram", next[annotationDMMirrorChannel], "an update cannot change it")
	next = keepPersistenceStamp(nil, map[string]string{annotationDMMirrorChannel: "telegram-lead"})
	assert.Empty(t, next[annotationDMMirrorChannel], "an update cannot set it")
}

func TestDMMirror_StampFromAuthenticatedPlugin(t *testing.T) {
	f := dmMirrorSetup(t)
	ctx := context.Background()
	rb := &store.RuntimeBroker{ID: api.NewUUID(), Name: "plugin-lead", Slug: "plugin-lead", Status: "online",
		Labels: map[string]string{pluginBrokerLabel: "telegram-lead"}}
	require.NoError(t, f.s.CreateRuntimeBroker(ctx, rb))

	a := &store.Agent{}
	f.srv.stampDMMirrorChannel(ctx, a)
	assert.Empty(t, a.Annotations, "not created by a plugin")
	f.srv.stampDMMirrorChannel(contextWithBrokerIdentity(ctx, NewBrokerIdentity(rb.ID)), a)
	assert.Equal(t, "telegram-lead", a.Annotations[annotationDMMirrorChannel])
}

func TestDMMirror_RefusesAnotherConversation(t *testing.T) {
	f := dmMirrorSetup(t)
	f.seed(t, "telegram-lead", time.Minute)
	other := api.NewUUID()
	msg := &store.Message{ID: api.NewUUID(), Channel: "web", ConversationID: f.conv.ID, Msg: "x", Type: messages.TypeInstruction}
	ctx := context.Background()
	f.srv.mirrorDM(ctx, f.conv.ExternalRef, f.agent, other, msg, nil)
	stranger := *f.agent
	stranger.ID = other
	f.srv.mirrorDM(ctx, f.conv.ExternalRef, &stranger, f.user.ID, msg, nil)
	f.srv.mirrorDM(ctx, "topic-key", f.agent, f.user.ID, msg, nil)
	state := *msg
	state.Type = messages.TypeStateChange
	f.srv.mirrorDM(ctx, f.conv.ExternalRef, f.agent, f.user.ID, &state, nil)
	assert.Empty(t, f.lead.got())

	f.srv.mirrorDM(ctx, f.conv.ExternalRef, f.agent, f.user.ID, msg, []string{"/workspace/secret/report.pdf"})
	calls := f.lead.got()
	require.Len(t, calls, 1)
	assert.Equal(t, []string{"report.pdf"}, calls[0].msg.Attachments, "names only, no paths")
}

func TestDMMirror_WebMessageAndHistory(t *testing.T) {
	f := dmMirrorSetup(t)
	ctx := context.Background()
	f.agent.CreatedBy, f.agent.OwnerID = f.user.ID, f.user.ID
	require.NoError(t, f.s.UpdateAgent(ctx, f.agent))
	f.seed(t, "telegram-lead", time.Minute)
	require.NoError(t, f.s.CreateMessage(ctx, &store.Message{ID: api.NewUUID(), ProjectID: f.project.ID,
		Sender: "agent:" + f.agent.Slug, SenderID: f.agent.ID, Recipient: "user:" + f.user.Email, RecipientID: f.user.ID,
		AgentID: f.agent.ID, Msg: "agent is idle", Type: messages.TypeStateChange, ConversationID: f.conv.ID, CreatedAt: time.Now()}))

	path := "/api/v1/chat/conversations/" + url.PathEscape(f.conv.ExternalRef) + "/messages"
	f.srv.SetDispatcher(&createAgentDispatcher{})
	rec := doRequestAsUser(t, f.srv, f.user, http.MethodPost, path, map[string]any{"content": "from the web"})
	require.Less(t, rec.Code, 300, rec.Body.String())
	require.Eventually(t, func() bool { return len(f.lead.got()) == 1 }, 5*time.Second, 20*time.Millisecond)
	call := f.lead.got()[0]
	assert.Equal(t, "from the web", call.msg.Msg)
	assert.Equal(t, "agent:"+f.agent.Slug, call.msg.Recipient)
	assert.Equal(t, eventbus.TopicUserMirror(f.project.ID, f.user.ID), call.topic)
	assert.Empty(t, f.main.got())

	history := func() string {
		rec := doRequestAsUser(t, f.srv, f.user, http.MethodGet, path, nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.True(t, json.Valid(rec.Body.Bytes()))
		return rec.Body.String()
	}
	on := history()
	assert.Contains(t, on, "from the web")
	assert.Contains(t, on, "user says hi via telegram-lead")
	assert.NotContains(t, on, "agent is idle")
	f.srv.SetDMMirror(false)
	off := history()
	assert.Contains(t, off, "from the web")
	assert.NotContains(t, off, "user says hi via telegram-lead")
}
