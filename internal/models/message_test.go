// Copyright 2026 The Marusya-Gemini Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package models

import "testing"

// TestValidateButton keeps the transport from dropping the connection on a key
// gesture: an unvalidated message type ends the device session, so a button
// press used to disconnect the speaker instead of skipping a track.
func TestValidateButton(t *testing.T) {
	cases := []struct {
		name string
		msg  Message
		ok   bool
	}{
		{"button", Message{Type: TypeButton, Button: &Button{Action: "media_next"}}, true},
		{"button without action", Message{Type: TypeButton, Button: &Button{}}, false},
		{"button without payload", Message{Type: TypeButton}, false},
		{"unknown type", Message{Type: "nonsense"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.msg.Validate()
			if (err == nil) != c.ok {
				t.Fatalf("Validate() = %v, want ok=%v", err, c.ok)
			}
		})
	}
}
