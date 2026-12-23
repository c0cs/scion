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
	"path"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

// publishDMMirror sends one message of a direct conversation that took place
// on another channel (the web chat) to the user's private chat with the bot.
// The hub names the user in the topic. The chat is always that user's private
// chat: message metadata, remembered chats and group links are not consulted,
// and an unlinked user, or one who cannot read the project, gets nothing.
func (b *TelegramBrokerV2) publishDMMirror(ctx context.Context, api *TelegramAPIClient, sq *SendQueue, store Store, hubClient HubClient, projectID, userID string, msg *messages.StructuredMessage) error {
	if msg == nil || store == nil {
		return nil
	}
	mapping, err := store.GetUserMappingByScionUserID(ctx, userID)
	if err != nil {
		return fmt.Errorf("look up linked user: %w", err)
	}
	if mapping == nil || mapping.ScionUserID != userID {
		b.log.Debug("Mirrored message not sent: user is not linked", "project_id", projectID)
		return nil
	}
	if ok, reason := b.recipientCanReadProject(ctx, hubClient, mapping, projectID); !ok {
		b.logReadDenial("Mirrored message not sent", reason, projectID)
		return nil
	}
	// A Telegram user ID is also the ID of the private chat; groups are negative.
	chatID, err := strconv.ParseInt(mapping.TelegramUserID, 10, 64)
	if err != nil || chatID <= 0 {
		return fmt.Errorf("linked user has no private chat")
	}

	out := *msg
	for _, a := range msg.Attachments {
		out.Msg = strings.TrimSpace(out.Msg + "\n📎 " + path.Base(a))
	}
	slug, fromAgent := strings.CutPrefix(msg.Sender, "agent:")
	var text string
	if fromAgent {
		text = FormatMessageV2(&out, slug, mapping.TelegramUsername)
	} else {
		var ok bool
		if slug, ok = strings.CutPrefix(msg.Recipient, "agent:"); !ok {
			return nil
		}
		// The agent comes first so that a reply to this message reaches it
		// (extractAgentFromBotMessage).
		text = truncateMessage(fmt.Sprintf("🤖 %s ← you (web)\n\n%s", slug, out.Msg))
	}
	if slug == "" {
		return nil
	}

	if sq != nil {
		_, err = sq.Send(ctx, chatID, text, "", nil, 0)
	} else {
		_, err = api.SendMessage(ctx, chatID, text, "")
	}
	if err != nil {
		return fmt.Errorf("send mirrored message: %w", err)
	}
	b.rememberDMTarget(mapping.TelegramUserID, projectID, slug)
	// Local feature: Forgejo commit-file links of the agent's project go out as documents after the text.
	if b.forgejo != nil && fromAgent {
		docs := b.collectForgejoDocs(ctx, b.forgejo, msg.Msg, projectID, b.resolveProjectSlug(ctx, store, projectID))
		b.sendForgejoDocs(ctx, api, []int64{chatID}, docs, nil)
	}
	return nil
}
