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
	// RuntimeBrokerID selects the runtime broker that runs the agent. Empty
	// uses the project's default broker.
	RuntimeBrokerID string `json:"runtimeBrokerId,omitempty"`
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

	mode, leadSpec := h.modeAndLeadSpec()
	var name, template, task, agentRole string
	var defTemplate, broker string
	if mode == modeLead {
		// Lead bot: "[template=<t>] <question>", a lead template of the project, its broker and role.
		task = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), strings.Fields(text)[0]))
		// The main bot's form "/new <project> <name> template=<t> ..." is
		// accepted too: the word before template= stays in the question.
		before, wanted, picked := "", "", false
		if words := strings.Fields(task); len(words) > 1 && !strings.HasPrefix(words[0], "template=") && strings.HasPrefix(words[1], "template=") {
			before = words[0] + " "
			task = strings.TrimSpace(strings.TrimPrefix(task, words[0]))
		}
		if first := strings.Fields(task); len(first) > 0 && strings.HasPrefix(first[0], "template=") {
			wanted, picked = strings.TrimPrefix(first[0], "template="), true
			task = strings.TrimSpace(strings.TrimPrefix(task, first[0]))
		}
		if task == "" {
			h.reply(chatID, leadNewUsage)
			return
		}
		task = before + task
		if groupTemplateFor(os.Getenv(groupTemplatesEnv), projectSlug, projectID) != "" && isGroupChat(chatID) {
			h.reply(chatID, groupTemplateHint)
			return
		}
		var ok bool
		template, broker, ok = leadTemplateFor(leadSpec, projectSlug)
		if !ok {
			h.reply(chatID, fmt.Sprintf("Project %s has no lead team.", projectSlug))
			return
		}
		if picked {
			if template, broker, ok = leadTemplateNamed(leadSpec, projectSlug, wanted); !ok {
				h.reply(chatID, fmt.Sprintf("Template %q is not allowed in %s. Allowed: %s", wanted, projectSlug, strings.Join(leadTemplatesOf(leadSpec, projectSlug), ", ")))
				return
			}
		}
		agentRole = "full"
		name = fmt.Sprintf("lead-%s", strconv.FormatInt(time.Now().Unix(), 36))
		if !picked && h.askNewModel(msg, template, projectID, projectSlug, name, task, broker, mode, leadSpec) {
			return
		}
	} else {
		name, template, task = parseNewArgs(text)
		if name == "" {
			h.reply(chatID, newUsage)
			return
		}
		explicit := template
		defTemplate, broker = projectDefaults(os.Getenv(newAgentDefaultsEnv), projectSlug)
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
		if explicit == "" && template == defTemplate && h.askNewModel(msg, template, projectID, projectSlug, name, task, broker, mode, leadSpec) {
			return
		}
		agentRole, broker = h.templateSettings(template, broker, mode)
	}

	h.createNewAgent(ctx, chatID, creator, mapping, principal, projectID, projectSlug, name, template, task, agentRole, broker)
}

// createNewAgent checks the name and creates the agent; /new and the model
// choice share it.
func (h *CommandHandler) createNewAgent(ctx context.Context, chatID int64, creator AgentCreator, mapping *TelegramUserMapping, principal, projectID, projectSlug, name, template, task, agentRole, broker string) {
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
		if err := h.rememberDMConversation(cctx, mapping.TelegramUserID, projectID, slug); err != nil {
			h.log.Warn("Failed to save DM conversation context", "error", err)
		}
		agent, err := creator.CreateAgent(cctx, projectID, CreateAgentRequest{Name: slug, Template: template, Task: task, RuntimeBrokerID: broker, Notify: true, AgentRole: agentRole}, principal)
		var he *HubError
		if errors.As(err, &he) && he.Code == "start_outcome_unknown" {
			// The hub stopped waiting for the broker; the agent usually comes up anyway.
			h.log.Warn("Agent start outcome unknown", "slug", slug, "project_id", projectID, "error", err)
			h.reply(chatID, fmt.Sprintf("⏳ Agent %s in %s is still starting. You will get a message when its state changes.", slug, projectSlug))
			return
		}
		if err != nil {
			h.log.Error("Failed to create agent", "slug", slug, "project_id", projectID, "error", err)
			h.reply(chatID, "❌ "+hubErrorText(err, mapping.ScionEmail, projectSlug, "Failed to create agent "+slug+": "+err.Error()))
			return
		}
		done := fmt.Sprintf("✅ Agent %s created in %s.\n%s/agents/%s",
			agent.Slug, projectSlug, strings.TrimRight(h.hubClient.HubBaseURL(), "/"), agent.ID)
		h.reply(chatID, done)
		if dm, err := strconv.ParseInt(mapping.TelegramUserID, 10, 64); err == nil && dm != chatID {
			h.reply(dm, done+"\nIt will write to you here. Reply to its messages to answer.")
		}
	}()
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
// template and runtime broker id /new uses per project when the user gives
// none: "project=template:broker-id,project2=template2:broker-id2". Either
// part may be empty to keep the Hub's own default. The key is the project slug.
const newAgentDefaultsEnv = "SCION_TELEGRAM_NEW_AGENT_DEFAULTS"

