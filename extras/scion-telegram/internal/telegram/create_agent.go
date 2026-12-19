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

// /new creates an agent in the group's linked project, or in a project named
// in a direct message, as the linked Scion user (X-Scion-On-Behalf-Of). The
// hub enforces project RBAC (agent:create) for that user.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	neturl "net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

// createAgentTimeout bounds a create: the hub dispatches container
// create+start synchronously, which routinely takes 30-120s.
const createAgentTimeout = 5 * time.Minute

const newUsage = "Usage: /new <name> [template=<template>] <task> (in a group linked to a project)\n" +
	"or /new <project> <name> [template=<template>] <task> (in a direct message).\n" +
	"The agent is created as your Scion account and talks to you in a direct message."

// CreateAgentRequest is the body of POST /api/v1/projects/{id}/agents.
type CreateAgentRequest struct {
	Name     string `json:"name"`
	Template string `json:"template,omitempty"`
	Task     string `json:"task,omitempty"`
	// Profile is the runtime broker profile of the agent.
	Profile string `json:"profile,omitempty"`
	// Notify subscribes the creator to the agent's state changes.
	Notify bool `json:"notify,omitempty"`
	// AgentRole is the Hub role of the agent (none, readonly, baseline, full);
	// empty keeps the Hub's default.
	AgentRole string `json:"agentRole,omitempty"`
}

// CreatedAgent is the part of the hub's create response the bot reports.
type CreatedAgent struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// AgentCreator is implemented by hub clients that can create agents.
type AgentCreator interface {
	CreateAgent(ctx context.Context, projectID string, req CreateAgentRequest, onBehalfOf string) (*CreatedAgent, error)
}

