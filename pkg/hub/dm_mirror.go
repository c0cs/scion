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

package hub

import (
	"context"
	"path"
	"slices"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Direct message mirroring (server.message_broker.dm_mirror).
//
// A user can write to an agent from the web chat and from an external chat,
// for example a Telegram bot. Each message belongs to one channel, so without
// mirroring either side shows only a part of the conversation. With mirroring
// on, the web chat lists the messages of the external channels too, and what
// is said on the web is copied to the external chat the user last wrote to
// this agent from.
//
// The hub alone picks the target: the user is a participant of the DM key,
// the channel comes from the stored messages of that user or from the plugin
// that authenticated the creation of the agent. Nothing an agent puts in a
// message changes it. The plugin delivers a mirrored message only to that
// user's private chat.

// annotationDMMirrorChannel is the channel an agent was created from. It
// applies only to the agent's creator, until that user writes to the agent
// from an external chat. Only the hub writes it.
const annotationDMMirrorChannel = "scion.dev/dm-mirror-channel"

// dmMirrorTimeout bounds one mirrored publish.
const dmMirrorTimeout = 10 * time.Second

const webChatChannel = "web"

// SetDMMirror turns direct message mirroring on or off.
func (s *Server) SetDMMirror(on bool) { s.dmMirror.Store(on) }

// dmMirrorChannels returns the channels that take mirrored direct messages,
// or nil when mirroring is off.
func (s *Server) dmMirrorChannels() []string {
	if !s.dmMirror.Load() {
		return nil
	}
	bp := s.GetMessageBrokerProxy()
	if bp == nil {
		return nil
	}
	var out []string
	for _, ch := range bp.ListChannels() {
		if key := ch.RoutingKey(); ch.DMMirror && key != webChatChannel {
			out = append(out, key)
		}
	}
	return out
}

// limitDMToChatChannels widens the web-only scope of a DM read to the
// mirrored channels. Rows with no channel (state changes and other
// notifications) stay out.
func (s *Server) limitDMToChatChannels(channel *string, channels *[]string) {
	if *channel != webChatChannel {
		return
	}
	if mirrored := s.dmMirrorChannels(); len(mirrored) > 0 {
		*channel = ""
		*channels = append([]string{webChatChannel}, mirrored...)
	}
}

// dmMessageScope is nativeDMMessageScope with the mirrored channels.
func (s *Server) dmMessageScope() store.LatestMessageOptions {
	scope := nativeDMMessageScope
	s.limitDMToChatChannels(&scope.Channel, &scope.Channels)
	return scope
}

// stampDMMirrorChannel records the channel of the plugin that authenticated
// the creation of agent, if that channel takes mirrored messages.
func (s *Server) stampDMMirrorChannel(ctx context.Context, agent *store.Agent) {
	channels := s.dmMirrorChannels()
	broker := GetBrokerIdentityFromContext(ctx)
	if len(channels) == 0 || broker == nil {
		return
	}
	rb, err := s.store.GetRuntimeBroker(ctx, broker.ID())
	if err != nil || rb == nil {
		return
	}
	name := rb.Labels[pluginBrokerLabel]
	if name == "" {
		return
	}
	for _, ch := range s.GetMessageBrokerProxy().ListChannels() {
		if ch.Name == name && slices.Contains(channels, ch.RoutingKey()) {
			if agent.Annotations == nil {
				agent.Annotations = map[string]string{}
			}
			agent.Annotations[annotationDMMirrorChannel] = ch.RoutingKey()
			return
		}
	}
}

// dmMirrorTarget returns the external channel on which userID talks to agent,
// or "" when there is none.
func (s *Server) dmMirrorTarget(ctx context.Context, agent *store.Agent, userID, conversationID string) string {
	channels := s.dmMirrorChannels()
	if len(channels) == 0 {
		return ""
	}
	res, err := s.store.ListMessages(ctx,
		store.MessageFilter{ConversationID: conversationID, SenderID: userID, Channels: channels},
		store.ListOptions{Limit: 1, SkipTotalCount: true})
	if err != nil {
		s.messageLog.Error("DM mirror: failed to look up the user's channel", "conversation_id", conversationID, "error", err)
		return ""
	}
	if res != nil && len(res.Items) > 0 {
		return res.Items[0].Channel
	}
	created := agent.Annotations[annotationDMMirrorChannel]
	if (agent.CreatedBy == userID || agent.OwnerID == userID) && slices.Contains(channels, created) {
		return created
	}
	return ""
}

// mirrorDM copies one stored web message of the DM between agent and userID
// to the user's external chat. dmKey must be the key of exactly that DM.
// Failures are logged only: the message itself is already delivered.
func (s *Server) mirrorDM(ctx context.Context, dmKey string, agent *store.Agent, userID string, msg *store.Message, attachments []string) {
	if !s.dmMirror.Load() || agent == nil || userID == "" || msg == nil ||
		msg.Channel != webChatChannel || msg.ConversationID == "" || (msg.Msg == "" && len(attachments) == 0) {
		return
	}
	switch msg.Type {
	case messages.TypeStateChange, messages.TypeSystem, messages.TypeAssistantReply:
		return
	}
	if want, err := messages.DMConversationKey("agent", agent.ID, "user", userID); err != nil || want != dmKey {
		return
	}
	bp := s.GetMessageBrokerProxy()
	if bp == nil {
		return
	}
	fanout, ok := bp.bus.(*eventbus.FanOutEventBus)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dmMirrorTimeout)
	defer cancel()
	channel := s.dmMirrorTarget(ctx, agent, userID, msg.ConversationID)
	if channel == "" {
		return
	}

	// A fresh message: sender metadata and attachment paths are not copied,
	// so neither can steer the plugin or make it open a file.
	mirrored := &messages.StructuredMessage{
		Version:     messages.Version,
		Timestamp:   msg.CreatedAt.UTC().Format(time.RFC3339Nano),
		Sender:      msg.Sender,
		SenderID:    msg.SenderID,
		Recipient:   msg.Recipient,
		RecipientID: msg.RecipientID,
		Msg:         msg.Msg,
		Type:        msg.Type,
		Urgent:      msg.Urgent,
		Channel:     channel,
	}
	for _, a := range attachments {
		mirrored.Attachments = append(mirrored.Attachments, path.Base(a))
	}
	if err := fanout.PublishDMMirror(ctx, channel, agent.ProjectID, userID, mirrored); err != nil {
		s.messageLog.Warn("DM mirror: publish failed", "message_id", msg.ID, "agent_id", agent.ID, "channel", channel, "error", err)
		return
	}
	s.messageLog.Info("DM mirrored", "message_id", msg.ID, "agent_id", agent.ID, "channel", channel)
}
