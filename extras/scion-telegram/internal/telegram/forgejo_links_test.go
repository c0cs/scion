package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/eventbus"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testSHA = "0123456789abcdef0123456789abcdef01234567"

func TestParseForgejoLinks(t *testing.T) {
	base := "http://localhost:3030/alpha/repo/src/commit/" + testSHA + "/"
	t.Run("valid commit link", func(t *testing.T) {
		got := parseForgejoLinks("see " + base + "docs/a%20b.md.")
		require.Len(t, got, 1)
		assert.Equal(t, forgejoLink{Org: "alpha", Repo: "repo", SHA: testSHA, Path: "docs/a b.md"}, got[0])
	})
	t.Run("127.0.0.1 accepted", func(t *testing.T) {
		got := parseForgejoLinks("http://127.0.0.1:3030/alpha/repo/src/commit/" + testSHA + "/x.txt")
		require.Len(t, got, 1)
	})
	t.Run("branch link ignored", func(t *testing.T) {
		assert.Empty(t, parseForgejoLinks("http://localhost:3030/alpha/repo/src/branch/main/x.txt"))
	})
	t.Run("short sha ignored", func(t *testing.T) {
		assert.Empty(t, parseForgejoLinks("http://localhost:3030/alpha/repo/src/commit/abc123/x.txt"))
	})
	t.Run("other host, scheme or port ignored", func(t *testing.T) {
		assert.Empty(t, parseForgejoLinks("http://example.com/alpha/repo/src/commit/"+testSHA+"/x.txt"))
		assert.Len(t, parseForgejoLinks("http://hub.example.ts.net:3030/alpha/repo/src/commit/"+testSHA+"/x.txt"), 1)
		assert.Empty(t, parseForgejoLinks("https://localhost:3030/alpha/repo/src/commit/"+testSHA+"/x.txt"))
		assert.Empty(t, parseForgejoLinks("http://localhost:3031/alpha/repo/src/commit/"+testSHA+"/x.txt"))
		assert.Empty(t, parseForgejoLinks("http://localhost:3030@evil.com/alpha/repo/src/commit/"+testSHA+"/x.txt"))
	})
	t.Run("dot-dot, empty segment, backslash rejected", func(t *testing.T) {
		assert.Empty(t, parseForgejoLinks(base+"../x.txt"))
		assert.Empty(t, parseForgejoLinks(base+"a/%2e%2e/x.txt"))
		assert.Empty(t, parseForgejoLinks(base+"a//x.txt"))
		assert.Empty(t, parseForgejoLinks(base+"a%5Cx.txt"))
		assert.Empty(t, parseForgejoLinks(base+"a%2Fx.txt"))
	})
	t.Run("bad org or repo rejected", func(t *testing.T) {
		assert.Empty(t, parseForgejoLinks("http://localhost:3030/al%20pha/repo/src/commit/"+testSHA+"/x.txt"))
	})
	t.Run("dedupe", func(t *testing.T) {
		assert.Len(t, parseForgejoLinks(base+"x.txt "+base+"x.txt"), 1)
	})
	t.Run("max 10", func(t *testing.T) {
		var sb strings.Builder
		for i := 0; i < 15; i++ {
			sb.WriteString(base + "f" + string(rune('a'+i)) + ".txt\n")
		}
		assert.Len(t, parseForgejoLinks(sb.String()), forgejoMaxLinks)
	})
}

func TestLoadForgejoConfig_Off(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "tok")
	require.NoError(t, os.WriteFile(tokenFile, []byte("  secret\n"), 0o600))
	empty := filepath.Join(t.TempDir(), "empty")
	require.NoError(t, os.WriteFile(empty, []byte("\n"), 0o600))

	cases := []struct {
		name, url, file string
		on              bool
	}{
		{"both unset", "", "", false},
		{"no url", "", tokenFile, false},
		{"no file var", "http://127.0.0.1:3030", "", false},
		{"unreadable", "http://127.0.0.1:3030", filepath.Join(t.TempDir(), "missing"), false},
		{"empty token", "http://127.0.0.1:3030", empty, false},
		{"on", "http://127.0.0.1:3030/", tokenFile, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(envForgejoURL, c.url)
			t.Setenv(envForgejoTokenFile, c.file)
			cfg := loadForgejoConfig(slog.Default())
			if !c.on {
				assert.Nil(t, cfg)
				assert.Nil(t, NewV2(slog.Default()).forgejo)
				return
			}
			require.NotNil(t, cfg)
			assert.Equal(t, "secret", cfg.token)
			assert.Equal(t, "http://127.0.0.1:3030", cfg.base)
		})
	}
}