func (c *httpHubClient) CreateAgent(ctx context.Context, projectID string, req CreateAgentRequest, onBehalfOf string) (*CreatedAgent, error) {
	endpoint := fmt.Sprintf("%s/api/v1/projects/%s/agents", c.hubURL, neturl.PathEscape(projectID))
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal create agent request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create agent request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	setOnBehalfOf(httpReq, onBehalfOf)
	if err := c.signRequest(httpReq); err != nil {
		return nil, fmt.Errorf("sign request: %w", err)
	}

	// The shared client has a short timeout; creates need the long one.
	client := &http.Client{Timeout: createAgentTimeout, Transport: c.httpClient.Transport}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("create agent request failed: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusCreated:
		var result struct {
			Agent CreatedAgent `json:"agent"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			return nil, fmt.Errorf("decode create agent response: %w", err)
		}
		return &result.Agent, nil
	case http.StatusOK:
		// The hub resumed an existing agent of that name instead of creating one.
		return nil, fmt.Errorf("an agent with this name already exists and was resumed - use a different name")
	default:
		return nil, newHubError("create agent", resp)
	}
}

// parseNewArgs splits "/new <name> [template=<t>] <task>".
func parseNewArgs(text string) (name, template, task string) {
	fields := strings.Fields(text)
	if len(fields) < 2 {
		return "", "", ""
	}
	name = fields[1]
	rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), fields[0]))
	rest = strings.TrimSpace(strings.TrimPrefix(rest, name))
	if len(fields) > 2 && strings.HasPrefix(fields[2], "template=") {
		template = strings.TrimPrefix(fields[2], "template=")
		rest = strings.TrimSpace(strings.TrimPrefix(rest, fields[2]))
	}
	return name, template, rest
}

func (h *CommandHandler) handleNew(msg *TGMessage) {
	chatID := msg.Chat.ID
	creator, ok := h.hubClient.(AgentCreator)
	if !ok {
		h.reply(chatID, "Agent creation is not available.")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	mapping, principal, ok := h.requireLinkedSender(ctx, msg)
	if !ok {
		return
	}

	// In a group the project is the group's link; in a DM it is the first argument.
	var projectID, projectSlug string
	text := msg.Text
	if isGroupChat(chatID) {
		link, err := h.store.GetGroupLink(ctx, chatID)
		if err != nil {
			h.log.Error("Failed to get group link", "chat_id", chatID, "error", err)
			h.reply(chatID, "Something went wrong. Please try again.")
			return
		}
		if link == nil {
			h.reply(chatID, "This group is not linked to a project. Use /setup first, or use /new in a direct message.")
			return
		}
		projectID, projectSlug = link.ProjectID, link.ProjectSlug
	} else {
		fields := strings.Fields(text)
		if len(fields) < 3 {
			h.reply(chatID, newUsage)
			return
		}
		projects, err := h.hubClient.ListProjectsForUser(ctx, principal)
		if err != nil {
			h.log.Error("Failed to list projects for /new", "error", err)
			h.reply(chatID, hubErrorText(err, mapping.ScionEmail, "", "Failed to list your projects. Please try again later."))
			return
		}
		for _, p := range projects {
			if fields[1] == p.Slug || fields[1] == p.Name || fields[1] == p.ID {
				projectID, projectSlug = p.ID, p.Slug
				break
			}
		}
		if projectID == "" {
			names := make([]string, 0, len(projects))
			for _, p := range projects {
				names = append(names, p.Slug)
			}
			h.reply(chatID, fmt.Sprintf("No project %q among yours: %s", fields[1], strings.Join(names, ", ")))
			return
		}
		text = fields[0] + " " + strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), fields[0])), fields[1]))
	}

	mode, leadSpec := h.mode, h.leadTemplates
	if mode == "" {
		mode, leadSpec = os.Getenv(modeEnv), os.Getenv(leadTemplatesEnv)
	}
	var name, template, task, agentRole string
	var defTemplate, profile string
	if mode == modeLead {
		// Lead bot: only "<question>", the project's lead template, profile and role.
		task = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), strings.Fields(text)[0]))
		if task == "" {
			h.reply(chatID, leadNewUsage)
			return
		}
		if groupTemplateFor(os.Getenv(groupTemplatesEnv), projectSlug, projectID) != "" && isGroupChat(chatID) {
			h.reply(chatID, groupTemplateHint)
			return
		}
		var ok bool
		template, profile, ok = leadTemplateFor(leadSpec, projectSlug)
		if !ok {
			h.reply(chatID, fmt.Sprintf("Project %s has no lead team.", projectSlug))
			return
		}
		agentRole = "full"
		name = fmt.Sprintf("lead-%s", strconv.FormatInt(time.Now().Unix(), 36))
	} else {
		name, template, task = parseNewArgs(text)
		if name == "" {
			h.reply(chatID, newUsage)
			return
		}
		defTemplate, profile = projectDefaults(os.Getenv(newAgentDefaultsEnv), projectSlug)
		if template == "" {
			template = defTemplate
		}
		// A group of a project with a group template creates only that
		// template, whatever the user asked for.
		if gt := groupTemplateFor(os.Getenv(groupTemplatesEnv), projectSlug, projectID); gt != "" && isGroupChat(chatID) {
			template = gt
		}
		if mode == modeMain && isLeadTemplate(leadSpec, template) {
			h.reply(chatID, "Lead agents start in the lead bot.")
			return
		}
		agentRole = templateRole(os.Getenv(templateRolesEnv), template)
		if mode == modeMain && agentRole == "full" {
			agentRole = ""
		}
		if p := templateProfile(os.Getenv(templateProfilesEnv), template); p != "" {
			profile = p
		}
	}

	slug := api.Slugify(name)
	if slug == "" {
		h.reply(chatID, fmt.Sprintf("%q is not a valid agent name. Use at least one letter or number.", name))
		return
	}

	agents, err := h.hubClient.ListAgents(ctx, projectID, principal)
	if err != nil {
		h.log.Error("Failed to list agents before create", "project_id", projectID, "error", err)
		h.reply(chatID, hubErrorText(err, mapping.ScionEmail, projectSlug, "Failed to check existing agents. Please try again later."))
		return
	}
	for _, a := range agents {
		if a.Slug == slug {
			h.reply(chatID, fmt.Sprintf("An agent named %s already exists in %s. Choose a different name.", slug, projectSlug))
			return
		}
	}

	h.log.Info("Creating agent from Telegram", "slug", slug, "template", template,
		"project_id", projectID, "chat_id", chatID, "on_behalf_of", principal)
	h.reply(chatID, fmt.Sprintf("⏳ Creating agent %s in %s as %s…", slug, projectSlug, mapping.ScionEmail))

	// Creating can take minutes; do not block the update loop.
	go func() {
		cctx, ccancel := context.WithTimeout(context.Background(), createAgentTimeout)
		defer ccancel()
		// Remember the creator's DM first, so the agent's first messages go there.
		if err := rememberDMConversation(cctx, h.store, mapping.TelegramUserID, projectID, slug); err != nil {
			h.log.Warn("Failed to save DM conversation context", "error", err)
		}
		agent, err := creator.CreateAgent(cctx, projectID, CreateAgentRequest{Name: slug, Template: template, Task: task, Profile: profile, Notify: true, AgentRole: agentRole}, principal)
		var he *HubError
		if errors.As(err, &he) && he.Code == "start_outcome_unknown" {
			// The hub stopped waiting for the broker; the agent usually comes up anyway.
			h.log.Warn("Agent start outcome unknown", "slug", slug, "project_id", projectID, "error", err)
			h.reply(chatID, fmt.Sprintf("⏳ Agent %s in %s is still starting. You will get a message when it is running.", slug, projectSlug))
			// local: the hub sends no notification for "running", so follow the
			// start here and send the same "created" message once it runs.
			wctx, wcancel := context.WithTimeout(context.Background(), startFollowTimeout)
			defer wcancel()
			a, ok := waitAgentRunning(wctx, h.hubClient, projectID, principal, slug, startFollowInterval)
			if !ok {
				h.log.Warn("Agent not running after the start follow-up", "slug", slug, "project_id", projectID)
				return
			}
			h.replyCreated(chatID, mapping.TelegramUserID, projectSlug, a.Slug, a.ID)
			return
		}
		if err != nil {
			h.log.Error("Failed to create agent", "slug", slug, "project_id", projectID, "error", err)
			h.reply(chatID, "❌ "+hubErrorText(err, mapping.ScionEmail, projectSlug, "Failed to create agent "+slug+": "+err.Error()))
			return
		}
		h.replyCreated(chatID, mapping.TelegramUserID, projectSlug, agent.Slug, agent.ID)
	}()
}

// replyCreated sends "agent created" to the chat and, when the chat is a group,
// to the creator's direct messages.
func (h *CommandHandler) replyCreated(chatID int64, telegramUserID, projectSlug, agentSlug, agentID string) {
	done := fmt.Sprintf("✅ Agent %s created in %s.\n%s/agents/%s",
		agentSlug, projectSlug, strings.TrimRight(h.hubClient.HubBaseURL(), "/"), agentID)
	h.reply(chatID, done)
	if dm, err := strconv.ParseInt(telegramUserID, 10, 64); err == nil && dm != chatID {
		h.reply(dm, done+"\nIt will write to you here. Reply to its messages to answer.")
	}
}

// Follow-up of a start the hub stopped waiting for (start_outcome_unknown).
var (
	startFollowTimeout  = 15 * time.Minute
	startFollowInterval = 15 * time.Second
)

// waitAgentRunning polls the project's agents until slug is in phase "running"
// (true) or in a final phase, or ctx ends (false). List errors are retried.
func waitAgentRunning(ctx context.Context, hub HubClient, projectID, principal, slug string, every time.Duration) (AgentInfo, bool) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if agents, err := hub.ListAgents(ctx, projectID, principal); err == nil {
			for _, a := range agents {
				if a.Slug != slug {
					continue
				}
				switch strings.ToLower(a.Phase) {
				case "running":
					return a, true
				case "error", "stopped", "halted":
					return a, false
				}
			}
		}
		select {
		case <-ctx.Done():
			return AgentInfo{}, false
		case <-t.C:
		}
	}
}

// handleProjects lists the projects the linked user can see, i.e. the
// <project> values /new accepts in a direct message.
func (h *CommandHandler) handleProjects(msg *TGMessage) {
	chatID := msg.Chat.ID
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	mapping, principal, ok := h.requireLinkedSender(ctx, msg)
	if !ok {
		return
	}
	projects, err := h.hubClient.ListProjectsForUser(ctx, principal)
	if err != nil {
		h.log.Error("Failed to list projects", "error", err)
		h.reply(chatID, hubErrorText(err, mapping.ScionEmail, "", "Failed to list your projects. Please try again later."))
		return
	}
	if len(projects) == 0 {
		h.reply(chatID, "You have no projects in Scion ("+mapping.ScionEmail+").")
		return
	}
	var b strings.Builder
	b.WriteString("Your projects (use the first word in /new):\n")
	for _, p := range projects {
		b.WriteString("• " + p.Slug)
		if p.Name != "" && p.Name != p.Slug {
			b.WriteString(" — " + p.Name)
		}
		b.WriteString("\n")
	}
	h.reply(chatID, strings.TrimRight(b.String(), "\n"))
}

// newAgentDefaultsEnv names the optional environment variable that sets the
// template and runtime broker profile /new uses per project when the user
// gives none: "project=template:profile,project2=template2:profile2". Either
// part may be empty to keep the Hub's own default. The key is the project slug.
const newAgentDefaultsEnv = "SCION_TELEGRAM_NEW_AGENT_DEFAULTS"

// projectDefaults parses a newAgentDefaultsEnv value and returns the defaults
// of one project; an empty part (or an unknown project) leaves the Hub's own
// default.
func projectDefaults(spec, project string) (template, profile string) {
	for _, item := range strings.Split(spec, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(item), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), project) {
			continue
		}
		t, p, _ := strings.Cut(v, ":")
		return strings.TrimSpace(t), strings.TrimSpace(p)
	}
	return "", ""
}

// templateRolesEnv names the optional environment variable that sets the Hub
// agent role requested for agents created from a template:
// "template=role,template2=role2". Roles: none, readonly, baseline, full.
// Template names are matched case-sensitively. A template not listed keeps
// the Hub's default role.
const templateRolesEnv = "SCION_TELEGRAM_TEMPLATE_ROLES"

// templateRole parses a templateRolesEnv value and returns the role of one
// template, or "" when it is not listed. Malformed entries and unknown roles
// are ignored.
func templateRole(spec, template string) string {
	if template == "" {
		return ""
	}
	for _, item := range strings.Split(spec, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(item), "=")
		if !ok || strings.TrimSpace(k) != template {
			continue
		}
		switch role := strings.TrimSpace(v); role {
		case "none", "readonly", "baseline", "full":
			return role
		}
	}
	return ""
}

// templateProfilesEnv names the optional environment variable that sets the
// runtime broker profile requested for agents created from a template:
// "template=profile,template2=profile2". Profile names match
// [A-Za-z0-9._-]+. A listed template's profile replaces the project default
// profile; a template not listed keeps it. Template names are matched
// case-sensitively.
const templateProfilesEnv = "SCION_TELEGRAM_TEMPLATE_PROFILES"

// templateProfile parses a templateProfilesEnv value and returns the profile
// of one template, or "" when it is not listed. Malformed entries and invalid
// profile names are ignored.
func templateProfile(spec, template string) string {
	if template == "" {
		return ""
	}
	for _, item := range strings.Split(spec, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(item), "=")
		if !ok || strings.TrimSpace(k) != template {
			continue
		}
		if p := strings.TrimSpace(v); validProfileName(p) {
			return p
		}
	}
	return ""
}

func validProfileName(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

const (
	// modeEnv selects the bot's role: "main" refuses lead templates and never
	// requests role full; "lead" only starts the project's lead agent with
	// role full. Unset keeps the generic behaviour. The plugin config keys
	// mode and lead_templates (one value per plugin instance) win over these env vars.
	modeEnv  = "SCION_TELEGRAM_MODE"
	modeMain = "main"
	modeLead = "lead"

	// leadTemplatesEnv lists the lead template and profile per project:
	// "project=template:profile,project2=template2:profile2". Projects not
	// listed have no lead team.
	leadTemplatesEnv = "SCION_TELEGRAM_LEAD_TEMPLATES"

	leadNewUsage = "Usage: /new <project> <question>"
)

// leadTemplateFor returns the lead template and profile of a project.
func leadTemplateFor(spec, project string) (template, profile string, ok bool) {
	t, p := projectDefaults(spec, project)
	return t, p, t != ""
}

// isLeadTemplate reports whether a template is any project's lead template.
func isLeadTemplate(spec, template string) bool {
	if template == "" {
		return false
	}
	for _, item := range strings.Split(spec, ",") {
		_, v, ok := strings.Cut(strings.TrimSpace(item), "=")
		if !ok {
			continue
		}
		t, _, _ := strings.Cut(v, ":")
		if strings.TrimSpace(t) == template {
			return true
		}
	}
	return false
}
