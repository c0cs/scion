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
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type doorCall struct{ method, path, auth, person, body string }

type fakeDoor struct {
	srv *httptest.Server
	mu  sync.Mutex

	calls      []doorCall
	keys       string // JSON for GET /v1/person-keys
	putStatus  int
	statusFor  int // forced status for all calls when non-zero
	device     string
	deviceDone bool // GET now reports openai ready
}

func newFakeDoor(t *testing.T) *fakeDoor {
	d := &fakeDoor{keys: `[{"provider":"anthropic","kind":"setup_token","state":"ready"}]`, putStatus: 204,
		device: `{"verification_url":"https://auth.example/device","user_code":"ABCD-1234","expires_in":600}`}
	d.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		d.mu.Lock()
		d.calls = append(d.calls, doorCall{r.Method, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("X-Xecm-Person"), string(b)})
		forced, put, keys, done := d.statusFor, d.putStatus, d.keys, d.deviceDone
		d.mu.Unlock()
		if forced != 0 {
			w.WriteHeader(forced)
			return
		}
		switch {
		case r.Method == "GET":
			if done {
				keys = `[{"provider":"openai","kind":"device","state":"ready"}]`
			}
			w.Write([]byte(keys))
		case r.Method == "PUT":
			w.WriteHeader(put)
		case r.Method == "POST":
			w.Write([]byte(d.device))
		case r.Method == "DELETE":
			w.WriteHeader(204)
		}
	}))
	t.Cleanup(d.srv.Close)
	return d
}

func (d *fakeDoor) callList() []doorCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]doorCall(nil), d.calls...)
}

func keyTestHandler(t *testing.T, door *fakeDoor) (*CommandHandler, *fakeTGServerV2) {
	h, tg, _, store := newTestCommandHandler(t)
	linkTestUser(t, store, 42, "ann@example.com")
	if door != nil {
		f := filepath.Join(t.TempDir(), "tok")
		require.NoError(t, os.WriteFile(f, []byte("broker-secret\n"), 0o600))
		h.keys = newKeyBroker(door.srv.URL, f)
		h.keys.pollInterval = 20 * time.Millisecond
	}
	return h, tg
}

func dm(text string) *TGMessage {
	return &TGMessage{MessageID: 7, Text: text, Chat: TGChat{ID: 42, Type: "private"}, From: &TGUser{ID: 42}}
}

func lastText(t *testing.T, tg *fakeTGServerV2) string {
	s := sentTexts(tg)
	require.NotEmpty(t, s)
	return s[len(s)-1]
}

func TestKey_Status(t *testing.T) {
	door := newFakeDoor(t)
	h, tg := keyTestHandler(t, door)
	require.True(t, h.HandleCommand(dm("/key")))
	txt := lastText(t, tg)
	assert.Contains(t, txt, "Claude: подключена подписка. ChatGPT: не подключено.")
	assert.Contains(t, txt, "/key chatgpt")
	c := door.callList()[0]
	assert.Equal(t, "GET", c.method)
	assert.Equal(t, "/v1/person-keys", c.path)
	assert.Equal(t, "Bearer broker-secret", c.auth)
	assert.Equal(t, "ann@example.com", c.person)
}

func TestKey_FeatureOff(t *testing.T) {
	h, tg := keyTestHandler(t, nil)
	require.True(t, h.HandleCommand(dm("/key")))
	assert.Contains(t, lastText(t, tg), "недоступно")
}

func TestKey_Group(t *testing.T) {
	door := newFakeDoor(t)
	h, tg := keyTestHandler(t, door)
	m := dm("/key claude")
	m.Chat = TGChat{ID: -100, Type: "group"}
	require.True(t, h.HandleCommand(m))
	assert.Equal(t, "Подключение подписки — только в личном чате с ботом", lastText(t, tg))
	assert.Empty(t, door.callList())
	assert.False(t, h.keys.takePending(42, -100))
}

func TestKey_Unregistered(t *testing.T) {
	door := newFakeDoor(t)
	h, tg := keyTestHandler(t, door)
	m := dm("/key")
	m.From = &TGUser{ID: 99}
	m.Chat.ID = 99
	require.True(t, h.HandleCommand(m))
	assert.Equal(t, registerHint, lastText(t, tg))
	assert.Empty(t, door.callList())
}

func TestKey_Claude_TokenConsumed(t *testing.T) {
	door := newFakeDoor(t)
	h, tg := keyTestHandler(t, door)
	require.True(t, h.HandleCommand(dm("/key claude")))
	assert.Contains(t, lastText(t, tg), "claude setup-token")

	tokMsg := dm("sk-ant-oat01-SECRET")
	require.True(t, h.HandleKeyInput(tokMsg), "token message must be consumed")
	assert.Equal(t, "", tokMsg.Text)
	assert.Equal(t, "Claude подключён", lastText(t, tg))
	tg.mu.Lock()
	assert.Equal(t, []deleteMessageRequest{{ChatID: 42, MessageID: 7}}, tg.deletedMessages)
	tg.mu.Unlock()
	c := door.callList()[0]
	assert.Equal(t, "PUT", c.method)
	assert.Equal(t, "/v1/person-keys/anthropic", c.path)
	assert.Equal(t, "sk-ant-oat01-SECRET", c.body)
	for _, s := range sentTexts(tg) {
		assert.NotContains(t, s, "SECRET")
	}
	// The wait is single-use.
	assert.False(t, h.HandleKeyInput(dm("hello")))
}

