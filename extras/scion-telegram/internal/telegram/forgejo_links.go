package telegram

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"time"
)

// Local feature: an agent -> user message that carries Forgejo commit-file links
// (http://localhost:3030/<org>/<repo>/src/commit/<sha>/<path>) also gets the files
// sent to the same chat as Telegram documents. The files are downloaded through the
// Forgejo API with a read-only token; nothing is read from the host disk.

const (
	envForgejoURL       = "XECM_TG_FORGEJO_URL"
	envForgejoTokenFile = "XECM_TG_FORGEJO_TOKEN_FILE"

	forgejoMaxLinks    = 10
	forgejoMaxBytes    = 20 << 20
	forgejoHTTPTimeout = 20 * time.Second

	forgejoReasonForeign  = "чужой проект"
	forgejoReasonTooBig   = "слишком большой"
	forgejoReasonNotFound = "не найден"
	forgejoReasonError    = "ошибка загрузки"
)

var (
	forgejoLinkRe = regexp.MustCompile(`https?://[A-Za-z0-9.-]+:3030/[^\s<>"'()\[\]]+`)
	forgejoSlugRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	forgejoSHARe  = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// forgejoLink is one parsed commit-file link.
type forgejoLink struct {
	Org, Repo, SHA, Path string
}

// forgejoConfig is the feature configuration; a nil *forgejoConfig means off.
type forgejoConfig struct {
	base   string
	token  string
	client *http.Client
}

// loadForgejoConfig reads the feature configuration from the environment. It
// returns nil (feature off) when either variable is unset or the token file is
// unreadable or empty. The outcome is logged once.
func loadForgejoConfig(log *slog.Logger) *forgejoConfig {
	base := strings.TrimRight(strings.TrimSpace(os.Getenv(envForgejoURL)), "/")
	tokenFile := strings.TrimSpace(os.Getenv(envForgejoTokenFile))
	if base == "" || tokenFile == "" {
		log.Info("Forgejo file links disabled: " + envForgejoURL + " or " + envForgejoTokenFile + " not set")
		return nil
	}
	raw, err := os.ReadFile(tokenFile)
	token := strings.TrimSpace(string(raw))
	if err != nil || token == "" {
		log.Warn("Forgejo file links disabled: token file unreadable or empty")
		return nil
	}
	log.Info("Forgejo file links enabled", "base", base)
	return &forgejoConfig{
		base:  base,
		token: token,
		client: &http.Client{
			Timeout:       forgejoHTTPTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// parseForgejoLinks extracts distinct valid commit-file links from text, at
// most forgejoMaxLinks. Only scheme http, port 3030 and /src/commit/<40-hex>/
// links are accepted. The host only marks a link (people open Forgejo under
// different names): the file is always fetched from the configured base.
func parseForgejoLinks(text string) []forgejoLink {
	var out []forgejoLink
	seen := map[forgejoLink]bool{}
	for _, raw := range forgejoLinkRe.FindAllString(text, -1) {
		raw = strings.TrimRight(raw, ".,;:!?")
		l, ok := parseForgejoLink(raw)
		if !ok || seen[l] {
			continue
		}
		seen[l] = true
		out = append(out, l)
		if len(out) == forgejoMaxLinks {
			break
		}
	}
	return out
}

func parseForgejoLink(raw string) (forgejoLink, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Port() != "3030" {
		return forgejoLink{}, false
	}
	// Segments are decoded one by one: org, repo, "src", "commit", sha, path...
	segs := strings.Split(strings.TrimPrefix(u.EscapedPath(), "/"), "/")
	if len(segs) < 6 || segs[2] != "src" || segs[3] != "commit" {
		return forgejoLink{}, false
	}
	org, repo, sha := segs[0], segs[1], segs[4]
	if !forgejoSlugRe.MatchString(org) || !forgejoSlugRe.MatchString(repo) || !forgejoSHARe.MatchString(sha) {
		return forgejoLink{}, false
	}
	parts := make([]string, 0, len(segs)-5)
	for _, s := range segs[5:] {
		d, err := url.PathUnescape(s)
		if err != nil || d == "" || d == "." || d == ".." || strings.ContainsAny(d, `\/`) || strings.Contains(d, "..") {
			return forgejoLink{}, false
		}
		parts = append(parts, d)
	}
	return forgejoLink{Org: org, Repo: repo, SHA: sha, Path: strings.Join(parts, "/")}, true
}

var (
	errForgejoNotFound = errors.New("not found")
	errForgejoTooBig   = errors.New("too big")
)

// fetch downloads the file of l through the Forgejo API.
func (c *forgejoConfig) fetch(ctx context.Context, l forgejoLink) ([]byte, error) {
	esc := make([]string, 0, 8)
	for _, s := range strings.Split(l.Path, "/") {
		esc = append(esc, url.PathEscape(s))
	}
	u := fmt.Sprintf("%s/api/v1/repos/%s/%s/raw/%s?ref=%s", c.base, l.Org, l.Repo, strings.Join(esc, "/"), l.SHA)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "token "+c.token)
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, errors.New("request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%w: status %d", errForgejoNotFound, resp.StatusCode)
		}
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, forgejoMaxBytes+1))
	if err != nil {
		return nil, errors.New("read failed")
	}
	if len(data) > forgejoMaxBytes {
		return nil, errForgejoTooBig
	}
	return data, nil
}