// fakeForgejo serves the raw-file API.
type fakeForgejo struct {
	srv   *httptest.Server
	mu    sync.Mutex
	reqs  []*http.Request
	files map[string][]byte // key: org/repo/path
	code  int               // forced status when non-zero
}

func newFakeForgejo(t *testing.T) *fakeForgejo {
	f := &fakeForgejo{files: map[string][]byte{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.reqs = append(f.reqs, r)
		f.mu.Unlock()
		rest := strings.TrimPrefix(r.URL.Path, "/api/v1/repos/")
		parts := strings.SplitN(rest, "/raw/", 2)
		if len(parts) != 2 || r.URL.Query().Get("ref") != testSHA {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if f.code != 0 {
			w.WriteHeader(f.code)
			return
		}
		data, ok := f.files[parts[0]+"/"+parts[1]]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write(data)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeForgejo) requests() []*http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*http.Request(nil), f.reqs...)
}

type sentDoc struct {
	chatID, threadID, filename string
	data                       []byte
}

// fakeTGDocs is a minimal Telegram API that records sendMessage and sendDocument.
type fakeTGDocs struct {
	srv  *httptest.Server
	mu   sync.Mutex
	docs []sentDoc
	text []sendMessageWithKeyboardRequest
}

func newFakeTGDocs(t *testing.T) *fakeTGDocs {
	f := &fakeTGDocs{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/bottest-token/getMe":
			json.NewEncoder(w).Encode(apiResponse{OK: true, Result: mustJSONRawV2(t, BotUser{ID: 100, IsBot: true, Username: "test_bot"})})
		case "/bottest-token/sendMessage":
			var req sendMessageWithKeyboardRequest
			json.NewDecoder(r.Body).Decode(&req)
			f.mu.Lock()
			f.text = append(f.text, req)
			f.mu.Unlock()
			json.NewEncoder(w).Encode(apiResponse{OK: true, Result: mustJSONRawV2(t, TGMessage{MessageID: 1, Chat: TGChat{ID: req.ChatID}})})
		case "/bottest-token/sendDocument":
			_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			mr := multipart.NewReader(r.Body, params["boundary"])
			var d sentDoc
			for {
				p, err := mr.NextPart()
				if err != nil {
					break
				}
				b, _ := io.ReadAll(p)
				switch p.FormName() {
				case "chat_id":
					d.chatID = string(b)
				case "message_thread_id":
					d.threadID = string(b)
				case "document":
					d.filename = p.FileName()
					d.data = b
				}
			}
			f.mu.Lock()
			f.docs = append(f.docs, d)
			f.mu.Unlock()
			json.NewEncoder(w).Encode(apiResponse{OK: true, Result: mustJSONRawV2(t, TGMessage{MessageID: 2})})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeTGDocs) snapshot() ([]sentDoc, []sendMessageWithKeyboardRequest) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sentDoc(nil), f.docs...), append([]sendMessageWithKeyboardRequest(nil), f.text...)
}

// newForgejoTestBroker wires a broker to the fake Telegram and Forgejo; project proj-1 has slug "alpha".
func newForgejoTestBroker(t *testing.T, fj *fakeForgejo) (*TelegramBrokerV2, *fakeTGDocs) {
	t.Helper()
	tokenFile := filepath.Join(t.TempDir(), "tok")
	require.NoError(t, os.WriteFile(tokenFile, []byte("ro-token\n"), 0o600))
	t.Setenv(envForgejoURL, fj.srv.URL)
	t.Setenv(envForgejoTokenFile, tokenFile)
	tg := newFakeTGDocs(t)
	b := NewV2(slog.Default())
	t.Cleanup(func() { b.Close() })
	require.NoError(t, b.Configure(map[string]string{
		"bot_token":    "test-token",
		"api_base_url": tg.srv.URL,
		"hub_url":      "http://hub.test",
		"broker_id":    "broker-test",
		"db_path":      filepath.Join(t.TempDir(), "test.db"),
	}))
	b.projectSlugMap = map[string]string{"proj-1": "alpha"}
	return b, tg
}

func publishAgentText(t *testing.T, b *TelegramBrokerV2, text string) {
	t.Helper()
	msg := messages.NewInstruction("agent:coder", "user:alice", text)
	msg.Metadata = map[string]string{"telegram_chat_id": "-300"}
	require.NoError(t, b.Publish(context.Background(), "scion.project.proj-1.agent.coder.messages", msg))
}

