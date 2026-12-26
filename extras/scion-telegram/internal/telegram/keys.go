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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Plugin config keys of the /key command (connecting a person's own model
// key through a key broker service), with environment fallbacks.
const (
	envKeysURL             = "SCION_TELEGRAM_KEYS_URL"
	envKeysTokenFile       = "SCION_TELEGRAM_KEYS_TOKEN_FILE"
	configKeyKeysURL       = "keys_url"
	configKeyKeysTokenFile = "keys_token_file"
	// configKeyKeysPersonHeader names the request header that carries the
	// linked user's email to the key broker.
	configKeyKeysPersonHeader = "keys_person_header"
	defaultKeysPersonHeader   = "X-Person-Email"
)

const (
	keyMaxExpiresIn  = 1800
	keyPollInterval  = 10 * time.Second
	keyUnavailable   = "Connecting your own key is unavailable right now."
	keyGroupRefusal  = "Connecting your own key works only in a direct chat with the bot"
	keyHint          = "Commands: /key, /key chatgpt, /key off claude, /key off chatgpt."
	keyGenericFailed = "That did not work, please try again later."
)

// keyBroker talks to the trusted key-broker API and keeps the
// per-user state of /key (running ChatGPT login).
type keyBroker struct {
	baseURL   string
	tokenFile string
	// personHeader carries the user email in each request.
	personHeader string
	client       *http.Client

	pollInterval time.Duration

	ctx    context.Context
	cancel context.CancelFunc

	mu    sync.Mutex
	flows map[int64]struct{} // telegram user IDs with a running ChatGPT login
}

func newKeyBroker(baseURL, tokenFile, personHeader string) *keyBroker {
	if personHeader == "" {
		personHeader = defaultKeysPersonHeader
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &keyBroker{
		ctx:          ctx,
		cancel:       cancel,
		baseURL:      strings.TrimRight(baseURL, "/"),
		tokenFile:    tokenFile,
		personHeader: personHeader,
		client:       &http.Client{Timeout: 15 * time.Second},
		pollInterval: keyPollInterval,
		flows:        map[int64]struct{}{},
	}
}

// stop cancels running ChatGPT logins (broker Close or reconfigure).
func (k *keyBroker) stop() {
	if k != nil {
		k.cancel()
	}
}

type personKey struct {
	Provider string `json:"provider"`
	Kind     string `json:"kind"`
	State    string `json:"state"`
}

type keyLink struct {
	URL       string `json:"url"`
	ExpiresIn int    `json:"expires_in"`
}

type deviceLogin struct {
	VerificationURL string `json:"verification_url"`
	UserCode        string `json:"user_code"`
	ExpiresIn       int    `json:"expires_in"`
}

// call performs one broker request and returns the status and body.
func (k *keyBroker) call(ctx context.Context, method, path, email, body string) (int, []byte, error) {
	tok, err := os.ReadFile(k.tokenFile)
	if err != nil {
		return 0, nil, fmt.Errorf("read keys token file: %w", err)
	}
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, k.baseURL+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	req.Header.Set(k.personHeader, email)
	if body != "" {
		req.Header.Set("Content-Type", "text/plain")
	}
	resp, err := k.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	return resp.StatusCode, b, nil
}

func (k *keyBroker) list(ctx context.Context, email string) ([]personKey, int, error) {
	st, b, err := k.call(ctx, http.MethodGet, "/v1/person-keys", email, "")
	if err != nil || st != http.StatusOK {
		return nil, st, err
	}
	var keys []personKey
	if err := json.Unmarshal(b, &keys); err != nil {
		return nil, st, err
	}
	return keys, st, nil
}

// link asks the broker for a short-lived page on which the person enters the
// key, so that the key never passes through Telegram.
func (k *keyBroker) link(ctx context.Context, email string) (keyLink, int, error) {
	var l keyLink
	st, b, err := k.call(ctx, http.MethodPost, "/v1/person-keys/link", email, "")
	if err != nil || st != http.StatusOK {
		return l, st, err
	}
	if err := json.Unmarshal(b, &l); err != nil {
		return l, st, err
	}
	if !strings.HasPrefix(l.URL, "https://") || l.ExpiresIn <= 0 {
		return l, st, fmt.Errorf("bad key link response")
	}
	return l, st, nil
}

// keyRefusalText maps a broker status to a user-facing sentence.
func keyRefusalText(status int) string {
	switch status {
	case http.StatusForbidden:
		return "This is not available for your account."
	case http.StatusNotFound:
		return "You are not in the list of users of this assistant. Ask an administrator."
	}
	return keyGenericFailed
}

func keyStateText(keys []personKey, provider string) string {
	for _, k := range keys {
		if k.Provider != provider {
			continue
		}
		switch k.State {
		case "", "ready":
			return "connected"
		case "pending":
			return "login not completed"
		case "unreadable":
			return "the saved key cannot be read, please save it again"
		}
		return "not connected"
	}
	return "not connected"
}

// handleKey implements /key. It returns true when the message was handled.
func (h *CommandHandler) handleKey(msg *TGMessage) {
	chatID := msg.Chat.ID
	if isGroupChat(chatID) {
		h.reply(chatID, keyGroupRefusal)
		return
	}
	if h.keys == nil {
		h.reply(chatID, keyUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	mapping, _, ok := h.requireLinkedSender(ctx, msg)
	if !ok {
		return
	}
	email := mapping.ScionEmail
	uid := msg.From.ID

	fields := strings.Fields(msg.Text)
	args := fields[1:]
	k := h.keys

	switch {
	case len(args) == 0 || (strings.EqualFold(args[0], "claude") && len(args) == 1):
		keys, st, err := k.list(ctx, email)
		if err != nil || st != http.StatusOK {
			h.keyFail(chatID, st, err)
			return
		}
		status := fmt.Sprintf("Claude: %s. ChatGPT / OpenAI: %s.", keyStateText(keys, "anthropic"), keyStateText(keys, "openai"))
		l, st, err := k.link(ctx, email)
		if st == http.StatusNotFound && err == nil { // the broker has no key page
			h.reply(chatID, status+"\n"+keyHint)
			return
		}
		if err != nil || st != http.StatusOK {
			h.keyFail(chatID, st, err)
			return
		}
		h.reply(chatID, fmt.Sprintf("%s\nOpen this page to save or remove your key: %s\nThe link is only for you and is valid for %d min. Do not send the key here.",
			status, l.URL, (l.ExpiresIn+59)/60))
	case strings.EqualFold(args[0], "chatgpt") && len(args) == 1:
		h.startChatGPT(ctx, chatID, uid, email)
	case strings.EqualFold(args[0], "off") && len(args) == 2:
		provider := ""
		switch strings.ToLower(args[1]) {
		case "claude":
			provider = "anthropic"
		case "chatgpt":
			provider = "openai"
		}
		if provider == "" {
			h.reply(chatID, keyHint)
			return
		}
		st, _, err := k.call(ctx, http.MethodDelete, "/v1/person-keys/"+provider, email, "")
		if err != nil || st != http.StatusNoContent {
			h.keyFail(chatID, st, err)
			return
		}
		h.reply(chatID, "Disconnected")
	default:
		h.reply(chatID, keyHint)
	}
}

func (h *CommandHandler) keyFail(chatID int64, status int, err error) {
	if err != nil {
		h.log.Warn("key broker request failed", "error", err)
	}
	h.reply(chatID, keyRefusalText(status))
}

func (h *CommandHandler) startChatGPT(ctx context.Context, chatID, uid int64, email string) {
	k := h.keys
	k.mu.Lock()
	if _, busy := k.flows[uid]; busy {
		k.mu.Unlock()
		h.reply(chatID, "A ChatGPT login is already in progress, finish it with the link from the previous message.")
		return
	}
	k.flows[uid] = struct{}{}
	k.mu.Unlock()

	st, b, err := k.call(ctx, http.MethodPost, "/v1/person-keys/device", email, "")
	var dl deviceLogin
	if err == nil && st == http.StatusOK {
		if jerr := json.Unmarshal(b, &dl); jerr != nil || dl.VerificationURL == "" || dl.UserCode == "" {
			err = fmt.Errorf("bad device login response")
		}
	} else if err == nil {
		err = fmt.Errorf("device login status %d", st)
	}
	if err != nil {
		k.mu.Lock()
		delete(k.flows, uid)
		k.mu.Unlock()
		h.keyFail(chatID, st, err)
		return
	}
	if dl.ExpiresIn <= 0 {
		dl.ExpiresIn = 600
	}
	if dl.ExpiresIn > keyMaxExpiresIn {
		dl.ExpiresIn = keyMaxExpiresIn
	}
	mins := (dl.ExpiresIn + 59) / 60
	h.reply(chatID, fmt.Sprintf("Open %s and enter the code %s. The code is valid for %d min.", dl.VerificationURL, dl.UserCode, mins))

	go func() {
		defer func() {
			k.mu.Lock()
			delete(k.flows, uid)
			k.mu.Unlock()
		}()
		pctx, cancel := context.WithTimeout(k.ctx, time.Duration(dl.ExpiresIn)*time.Second)
		defer cancel()
		t := time.NewTicker(k.pollInterval)
		defer t.Stop()
		for {
			select {
			case <-pctx.Done():
				if k.ctx.Err() != nil {
					return // broker closed or reconfigured
				}
				h.reply(chatID, "Login not completed, please try again")
				return
			case <-t.C:
			}
			keys, _, err := k.list(pctx, email)
			if err != nil {
				continue
			}
			for _, key := range keys {
				if key.Provider != "openai" {
					continue
				}
				switch key.State {
				case "", "ready":
					h.reply(chatID, "ChatGPT connected")
					return
				case "pending":
				default: // denied, expired, ...
					h.reply(chatID, "Login was denied or expired, please try again")
					return
				}
			}
		}
	}()
}

const (
	keyLooksLikeKeyReply = "This looks like a key. The message was deleted. Keys are never accepted in the chat: send /key in a direct chat and enter the key on the page that opens. If others could see the message, replace the key with a new one."
	keyRemoved           = "[message with a key]"
	keyDeleteFailed      = "This looks like a key and I could not delete the message. Please delete it yourself and replace the key with a new one."
)

// keyPattern finds provider API keys: "sk-" at the start of a word and at
// least 16 key characters after it.
var keyPattern = regexp.MustCompile(`(?:^|[^A-Za-z0-9])sk-([A-Za-z0-9_-]{16,})`)

// looksLikeKey reports whether text contains a model provider key: any
// "sk-ant-" token, or an "sk-" token with a digit or an upper-case letter
// (which tells keys from hyphenated words).
func looksLikeKey(text string) bool {
	if strings.Contains(text, "sk-ant-") {
		return true
	}
	for _, m := range keyPattern.FindAllStringSubmatch(text, -1) {
		if strings.ContainsAny(m[1], "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ") {
			return true
		}
	}
	return false
}

// HandleKeyInput runs before command and agent routing, in every chat. A
// message that contains a model provider key is deleted and never passed on,
// stored or logged. A key in the replied-to or quoted message is only blanked:
// the new message is ordinary, but the quote would carry the key to the agent.
func (h *CommandHandler) HandleKeyInput(msg *TGMessage) bool {
	if msg == nil {
		return false
	}
	if r := msg.ReplyToMessage; r != nil {
		if looksLikeKey(r.Text) {
			r.Text = keyRemoved
		}
		if looksLikeKey(r.Caption) {
			r.Caption = keyRemoved
		}
	}
	// A quote may hold only a part of the key, so it goes with the original.
	if msg.Quote != nil && (looksLikeKey(msg.Quote.Text) || (msg.ReplyToMessage != nil && (msg.ReplyToMessage.Text == keyRemoved || msg.ReplyToMessage.Caption == keyRemoved))) {
		msg.Quote.Text = keyRemoved
	}
	if msg.From == nil || !(looksLikeKey(msg.Text) || looksLikeKey(msg.Caption)) {
		return false
	}
	chatID := msg.Chat.ID
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	deleted := h.api.DeleteMessage(ctx, chatID, msg.MessageID) == nil
	msg.Text, msg.Caption = "", ""
	if deleted {
		h.reply(chatID, keyLooksLikeKeyReply)
	} else {
		h.log.Warn("failed to delete key message", "chat_id", chatID)
		h.reply(chatID, keyDeleteFailed)
	}
	return true
}
