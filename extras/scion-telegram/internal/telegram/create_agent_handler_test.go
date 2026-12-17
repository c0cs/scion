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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// creatingHub is a fakeHubClient that records agent creations.
type creatingHub struct {
	*fakeHubClient
	created chan creation
}

type creation struct {
	projectID, onBehalfOf string
	req                   CreateAgentRequest
}

func (c *creatingHub) CreateAgent(_ context.Context, projectID string, req CreateAgentRequest, onBehalfOf string) (*CreatedAgent, error) {
	c.created <- creation{projectID, onBehalfOf, req}
	return &CreatedAgent{ID: "a-1", Slug: req.Name, Name: req.Name}, nil
}

func newCreatingHandler(t *testing.T) (*CommandHandler, *fakeTGServerV2, *creatingHub, string) {
	t.Helper()
	h, tgSrv, hub, store := newTestCommandHandler(t)
	principal := linkTestUser(t, store, 456, "alice@example.com")
	hub.userProjects = map[string][]ProjectOption{principal: {{ID: "proj-1", Slug: "alpha"}}}
	ch := &creatingHub{fakeHubClient: hub, created: make(chan creation, 1)}
	h.hubClient = ch
	return h, tgSrv, ch, principal
}

func waitCreation(t *testing.T, ch *creatingHub) creation {
	t.Helper()
	select {
	case c := <-ch.created:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("agent was not created")
		return creation{}
	}
}

func TestNew_DM_CreatesAgentAsLinkedUser(t *testing.T) {
	t.Setenv(newAgentDefaultsEnv, "alpha=dev-template:gpu")
	h, _, hub, principal := newCreatingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/new alpha Fix-Bug fix the login page", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})

	c := waitCreation(t, hub)
	assert.Equal(t, "proj-1", c.projectID)
	assert.Equal(t, principal, c.onBehalfOf)
	assert.Equal(t, CreateAgentRequest{Name: "fix-bug", Template: "dev-template", Profile: "gpu", Task: "fix the login page", Notify: true}, c.req)
}

func TestNew_ExplicitTemplateWinsOverDefault(t *testing.T) {
	t.Setenv(newAgentDefaultsEnv, "alpha=dev-template:gpu")
	h, _, hub, _ := newCreatingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/new alpha bug template=other do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})

	c := waitCreation(t, hub)
	assert.Equal(t, "other", c.req.Template)
	assert.Equal(t, "gpu", c.req.Profile)
}

func TestNew_UnknownProjectIsReported(t *testing.T) {
	h, tgSrv, hub, _ := newCreatingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/new nope bug do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})

	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Contains(t, sent[0].Text, `No project "nope"`)
	assert.Empty(t, hub.created)
}

