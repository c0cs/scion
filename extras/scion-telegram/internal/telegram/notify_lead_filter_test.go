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
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestV2_Publish_LeadMainNotificationSplit(t *testing.T) {
	const leadSpec = "oscript=ecm-lead-codex-hub:oscript-lead"
	cases := []struct {
		name     string
		mode     string
		template string
		lookup   error
		want     int // messages delivered per notification
	}{
		{"main/lead template", modeMain, "ecm-lead-codex-hub", nil, 0},
		{"main/other template", modeMain, "worker", nil, 1},
		{"main/lookup error", modeMain, "", errors.New("hub down"), 1},
		{"lead/lead template", modeLead, "ecm-lead-codex-hub", nil, 1},
		{"lead/other template", modeLead, "worker", nil, 0},
		{"lead/lookup error", modeLead, "", errors.New("hub down"), 0},
		{"generic/lead template", "", "ecm-lead-codex-hub", nil, 1},
		{"generic/other template", "", "worker", nil, 1},
		{"generic/lookup error", "", "", errors.New("hub down"), 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, tgSrv, hub, principal := newDMScopeBroker(t)
			b.mode, b.leadTemplates = tc.mode, leadSpec
			b.projectSlugMap = map[string]string{"proj-1": "oscript"}
			hub.userProjects = map[string][]ProjectOption{principal: {{ID: "proj-1", Slug: "oscript"}}}
			hub.agents["proj-1"] = []AgentInfo{{Slug: "coder", Template: tc.template}}
			hub.listAgentsErr = tc.lookup
			ctx := context.Background()
			to := "user:alice@example.com"
			topic := "scion.project.proj-1.agent.coder.messages"

			require.NoError(t, b.Publish(ctx, topic, stateChangeFor(to)))
			assert.Len(t, tgSrv.getSentMessages(), tc.want, "state change")
			require.NoError(t, b.Publish(ctx, topic, inputNeededFor(to)))
			assert.Len(t, tgSrv.getSentMessages(), 2*tc.want, "input needed")
			if tc.mode != "" {
				assert.Len(t, hub.agentCalls(), 1, "the project's templates are cached")
			}
		})
	}
}

func TestV2_Publish_LeadMainNotificationSplit_NoLeadTemplate(t *testing.T) {
	cases := map[string]int{modeLead: 0, modeMain: 1, "": 1}
	for mode, want := range cases {
		t.Run("mode="+mode, func(t *testing.T) {
			b, tgSrv, hub, principal := newDMScopeBroker(t)
			b.mode, b.leadTemplates = mode, "oscript=ecm-lead-codex-hub:oscript-lead"
			b.projectSlugMap = map[string]string{"proj-2": "assistant"}
			hub.userProjects = map[string][]ProjectOption{principal: {{ID: "proj-2", Slug: "assistant"}}}
			hub.agents["proj-2"] = []AgentInfo{{Slug: "pomoshnik", Template: "assistant-tpl"}}
			ctx := context.Background()
			to := "user:alice@example.com"
			topic := "scion.project.proj-2.agent.pomoshnik.messages"
			require.NoError(t, b.Publish(ctx, topic, stateChangeFor(to)))
			require.NoError(t, b.Publish(ctx, topic, inputNeededFor(to)))
			assert.Len(t, tgSrv.getSentMessages(), 2*want)
		})
	}
}