func commitLink(org, repo, p string) string {
	return "http://localhost:3030/" + org + "/" + repo + "/src/commit/" + testSHA + "/" + p
}

func TestForgejo_HappyPath(t *testing.T) {
	fj := newFakeForgejo(t)
	fj.files["Alpha/repo/docs/report one.md"] = []byte("# hello")
	b, tg := newForgejoTestBroker(t, fj)

	publishAgentText(t, b, "done: "+commitLink("Alpha", "repo", "docs/report%20one.md"))

	docs, texts := tg.snapshot()
	require.Len(t, texts, 1, "text message is still sent")
	require.Len(t, docs, 1)
	assert.Equal(t, "-300", docs[0].chatID)
	assert.Equal(t, "report one.md", docs[0].filename)
	assert.Equal(t, "# hello", string(docs[0].data))
	reqs := fj.requests()
	require.Len(t, reqs, 1)
	assert.Equal(t, "token ro-token", reqs[0].Header.Get("Authorization"))
	assert.Equal(t, "/api/v1/repos/Alpha/repo/raw/docs/report%20one.md", reqs[0].URL.EscapedPath())
}

func TestForgejo_NoLinksNoRequests(t *testing.T) {
	fj := newFakeForgejo(t)
	b, tg := newForgejoTestBroker(t, fj)
	publishAgentText(t, b, "plain text http://localhost:3030/alpha/repo/src/branch/main/x.txt")
	docs, texts := tg.snapshot()
	assert.Len(t, texts, 1)
	assert.Empty(t, docs)
	assert.Empty(t, fj.requests())
}

func TestForgejo_OrgMismatchSkipped(t *testing.T) {
	fj := newFakeForgejo(t)
	fj.files["beta/repo/x.txt"] = []byte("x")
	b, tg := newForgejoTestBroker(t, fj)
	publishAgentText(t, b, commitLink("beta", "repo", "x.txt"))
	docs, texts := tg.snapshot()
	assert.Empty(t, docs)
	assert.Empty(t, fj.requests(), "no download for a foreign project")
	require.Len(t, texts, 2)
	assert.Equal(t, "Файл не отправлен: x.txt (чужой проект)", texts[1].Text)
}

func TestForgejo_UnknownSlugSkipped(t *testing.T) {
	fj := newFakeForgejo(t)
	b, tg := newForgejoTestBroker(t, fj)
	b.projectSlugMap = nil
	publishAgentText(t, b, commitLink("alpha", "repo", "x.txt"))
	docs, _ := tg.snapshot()
	assert.Empty(t, docs)
	assert.Empty(t, fj.requests())
}

func TestForgejo_SizeCap(t *testing.T) {
	fj := newFakeForgejo(t)
	fj.files["alpha/repo/ok.bin"] = bytes.Repeat([]byte("a"), forgejoMaxBytes)
	fj.files["alpha/repo/big.bin"] = bytes.Repeat([]byte("a"), forgejoMaxBytes+1)
	b, tg := newForgejoTestBroker(t, fj)
	publishAgentText(t, b, commitLink("alpha", "repo", "big.bin")+" "+commitLink("alpha", "repo", "ok.bin"))
	docs, texts := tg.snapshot()
	require.Len(t, docs, 1)
	assert.Equal(t, "ok.bin", docs[0].filename)
	require.Len(t, texts, 2)
	assert.Equal(t, "Файл не отправлен: big.bin (слишком большой)", texts[1].Text)
}

func TestForgejo_NotFoundAndError(t *testing.T) {
	fj := newFakeForgejo(t)
	b, tg := newForgejoTestBroker(t, fj)
	publishAgentText(t, b, commitLink("alpha", "repo", "missing.txt"))
	fj.code = http.StatusInternalServerError
	publishAgentText(t, b, "again "+commitLink("alpha", "repo", "boom.txt"))
	docs, texts := tg.snapshot()
	assert.Empty(t, docs)
	require.Len(t, texts, 4)
	assert.Equal(t, "Файл не отправлен: missing.txt (не найден)", texts[1].Text)
	assert.Equal(t, "Файл не отправлен: boom.txt (ошибка загрузки)", texts[3].Text)
}

