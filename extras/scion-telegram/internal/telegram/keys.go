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
	"strconv"
	"strings"
	"sync"
	"time"
)

// Plugin config keys of the /key command (subscription connect via the
// door key broker).
const (
	configKeyKeysURL       = "keys_url"
	configKeyKeysTokenFile = "keys_token_file"
)

const (
	keyTokenWait     = 10 * time.Minute
	keyPollInterval  = 10 * time.Second
	keyUnavailable   = "Подключение подписки сейчас недоступно."
	keyGroupRefusal  = "Подключение подписки — только в личном чате с ботом"
	keyHint          = "Команды: /key claude, /key chatgpt, /key off claude, /key off chatgpt."
	keyGenericFailed = "Не получилось, попробуйте позже."
)

// keyBroker talks to the trusted key-broker API of door and keeps the
// per-user state of /key (pending Claude token, running ChatGPT login).
type keyBroker struct {
	baseURL   string
	tokenFile string
	client    *http.Client

	tokenWait    time.Duration
	pollInterval time.Duration

	mu      sync.Mutex
	pending map[int64]keyPending // telegram user ID -> awaited Claude token
	flows   map[int64]struct{}   // telegram user IDs with a running ChatGPT login
}

type keyPending struct {
	chatID  int64
	expires time.Time
}

func newKeyBroker(baseURL, tokenFile string) *keyBroker {
	return &keyBroker{
		baseURL:      strings.TrimRight(baseURL, "/"),
		tokenFile:    tokenFile,
		client:       &http.Client{Timeout: 15 * time.Second},
		tokenWait:    keyTokenWait,
		pollInterval: keyPollInterval,
		pending:      map[int64]keyPending{},
		flows:        map[int64]struct{}{},
	}
}

type personKey struct {
	Provider string `json:"provider"`
	Kind     string `json:"kind"`
	State    string `json:"state"`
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
	req.Header.Set("X-Xecm-Person", email)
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

// keyRefusalText maps a broker status to a user-facing sentence.
func keyRefusalText(status int) string {
	switch status {
	case http.StatusForbidden:
		return "Для вашей учётной записи подключение подписки не предусмотрено."
	case http.StatusNotFound:
		return "Вас нет в списке пользователей ассистента. Обратитесь к администратору."
	}
	return keyGenericFailed
}

func keyStateText(keys []personKey, provider string) string {
	for _, k := range keys {
		if k.Provider != provider {
			continue
		}
		switch k.State {
		case "ready":
			return "подключена подписка"
		case "pending":
			return "подключение не завершено"
		case "expired":
			return "срок действия истёк, подключите заново"
		}
		return "подключено"
	}
	return "не подключено"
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
	k.clearPending(uid)

	switch {
	case len(args) == 0:
		keys, st, err := k.list(ctx, email)
		if err != nil || st != http.StatusOK {
			h.keyFail(chatID, st, err)
			return
		}
		h.reply(chatID, fmt.Sprintf("Claude: %s. ChatGPT: %s.\n%s",
			keyStateText(keys, "anthropic"), keyStateText(keys, "openai"), keyHint))
	case strings.EqualFold(args[0], "claude") && len(args) == 1:
		k.setPending(uid, chatID)
		h.reply(chatID, "Выполните на своём компьютере команду claude setup-token и пришлите полученный токен следующим сообщением в течение 10 минут. "+
			"Я сразу удалю сообщение с токеном. Токен проходит через Telegram, поэтому используйте его только для этого подключения.")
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
		h.reply(chatID, "Отключено")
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
		h.reply(chatID, "Вход в ChatGPT уже начат, завершите его по ссылке из предыдущего сообщения.")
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
	mins := (dl.ExpiresIn + 59) / 60
	h.reply(chatID, fmt.Sprintf("Откройте %s и введите код %s. Код действует %d мин.", dl.VerificationURL, dl.UserCode, mins))

	go func() {
		defer func() {
			k.mu.Lock()
			delete(k.flows, uid)
			k.mu.Unlock()
		}()
		pctx, cancel := context.WithTimeout(context.Background(), time.Duration(dl.ExpiresIn)*time.Second)
		defer cancel()
		t := time.NewTicker(k.pollInterval)
		defer t.Stop()
		for {
			select {
			case <-pctx.Done():
				h.reply(chatID, "Вход не завершён, попробуйте ещё раз")
				return
			case <-t.C:
			}
			keys, _, err := k.list(pctx, email)
			if err != nil {
				continue
			}
			for _, key := range keys {
				if key.Provider == "openai" && key.State == "ready" {
					h.reply(chatID, "ChatGPT подключён")
					return
				}
			}
		}
	}()
}

func (k *keyBroker) setPending(uid, chatID int64) {
	k.mu.Lock()
	k.pending[uid] = keyPending{chatID: chatID, expires: time.Now().Add(k.tokenWait)}
	k.mu.Unlock()
}

func (k *keyBroker) clearPending(uid int64) {
	k.mu.Lock()
	delete(k.pending, uid)
	k.mu.Unlock()
}

// takePending reports whether the user awaits a Claude token in this chat
// and clears the wait.
func (k *keyBroker) takePending(uid, chatID int64) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	p, ok := k.pending[uid]
	if !ok {
		return false
	}
	delete(k.pending, uid)
	return p.chatID == chatID && time.Now().Before(p.expires)
}

// HandleKeyInput runs before command and agent routing. A "/" message cancels
// a pending token wait (and is not consumed). A non-command private message
// from a user who awaits a Claude token is consumed here: it is deleted at
// once, stored through the broker and never reaches agents or logs.
func (h *CommandHandler) HandleKeyInput(msg *TGMessage) bool {
	if h.keys == nil || msg == nil || msg.From == nil {
		return false
	}
	uid := msg.From.ID
	if strings.HasPrefix(msg.Text, "/") {
		h.keys.clearPending(uid)
		return false
	}
	if isGroupChat(msg.Chat.ID) || !h.keys.takePending(uid, msg.Chat.ID) {
		return false
	}
	chatID := msg.Chat.ID
	token := strings.TrimSpace(msg.Text)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := h.api.DeleteMessage(ctx, chatID, msg.MessageID); err != nil {
		h.log.Warn("failed to delete key message", "chat_id", chatID)
	}
	msg.Text = "" // never let the token travel further
	mapping, err := h.store.GetUserMapping(ctx, strconv.FormatInt(uid, 10))
	if err != nil || mapping == nil || mapping.ScionEmail == "" {
		h.reply(chatID, registerHint)
		return true
	}
	if token == "" {
		h.reply(chatID, "Токен не подошёл")
		return true
	}
	st, _, cerr := h.keys.call(ctx, http.MethodPut, "/v1/person-keys/anthropic", mapping.ScionEmail, token)
	switch {
	case cerr != nil:
		h.log.Warn("key broker request failed", "error", cerr)
		h.reply(chatID, keyGenericFailed)
	case st == http.StatusNoContent:
		h.reply(chatID, "Claude подключён")
	case st == http.StatusBadRequest:
		h.reply(chatID, "Токен не подошёл")
	default:
		h.reply(chatID, keyRefusalText(st))
	}
	return true
}
