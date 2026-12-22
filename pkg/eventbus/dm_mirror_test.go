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

package eventbus

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestUserMirrorTopic(t *testing.T) {
	topic := TopicUserMirror("p1", "u1")
	project, user, ok := ParseUserMirrorTopic(topic)
	assert.True(t, ok)
	assert.Equal(t, "p1", project)
	assert.Equal(t, "u1", user)
	for _, other := range []string{TopicUserMessages("p1", "u1"), TopicAgentMessages("p1", "a"), "scion.project.p1.agent.a.mirror", ".mirror", ""} {
		_, _, ok := ParseUserMirrorTopic(other)
		assert.False(t, ok, other)
	}
}