// forgejoDoc is a downloaded file or a skip notice.
type forgejoDoc struct {
	Filename string
	Data     []byte
	Notice   string // non-empty: send this text line instead of a document
}

// collectForgejoDocs downloads the files linked in text that belong to the
// project projectSlug. Skipped links produce a notice line.
func (b *TelegramBrokerV2) collectForgejoDocs(ctx context.Context, cfg *forgejoConfig, text, projectID, projectSlug string) []forgejoDoc {
	if cfg == nil {
		return nil
	}
	var docs []forgejoDoc
	for _, l := range parseForgejoLinks(text) {
		notice := func(reason string) {
			docs = append(docs, forgejoDoc{Notice: "Файл не отправлен: " + l.Path + " (" + reason + ")"})
		}
		if projectSlug == "" || !strings.EqualFold(l.Org, projectSlug) {
			b.log.Warn("Forgejo link skipped: org does not match the agent's project", "project", projectSlug, "project_id", projectID, "org", l.Org)
			notice(forgejoReasonForeign)
			continue
		}
		data, err := cfg.fetch(ctx, l)
		switch {
		case err == nil:
			docs = append(docs, forgejoDoc{Filename: path.Base(l.Path), Data: data})
		case errors.Is(err, errForgejoTooBig):
			b.log.Warn("Forgejo file skipped: over size cap", "project", projectSlug, "repo", l.Repo, "path", l.Path)
			notice(forgejoReasonTooBig)
		case errors.Is(err, errForgejoNotFound):
			b.log.Warn("Forgejo file skipped: "+err.Error(), "project", projectSlug, "repo", l.Repo, "path", l.Path)
			notice(forgejoReasonNotFound)
		default:
			b.log.Warn("Forgejo file skipped: "+err.Error(), "project", projectSlug, "repo", l.Repo, "path", l.Path)
			notice(forgejoReasonError)
		}
	}
	return docs
}

// sendForgejoDocs sends the documents (and skip notices) to each chat.
func (b *TelegramBrokerV2) sendForgejoDocs(ctx context.Context, api *TelegramAPIClient, chatIDs []int64, docs []forgejoDoc, opts []SendOption) {
	for _, chatID := range chatIDs {
		for _, d := range docs {
			var err error
			if d.Notice != "" {
				_, err = api.SendMessage(ctx, chatID, d.Notice, "", opts...)
			} else {
				_, err = api.SendDocument(ctx, chatID, d.Filename, bytes.NewReader(d.Data), "", "", opts...)
			}
			if err != nil {
				b.log.Warn("Failed to send Forgejo file to Telegram", "chat_id", chatID, "error", err)
			}
		}
	}
}