func TestKey_Claude_BadToken(t *testing.T) {
	door := newFakeDoor(t)
	door.putStatus = 400
	h, tg := keyTestHandler(t, door)
	h.HandleCommand(dm("/key claude"))
	require.True(t, h.HandleKeyInput(dm("junk")))
	assert.Equal(t, "Токен не подошёл", lastText(t, tg))
}

func TestKey_Claude_SlashCancels(t *testing.T) {
	door := newFakeDoor(t)
	h, tg := keyTestHandler(t, door)
	h.HandleCommand(dm("/key claude"))
	assert.False(t, h.HandleKeyInput(dm("/help")))
	assert.False(t, h.HandleKeyInput(dm("sk-ant-oat01-x")), "after cancel the text is ordinary")
	assert.Empty(t, door.callList())
	tg.mu.Lock()
	assert.Empty(t, tg.deletedMessages)
	tg.mu.Unlock()
}

func TestKey_Claude_Expires(t *testing.T) {
	door := newFakeDoor(t)
	h, _ := keyTestHandler(t, door)
	h.keys.tokenWait = -time.Second
	h.HandleCommand(dm("/key claude"))
	assert.False(t, h.HandleKeyInput(dm("sk-ant-oat01-x")))
	assert.Empty(t, door.callList())
}

func TestKey_Claude_OtherUserNotConsumed(t *testing.T) {
	door := newFakeDoor(t)
	h, _ := keyTestHandler(t, door)
	h.HandleCommand(dm("/key claude"))
	other := dm("hi")
	other.From = &TGUser{ID: 43}
	assert.False(t, h.HandleKeyInput(other))
}

func TestKey_Off(t *testing.T) {
	door := newFakeDoor(t)
	h, tg := keyTestHandler(t, door)
	h.HandleCommand(dm("/key off claude"))
	assert.Equal(t, "Отключено", lastText(t, tg))
	h.HandleCommand(dm("/key off chatgpt"))
	calls := door.callList()
	require.Len(t, calls, 2)
	assert.Equal(t, doorCall{"DELETE", "/v1/person-keys/anthropic", "Bearer broker-secret", "ann@example.com", ""}, calls[0])
	assert.Equal(t, "/v1/person-keys/openai", calls[1].path)
}

func TestKey_ChatGPT_Success(t *testing.T) {
	door := newFakeDoor(t)
	h, tg := keyTestHandler(t, door)
	require.True(t, h.HandleCommand(dm("/key chatgpt")))
	assert.Equal(t, "Откройте https://auth.example/device и введите код ABCD-1234. Код действует 10 мин.", sentTexts(tg)[0])
	door.mu.Lock()
	door.deviceDone = true
	door.mu.Unlock()
	require.Eventually(t, func() bool { return lastTextOrEmpty(tg) == "ChatGPT подключён" }, 3*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool {
		h.keys.mu.Lock()
		defer h.keys.mu.Unlock()
		return len(h.keys.flows) == 0
	}, time.Second, 10*time.Millisecond)
}

func lastTextOrEmpty(tg *fakeTGServerV2) string {
	s := sentTexts(tg)
	if len(s) == 0 {
		return ""
	}
	return s[len(s)-1]
}

func TestKey_ChatGPT_Timeout_AndOneFlow(t *testing.T) {
	door := newFakeDoor(t)
	door.device = `{"verification_url":"https://auth.example/device","user_code":"X","expires_in":1}`
	h, tg := keyTestHandler(t, door)
	h.HandleCommand(dm("/key chatgpt"))
	h.HandleCommand(dm("/key chatgpt")) // second while running
	assert.Contains(t, strings.Join(sentTexts(tg), "|"), "уже начат")
	posts := 0
	for _, c := range door.callList() {
		if c.method == "POST" {
			posts++
		}
	}
	assert.Equal(t, 1, posts)
	require.Eventually(t, func() bool { return lastTextOrEmpty(tg) == "Вход не завершён, попробуйте ещё раз" }, 4*time.Second, 50*time.Millisecond)
}

func TestKey_BrokerRefusals(t *testing.T) {
	for st, want := range map[int]string{403: "не предусмотрено", 404: "нет в списке"} {
		door := newFakeDoor(t)
		door.statusFor = st
		h, tg := keyTestHandler(t, door)
		h.HandleCommand(dm("/key"))
		assert.Contains(t, lastText(t, tg), want)
	}
}