// projectDefaults parses a newAgentDefaultsEnv value and returns the defaults
// of one project; an empty part (or an unknown project) leaves the Hub's own
// default.
func projectDefaults(spec, project string) (template, broker string) {
	for _, item := range strings.Split(spec, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(item), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), project) {
			continue
		}
		t, b, _ := strings.Cut(v, ":")
		return strings.TrimSpace(t), strings.TrimSpace(b)
	}
	return "", ""
}

// rememberDMConversation records the user's direct message chat as the place
// for the new agent's messages to them and as their current DM target.
func (h *CommandHandler) rememberDMConversation(ctx context.Context, telegramUserID, projectID, agentSlug string) error {
	chatID, err := strconv.ParseInt(telegramUserID, 10, 64)
	if err != nil {
		return err
	}
	if h.onAgentCreated != nil {
		h.onAgentCreated(telegramUserID, projectID, agentSlug)
	}
	return h.store.SaveConversationContext(ctx, &ConversationContext{
		TelegramUserID: telegramUserID,
		ProjectID:      projectID,
		AgentSlug:      agentSlug,
		LastChatID:     chatID,
		LastMessageAt:  time.Now(),
	})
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

const (
	// templateBrokersEnv names the optional environment variable that sets the
	// runtime broker requested for agents created from a template:
	// "template=broker,template2=broker2". The plugin config key
	// template_brokers wins over it. The broker is an id, name or slug of a
	// runtime broker; the Hub resolves it. A listed template's broker replaces
	// the project default broker; a template not listed keeps it. Template
	// names are matched case-sensitively.
	templateBrokersEnv = "SCION_TELEGRAM_TEMPLATE_BROKERS"

	// removedTemplateProfilesEnv and removedTemplateProfilesKey are the retired
	// per-template broker profile settings. Hubs no longer have broker
	// profiles, so a leftover setting must stop the plugin instead of being
	// ignored.
	removedTemplateProfilesEnv = "SCION_TELEGRAM_TEMPLATE_PROFILES"
	removedTemplateProfilesKey = "template_profiles"
)

// templateBroker parses a templateBrokersEnv value and returns the broker of
// one template, or "" when it is not listed. Malformed entries and broker
// values containing whitespace are ignored.
func templateBroker(spec, template string) string {
	if template == "" {
		return ""
	}
	for _, item := range strings.Split(spec, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(item), "=")
		if !ok || strings.TrimSpace(k) != template {
			continue
		}
		if b := strings.TrimSpace(v); b != "" && !strings.ContainsAny(b, " \t\r\n") {
			return b
		}
	}
	return ""
}

// checkRemovedTemplateProfiles fails when a retired per-template broker
// profile setting is still present in the plugin config or environment.
func checkRemovedTemplateProfiles(config map[string]string) error {
	if config[removedTemplateProfilesKey] != "" {
		return fmt.Errorf("config key %s was removed: broker profiles no longer exist; use template_brokers (template=broker) instead", removedTemplateProfilesKey)
	}
	if os.Getenv(removedTemplateProfilesEnv) != "" {
		return fmt.Errorf("environment variable %s was removed: broker profiles no longer exist; use template_brokers or %s (template=broker) instead", removedTemplateProfilesEnv, templateBrokersEnv)
	}
	return nil
}

const (
	// modeEnv selects the bot's role: "main" refuses lead templates and never
	// requests role full; "lead" only starts the project's lead agent with
	// role full. Unset keeps the generic behaviour. The plugin config keys
	// mode and lead_templates (one value per plugin instance) win over these env vars.
	modeEnv  = "SCION_TELEGRAM_MODE"
	modeMain = "main"
	modeLead = "lead"

	// leadTemplatesEnv lists the lead template and runtime broker per project:
	// "project=template:broker,project2=template2:broker2". Projects not
	// listed have no lead team. Several entries of one project: the first is
	// the default, the others can be picked with template=.
	leadTemplatesEnv = "SCION_TELEGRAM_LEAD_TEMPLATES"

	leadNewUsage = "Usage: /new <project> [template=<template>] <question>"
)

// leadTemplateFor returns the lead template and runtime broker of a project.
func leadTemplateFor(spec, project string) (template, broker string, ok bool) {
	t, b := projectDefaults(spec, project)
	return t, b, t != ""
}

// leadTemplateNamed returns the listed lead template of a project with this
// exact name and its runtime broker.
func leadTemplateNamed(spec, project, name string) (template, broker string, ok bool) {
	for _, item := range strings.Split(spec, ",") {
		k, v, found := strings.Cut(strings.TrimSpace(item), "=")
		if !found || project == "" || !strings.EqualFold(strings.TrimSpace(k), project) {
			continue
		}
		t, b, _ := strings.Cut(v, ":")
		if t = strings.TrimSpace(t); t != "" && t == name {
			return t, strings.TrimSpace(b), true
		}
	}
	return "", "", false
}

// leadTemplatesOf returns every lead template listed for a project.
func leadTemplatesOf(spec, project string) []string {
	var out []string
	for _, item := range strings.Split(spec, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(item), "=")
		if !ok || project == "" || !strings.EqualFold(strings.TrimSpace(k), project) {
			continue
		}
		t, _, _ := strings.Cut(v, ":")
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, t)
		}
	}
	return out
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
