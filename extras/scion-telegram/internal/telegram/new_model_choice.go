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
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// When /new has no template= and the template it would use has a twin for
// the other model, the bot asks which model to take before creating.

const (
	// templatePairsEnv names the optional environment variable that lists
	// the model twins: "claude-template=codex-template,...". The plugin
	// config key template_pairs wins over it.
	templatePairsEnv = "SCION_TELEGRAM_TEMPLATE_PAIRS"

	newChoicePrefix = "newtpl:"
	newChoiceTTL    = 10 * time.Minute
	newChoiceMax    = 200
	newChoiceExpiry = "This choice expired, send /new again."
)

// templatePair parses a templatePairsEnv value and returns the pair of a
// template, whichever side it is on. Malformed entries are ignored.
func templatePair(spec, template string) (claude, codex string, ok bool) {
	if template == "" {
		return "", "", false
	}
	for _, item := range strings.Split(spec, ",") {
		l, r, found := strings.Cut(strings.TrimSpace(item), "=")
		l, r = strings.TrimSpace(l), strings.TrimSpace(r)
		if !found || l == "" || r == "" || strings.ContainsAny(l+r, " \t\r\n=:") {
			continue
		}
		if template == l || template == r {
			return l, r, true
		}
	}
	return "", "", false
}

// pendingNewChoice is a /new waiting for the model choice.
type pendingNewChoice struct {
	created       time.Time
	chatID        int64
	threadID      int64
	userID        int64
	projectID     string
	projectSlug   string
	name, task    string
	defaultBroker string
	mode          string
	leadSpec      string
	claude, codex string
	replyTo       int64

	// card marks a lead card (lead_card.go): the asking agent, the project the
	// agent lives in, and the human's principal at the time of the card.
	card                                    bool
	askerSlug, askerProject, askerLabel, pr string
}

// newChoiceState holds the pairs config and the pending requests. The zero
// value is ready to use.
type newChoiceState struct {
	pairs   string // template_pairs plugin config; empty falls back to the environment
	mu      sync.Mutex
	pending map[string]*pendingNewChoice
	order   []string
}

func (s *newChoiceState) pairSpec() string {
	if s.pairs != "" {
		return s.pairs
	}
	return os.Getenv(templatePairsEnv)
}

// dropExpiredLocked removes expired entries; s.mu must be held.
func (s *newChoiceState) dropExpiredLocked() {
	kept := s.order[:0]
	for _, id := range s.order {
		p, ok := s.pending[id]
		if !ok {
			continue
		}
		if time.Since(p.created) > newChoiceTTL {
			delete(s.pending, id)
			continue
		}
		kept = append(kept, id)
	}
	s.order = kept
}

func (s *newChoiceState) add(p *pendingNewChoice) string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	id := hex.EncodeToString(b)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil {
		s.pending = make(map[string]*pendingNewChoice)
	}
	s.dropExpiredLocked()
	for len(s.order) >= newChoiceMax {
		delete(s.pending, s.order[0])
		s.order = s.order[1:]
	}
	p.created = time.Now()
	s.pending[id] = p
	s.order = append(s.order, id)
	return id
}

// peek returns a live entry without removing it.
func (s *newChoiceState) peek(id string) *pendingNewChoice {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropExpiredLocked()
	return s.pending[id]
}

// take removes and returns a live entry, so a second press finds nothing.
func (s *newChoiceState) take(id string) *pendingNewChoice {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropExpiredLocked()
	p := s.pending[id]
	delete(s.pending, id)
	return p
}

// templateSettings returns the role and broker for a template: the role from
// the template roles setting, the broker from template_brokers or else the
// project default broker.
func (h *CommandHandler) templateSettings(template, defaultBroker, mode string) (role, broker string) {
	role = templateRole(os.Getenv(templateRolesEnv), template)
	if mode == modeMain && role == "full" {
		role = ""
	}
	broker = defaultBroker
	brokerSpec := h.templateBrokers
	if brokerSpec == "" {
		brokerSpec = os.Getenv(templateBrokersEnv)
	}
	if b := templateBroker(brokerSpec, template); b != "" {
		broker = b
	}
	return role, broker
}

// modeAndLeadSpec returns the bot mode and lead templates: the handler
// config, else the environment.
func (h *CommandHandler) modeAndLeadSpec() (mode, leadSpec string) {
	if h.mode != "" {
		return h.mode, h.leadTemplates
	}
	return os.Getenv(modeEnv), os.Getenv(leadTemplatesEnv)
}

