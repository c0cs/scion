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
	"os"
	"strings"
)

// groupTemplatesEnv names the optional environment variable that fixes, per
// project, the Hub template of the agents a Telegram group may talk to:
// "project=template,project2=template2". The key is the project slug (or ID).
// For a group linked to a listed project, /new creates the agent with that
// template (a template= argument is ignored) and a group message is delivered
// only to an agent created from it, so a group never reaches somebody's
// personal agent and its memory. Projects not listed, and direct messages,
// are not affected.
const groupTemplatesEnv = "SCION_TELEGRAM_GROUP_TEMPLATES"

// groupTemplateHint is the reply to a group message addressed to an agent of
// another template.
const groupTemplateHint = "В группе работает только групповой агент, создайте его: /new <имя>"

// groupTemplateUnknownText is the reply when the template of the addressed
// agent cannot be determined (nothing is delivered then).
const groupTemplateUnknownText = "Не удалось проверить агента, попробуйте позже."

// groupTemplateFor parses a groupTemplatesEnv value and returns the group
// template of the project (matched by slug or ID, case-insensitively), or ""
// when the project has none.
func groupTemplateFor(spec string, projectKeys ...string) string {
	for _, item := range strings.Split(spec, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(item), "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			continue
		}
		for _, pk := range projectKeys {
			if pk != "" && strings.EqualFold(k, pk) {
				if t := strings.TrimSpace(v); t != "" {
					return t
				}
			}
		}
	}
	return ""
}

// filterGroupTargets keeps, among the agents a group message resolved to,
// only those created from the group template of the project. It returns the
// allowed slugs, how many were refused for another template and whether the
// template of some agent could not be determined (such an agent is refused:
// fail closed). Without a group template for the project the targets pass
// unchanged.
func (b *TelegramBrokerV2) filterGroupTargets(ctx context.Context, hub HubClient, projectID, projectSlug, principal string, targets []string) (allowed []string, refused int, unknown bool) {
	want := groupTemplateFor(os.Getenv(groupTemplatesEnv), projectSlug, projectID)
	if want == "" {
		return targets, 0, false
	}
	for _, slug := range targets {
		tpl, known := b.agentTemplateAs(ctx, hub, projectID, principal, slug)
		switch {
		case !known:
			unknown = true
		case tpl != want:
			refused++
		default:
			allowed = append(allowed, slug)
		}
	}
	return allowed, refused, unknown
}