func TestForgejo_RedirectNotFollowed(t *testing.T) {
	target := newFakeForgejo(t)
	target.files["alpha/repo/x.txt"] = []byte("x")
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.srv.URL+r.URL.Path+"?ref="+testSHA, http.StatusFound)
	}))
	defer redir.Close()
	fj := &fakeForgejo{srv: redir, files: map[string][]byte{}}
	b, tg := newForgejoTestBroker(t, fj)
	publishAgentText(t, b, commitLink("alpha", "repo", "x.txt"))
	docs, _ := tg.snapshot()
	assert.Empty(t, docs)
	assert.Empty(t, target.requests())
}

func TestForgejo_FeatureOff(t *testing.T) {
	fj := newFakeForgejo(t)
	fj.files["alpha/repo/x.txt"] = []byte("x")
	t.Setenv(envForgejoURL, "")
	t.Setenv(envForgejoTokenFile, "")
	tg := newFakeTGDocs(t)
	b := NewV2(slog.Default())
	defer b.Close()
	require.NoError(t, b.Configure(map[string]string{
		"bot_token": "test-token", "api_base_url": tg.srv.URL, "hub_url": "http://hub.test",
		"broker_id": "broker-test", "db_path": filepath.Join(t.TempDir(), "test.db"),
	}))
	b.projectSlugMap = map[string]string{"proj-1": "alpha"}
	publishAgentText(t, b, commitLink("alpha", "repo", "x.txt"))
	docs, texts := tg.snapshot()
	assert.Empty(t, docs)
	assert.Len(t, texts, 1)
	assert.Empty(t, fj.requests())
}

func TestForgejo_UserMessageNotScanned(t *testing.T) {
	fj := newFakeForgejo(t)
	fj.files["alpha/repo/x.txt"] = []byte("x")
	b, tg := newForgejoTestBroker(t, fj)
	msg := messages.NewInstruction("user:alice", "agent:coder", commitLink("alpha", "repo", "x.txt"))
	msg.Metadata = map[string]string{"telegram_chat_id": "-300"}
	require.NoError(t, b.Publish(context.Background(), "scion.project.proj-1.agent.coder.messages", msg))
	docs, _ := tg.snapshot()
	assert.Empty(t, docs)
	assert.Empty(t, fj.requests())
}

func TestForgejo_ThreadOptionPassed(t *testing.T) {
	fj := newFakeForgejo(t)
	b, tg := newForgejoTestBroker(t, fj)
	b.sendForgejoDocs(context.Background(), b.api, []int64{-300}, []forgejoDoc{{Filename: "a.txt", Data: []byte("a")}}, []SendOption{{MessageThreadID: 77}})
	docs, _ := tg.snapshot()
	require.Len(t, docs, 1)
	assert.Equal(t, "77", docs[0].threadID)
	assert.Equal(t, "-300", docs[0].chatID)
}

func TestForgejo_DMMirrorSendsFile(t *testing.T) {
	fj := newFakeForgejo(t)
	fj.files["alpha/repo/a.csv"] = []byte("1;2")
	b, tg := newForgejoTestBroker(t, fj)
	hub := newFakeHubClient()
	b.hubClient, b.gen.hubClient = hub, hub
	principal := linkTestUser(t, b.store, 456, "alice@example.com")
	hub.userProjects = map[string][]ProjectOption{principal: {{ID: "proj-1", Slug: "alpha"}}}
	mirror := func(user, sender, recipient, text string) {
		require.NoError(t, b.Publish(context.Background(), eventbus.TopicUserMirror("proj-1", user), &messages.StructuredMessage{
			Sender: sender, Recipient: recipient, Msg: text, Type: messages.TypeInstruction, Timestamp: time.Now().Format(time.RFC3339Nano)}))
	}
	link := commitLink("alpha", "repo", "a.csv")

	mirror("scion-456", "agent:coder", "user:Alice", "done: "+link)
	docs, texts := tg.snapshot()
	require.Len(t, texts, 1, "the text is still sent")
	require.Len(t, docs, 1)
	assert.Equal(t, "456", docs[0].chatID, "only the private chat of the topic user")
	assert.Equal(t, "a.csv", docs[0].filename)
	assert.Equal(t, "1;2", string(docs[0].data))

	// The user's own message and an unlinked user fetch nothing; a file of another project is refused.
	mirror("scion-456", "user:Alice", "agent:coder", "see "+link)
	mirror("someone-else", "agent:coder", "user:Bob", "done: "+link)
	mirror("scion-456", "agent:coder", "user:Alice", "other: "+commitLink("beta", "repo", "a.csv"))
	docs, _ = tg.snapshot()
	assert.Len(t, docs, 1)
	assert.Len(t, fj.requests(), 1)
}
