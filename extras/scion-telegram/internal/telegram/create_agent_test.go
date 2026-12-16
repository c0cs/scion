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

import "testing"

func TestParseNewArgs(t *testing.T) {
	cases := []struct{ in, name, tpl, task string }{
		{"/new", "", "", ""},
		{"/new fix-bug", "fix-bug", "", ""},
		{"/new fix-bug fix the login page", "fix-bug", "", "fix the login page"},
		{"/new@scion_bot fix-bug  fix it", "fix-bug", "", "fix it"},
		{"/new fix-bug template=fast-dev fix it", "fix-bug", "fast-dev", "fix it"},
		{"/new fix-bug template=fast-dev", "fix-bug", "fast-dev", ""},
	}
	for _, c := range cases {
		name, tpl, task := parseNewArgs(c.in)
		if name != c.name || tpl != c.tpl || task != c.task {
			t.Errorf("parseNewArgs(%q) = %q, %q, %q; want %q, %q, %q", c.in, name, tpl, task, c.name, c.tpl, c.task)
		}
	}
}

func TestProjectDefaults(t *testing.T) {
	spec := "alpha=dev-template:gpu, beta=:small"
	if tpl, prof := projectDefaults(spec, "alpha"); tpl != "dev-template" || prof != "gpu" {
		t.Fatalf("alpha: got %q %q", tpl, prof)
	}
	if tpl, prof := projectDefaults(spec, "ALPHA"); tpl != "dev-template" || prof != "gpu" {
		t.Fatalf("case: got %q %q", tpl, prof)
	}
	if tpl, prof := projectDefaults(spec, "beta"); tpl != "" || prof != "small" {
		t.Fatalf("beta: got %q %q", tpl, prof)
	}
	if tpl, prof := projectDefaults(spec, "gamma"); tpl != "" || prof != "" {
		t.Fatalf("unknown project: got %q %q", tpl, prof)
	}
	if tpl, prof := projectDefaults("", "alpha"); tpl != "" || prof != "" {
		t.Fatalf("empty spec: got %q %q", tpl, prof)
	}
}

func TestTemplateRole(t *testing.T) {
	spec := " ecm-lead-hub = full , ecm-lead-codex-hub=full,bad,x=superuser,ro=readonly,=full,Case=none"
	cases := map[string]string{
		"ecm-lead-hub":       "full",
		"ecm-lead-codex-hub": "full",
		"ro":                 "readonly",
		"Case":               "none",
		"case":               "",
		"x":                  "",
		"bad":                "",
		"other":              "",
		"":                   "",
	}
	for tpl, want := range cases {
		if got := templateRole(spec, tpl); got != want {
			t.Errorf("templateRole(%q) = %q, want %q", tpl, got, want)
		}
	}
	if got := templateRole("", "ecm-lead-hub"); got != "" {
		t.Errorf("empty spec = %q", got)
	}
}

func TestTemplateProfile(t *testing.T) {
	spec := " ecm-lead-hub = oscript-lead , w=oscript-worker,bad,x=bad name,y=a/b,=p,Case=P.1_x"
	cases := map[string]string{
		"ecm-lead-hub": "oscript-lead",
		"w":            "oscript-worker",
		"Case":         "P.1_x",
		"case":         "",
		"x":            "",
		"y":            "",
		"bad":          "",
		"other":        "",
		"":             "",
	}
	for tpl, want := range cases {
		if got := templateProfile(spec, tpl); got != want {
			t.Errorf("templateProfile(%q) = %q, want %q", tpl, got, want)
		}
	}
	if got := templateProfile("", "ecm-lead-hub"); got != "" {
		t.Errorf("empty spec = %q", got)
	}
}