// askNewModel sends the model question when template has a twin. It returns
// true when it did, so /new must not create yet.
func (h *CommandHandler) askNewModel(msg *TGMessage, template, projectID, projectSlug, name, task, defaultBroker, mode, leadSpec string) bool {
	chatID := msg.Chat.ID
	if msg.From == nil {
		return false
	}
	if groupTemplateFor(os.Getenv(groupTemplatesEnv), projectSlug, projectID) != "" && isGroupChat(chatID) {
		return false
	}
	claude, codex, ok := templatePair(h.newChoice.pairSpec(), template)
	if !ok {
		return false
	}
	if mode == modeMain && (isLeadTemplate(leadSpec, claude) || isLeadTemplate(leadSpec, codex)) {
		return false
	}
	if mode == modeLead {
		// Lead bot: ask only when both sides are lead templates of the project.
		if _, _, ok := leadTemplateNamed(leadSpec, projectSlug, claude); !ok {
			return false
		}
		if _, _, ok := leadTemplateNamed(leadSpec, projectSlug, codex); !ok {
			return false
		}
	}
	id := h.newChoice.add(&pendingNewChoice{
		chatID: chatID, threadID: msg.MessageThreadID, userID: msg.From.ID, replyTo: msg.MessageID,
		projectID: projectID, projectSlug: projectSlug, name: name, task: task,
		defaultBroker: defaultBroker, mode: mode, leadSpec: leadSpec, claude: claude, codex: codex,
	})
	kb := &InlineKeyboardMarkup{InlineKeyboard: [][]InlineKeyboardButton{{
		{Text: "1. Claude", CallbackData: newChoicePrefix + id + ":1"},
		{Text: "2. Codex", CallbackData: newChoicePrefix + id + ":2"},
	}}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var opts []SendOption
	if msg.MessageThreadID != 0 {
		opts = append(opts, SendOption{MessageThreadID: msg.MessageThreadID})
	}
	if _, err := h.api.SendMessageWithKeyboard(ctx, chatID, "Which model?", "", kb, msg.MessageID, opts...); err != nil {
		h.log.Error("Failed to send model question", "chat_id", chatID, "error", err)
		h.newChoice.take(id)
		return false // fall back to the default template
	}
	return true
}

// handleNewChoice handles a press of a newtpl:<id>:<1|2> button.
func (h *CommandHandler) handleNewChoice(ctx context.Context, cb *CallbackQuery) {
	answer := func(text string, alert bool) {
		if err := h.api.AnswerCallbackQuery(ctx, cb.ID, text, alert); err != nil {
			h.log.Error("Failed to answer callback query", "error", err)
		}
	}
	parts := strings.Split(strings.TrimPrefix(cb.Data, newChoicePrefix), ":")
	if len(parts) != 2 || cb.Message == nil || cb.From == nil {
		answer(newChoiceExpiry, false)
		return
	}
	chatID, msgID := cb.Message.Chat.ID, cb.Message.MessageID
	p := h.newChoice.peek(parts[0])
	if p == nil || p.card || (parts[1] != "1" && parts[1] != "2") {
		// Do not edit the message: a fast second press must not overwrite
		// the "Model: ..." text of the first.
		answer(newChoiceExpiry, false)
		return
	}
	if cb.From.ID != p.userID {
		answer("Only the person who sent /new can choose.", true)
		return
	}
	if p = h.newChoice.take(parts[0]); p == nil {
		answer(newChoiceExpiry, false)
		return
	}
	template, label := p.claude, "Claude"
	if parts[1] == "2" {
		template, label = p.codex, "Codex"
	}
	answer("", false)
	if isGroupChat(p.chatID) {
		link, err := h.store.GetGroupLink(ctx, p.chatID)
		if err != nil || link == nil || link.ProjectID != p.projectID {
			h.reply(p.chatID, newChoiceExpiry)
			return
		}
	}
	if p.mode == modeMain && isLeadTemplate(p.leadSpec, template) {
		h.reply(p.chatID, "Lead agents start in the lead bot.")
		return
	}
	role, broker := "", ""
	if p.mode == modeLead {
		// The lead bot creates only lead templates of the project, checked
		// against the current config, with their broker and role full.
		curMode, curSpec := h.modeAndLeadSpec()
		var ok bool
		if broker, ok = "", false; curMode == modeLead {
			_, broker, ok = leadTemplateNamed(curSpec, p.projectSlug, template)
		}
		if !ok {
			h.reply(p.chatID, fmt.Sprintf("Template %q is not allowed in %s.", template, p.projectSlug))
			return
		}
		role = "full"
	}
	if _, err := h.api.EditMessageText(ctx, chatID, msgID, "Model: "+label, "", &InlineKeyboardMarkup{InlineKeyboard: [][]InlineKeyboardButton{}}); err != nil {
		h.log.Warn("Failed to edit model question", "error", err)
	}

	creator, ok := h.hubClient.(AgentCreator)
	if !ok {
		h.reply(p.chatID, "Agent creation is not available.")
		return
	}
	cctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	mapping, err := h.store.GetUserMapping(cctx, strconv.FormatInt(p.userID, 10))
	if err != nil || mapping == nil || linkedUserPrincipal(mapping) == "" {
		h.reply(p.chatID, registerHint)
		return
	}
	if p.mode != modeLead {
		role, broker = h.templateSettings(template, p.defaultBroker, p.mode)
	}
	h.createNewAgent(cctx, p.chatID, creator, mapping, linkedUserPrincipal(mapping), p.projectID, p.projectSlug, p.name, template, p.task, role, broker)
}