func TestNew_ExistingAgentNameIsRefused(t *testing.T) {
	h, tgSrv, hub, _ := newCreatingHandler(t)
	hub.agents["proj-1"] = []AgentInfo{{ID: "a-0", Slug: "bug"}}

	h.HandleCommand(&TGMessage{Text: "/new alpha bug do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})

	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Contains(t, sent[0].Text, "already exists")
	assert.Empty(t, hub.created)
}

func TestNew_UnlinkedSenderGetsRegisterHint(t *testing.T) {
	h, tgSrv, hub, _ := newCreatingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/new alpha bug do it", Chat: TGChat{ID: 999, Type: "private"}, From: &TGUser{ID: 999}})

	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Equal(t, registerHint, sent[0].Text)
	assert.Empty(t, hub.created)
}

func TestProjects_ListsLinkedUsersProjects(t *testing.T) {
	h, tgSrv, _, _ := newCreatingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/projects", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})

	sent := tgSrv.getSentMessages()
	require.Len(t, sent, 1)
	assert.Contains(t, sent[0].Text, "alpha")
}

// local: after start_outcome_unknown the plugin follows the start itself.
func TestWaitAgentRunning(t *testing.T) {
	ctx := context.Background()
	hub := newFakeHubClient()
	hub.agents["p1"] = []AgentInfo{{ID: "a1", Slug: "lock", Phase: "running"}}
	a, ok := waitAgentRunning(ctx, hub, "p1", "user:x", "lock", time.Millisecond)
	require.True(t, ok)
	assert.Equal(t, "a1", a.ID)

	hub.agents["p1"] = []AgentInfo{{ID: "a1", Slug: "lock", Phase: "error"}}
	_, ok = waitAgentRunning(ctx, hub, "p1", "user:x", "lock", time.Millisecond)
	assert.False(t, ok, "agent in error must not count as running")

	hub.agents["p1"] = []AgentInfo{{ID: "a1", Slug: "lock", Phase: "starting"}}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	_, ok = waitAgentRunning(cctx, hub, "p1", "user:x", "lock", 5*time.Millisecond)
	assert.False(t, ok, "still starting at the deadline must give false")
	assert.GreaterOrEqual(t, len(hub.agentCalls()), 3)
}

func TestNew_TemplateRoleFromEnv(t *testing.T) {
	t.Setenv(newAgentDefaultsEnv, "alpha=lead:gpu")
	t.Setenv(templateRolesEnv, "lead=full")
	h, _, hub, _ := newCreatingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/new alpha bug do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	c := waitCreation(t, hub)
	assert.Equal(t, "lead", c.req.Template)
	assert.Equal(t, "full", c.req.AgentRole)

	h.HandleCommand(&TGMessage{Text: "/new alpha bug2 template=other do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	c = waitCreation(t, hub)
	assert.Equal(t, "other", c.req.Template)
	assert.Equal(t, "", c.req.AgentRole)

	b, err := json.Marshal(c.req)
	require.NoError(t, err)
	assert.NotContains(t, string(b), "agentRole")
}

func TestNew_TemplateProfileFromEnv(t *testing.T) {
	t.Setenv(newAgentDefaultsEnv, "alpha=lead:gpu")
	t.Setenv(templateProfilesEnv, "lead=oscript-lead")
	h, _, hub, _ := newCreatingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/new alpha bug do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	c := waitCreation(t, hub)
	assert.Equal(t, "lead", c.req.Template)
	assert.Equal(t, "oscript-lead", c.req.Profile)

	h.HandleCommand(&TGMessage{Text: "/new alpha bug2 template=other do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	c = waitCreation(t, hub)
	assert.Equal(t, "other", c.req.Template)
	assert.Equal(t, "gpu", c.req.Profile)
}

func TestNew_MainModeRefusesLeadAndDropsFull(t *testing.T) {
	t.Setenv(modeEnv, modeMain)
	t.Setenv(leadTemplatesEnv, "alpha=lead:oscript-lead")
	t.Setenv(newAgentDefaultsEnv, "alpha=worker:gpu,beta=lead:gpu")
	t.Setenv(templateRolesEnv, "lead=full,worker=full")
	h, _, hub, _ := newCreatingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/new alpha bug template=lead do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	time.Sleep(50 * time.Millisecond)
	assert.Len(t, hub.created, 0, "lead template must be refused")

	// default template resolving to a lead template is refused too
	h.HandleCommand(&TGMessage{Text: "/new beta bug do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	time.Sleep(50 * time.Millisecond)
	assert.Len(t, hub.created, 0)

	h.HandleCommand(&TGMessage{Text: "/new alpha bug2 do it", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	c := waitCreation(t, hub)
	assert.Equal(t, "worker", c.req.Template)
	assert.Equal(t, "", c.req.AgentRole, "main bot never requests role full")
}

func TestNew_LeadModeStartsLeadOnly(t *testing.T) {
	t.Setenv(modeEnv, modeLead)
	t.Setenv(leadTemplatesEnv, "alpha=lead:oscript-lead")
	t.Setenv(newAgentDefaultsEnv, "alpha=worker:gpu")
	h, _, hub, _ := newCreatingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/new alpha template=worker what is up", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	c := waitCreation(t, hub)
	assert.Equal(t, "lead", c.req.Template)
	assert.Equal(t, "oscript-lead", c.req.Profile)
	assert.Equal(t, "full", c.req.AgentRole)
	assert.Contains(t, c.req.Task, "what is up")
	assert.True(t, strings.HasPrefix(c.req.Name, "lead-"))
}

func TestNew_LeadModeProjectWithoutTeam(t *testing.T) {
	t.Setenv(modeEnv, modeLead)
	t.Setenv(leadTemplatesEnv, "beta=lead:p")
	h, _, hub, _ := newCreatingHandler(t)

	h.HandleCommand(&TGMessage{Text: "/new alpha question", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	time.Sleep(50 * time.Millisecond)
	assert.Len(t, hub.created, 0)
}

func TestNew_LeadModeFromHandlerConfig(t *testing.T) {
	h, _, hub, _ := newCreatingHandler(t)
	h.mode, h.leadTemplates = modeLead, "alpha=lead:oscript-lead"

	h.HandleCommand(&TGMessage{Text: "/new alpha question", Chat: TGChat{ID: 456, Type: "private"}, From: &TGUser{ID: 456}})
	c := waitCreation(t, hub)
	assert.Equal(t, "lead", c.req.Template)
	assert.Equal(t, "full", c.req.AgentRole)
}
