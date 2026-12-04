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

package fallback

import (
	"errors"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	tests := []struct {
		text   string
		kind   Kind
		action string
		delta  int
	}{
		{"Включи светильник", KindHome, "", 0},
		{"выключи свет в спальне!", KindHome, "", 0},
		{"Свет на кухне выключи", KindHome, "", 0},
		{"поставь на паузу", KindMusic, "pause", 0},
		{"продолжай", KindMusic, "resume", 0},
		{"следующий трек", KindMusic, "next", 0},
		{"следующее", KindMusic, "next", 0},
		{"предыдущее", KindMusic, "previous", 0},
		{"переключи свет", KindHome, "", 0},
		{"верни предыдущий", KindMusic, "previous", 0},
		{"выключи музыку", KindMusic, "stop", 0},
		{"стоп", KindMusic, "stop", 0},
		{"громче", KindVolume, "", 10},
		{"сделай потише", KindVolume, "", -10},
		{"который час", KindTime, "", 0},
		{"вернись в обычный режим", KindRetry, "", 0},
		{"попробуй облако", KindRetry, "", 0},
		{"выключи всё в спальне", KindHome, "", 0},
		{"включи весь свет", KindHome, "", 0},
		{"ярче", KindHome, "", 0},
		{"расскажи анекдот", KindUnknown, "", 0},
		{"", KindUnknown, "", 0},
	}
	for _, tt := range tests {
		got := Parse(tt.text)
		if got.Kind != tt.kind || got.Action != tt.action || got.Delta != tt.delta {
			t.Errorf("Parse(%q) = %+v, want kind=%s action=%q delta=%d",
				tt.text, got, tt.kind, tt.action, tt.delta)
		}
	}
}

func TestParseKeepsText(t *testing.T) {
	cmd := Parse("Включи светильник")
	if cmd.Text != "Включи светильник" {
		t.Errorf("Text = %q, the home plugin needs the phrase as heard", cmd.Text)
	}
}

func TestStateAuto(t *testing.T) {
	s, err := NewState(ModeAuto, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if s.Active() {
		t.Fatal("auto mode must start idle")
	}
	if !s.Fail("quota") {
		t.Fatal("Fail must arm the fallback")
	}
	if !s.Active() {
		t.Fatal("fallback must be active after a failure")
	}
	if s.Reason() != "quota" {
		t.Errorf("reason = %q", s.Reason())
	}
	// Expiry is checked against the clock; move it back instead of sleeping.
	s.mu.Lock()
	s.until = time.Now().Add(-time.Second)
	s.mu.Unlock()
	if s.Active() {
		t.Fatal("fallback must expire with the window")
	}
}

func TestStateOffAndForce(t *testing.T) {
	off, err := NewState(ModeOff, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if off.Fail("quota") {
		t.Fatal("off must never answer locally")
	}
	force, err := NewState(ModeForce, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !force.Active() {
		t.Fatal("force must answer locally right away")
	}
	if !force.Until().IsZero() {
		t.Fatal("force has no expiry")
	}
	if err := force.SetMode("sideways"); err == nil {
		t.Fatal("an unknown mode must be rejected")
	}
	if err := force.SetMode(ModeAuto); err != nil {
		t.Fatal(err)
	}
	if force.Active() {
		t.Fatal("switching to auto must clear the forced activation")
	}
}

func TestReplyKey(t *testing.T) {
	now := time.Date(2026, 12, 4, 7, 30, 0, 0, time.Local)
	tests := []struct {
		text string
		key  string
	}{
		{"включи светильник", "on"},
		{"выключи свет", "off"},
		{"поставь на паузу", "paused"},
		{"стоп", "stopped"},
		{"громче", "louder"},
		{"тише", "quieter"},
		{"который час", "hour_07"},
		{"вернись в обычный режим", "retry"},
		{"расскажи анекдот", "unknown"},
	}
	for _, tt := range tests {
		if got := ReplyKey(Parse(tt.text), nil, now); got != tt.key {
			t.Errorf("ReplyKey(%q) = %q, want %q", tt.text, got, tt.key)
		}
	}
	if got := ReplyKey(Parse("включи свет"), errors.New("no such device"), now); got != "failed" {
		t.Errorf("a failed command must answer %q, got %q", "failed", got)
	}
}

func TestNormalize(t *testing.T) {
	if got := Normalize("  Включи,  СВЕТИЛЬНИК!  "); got != "включи светильник" {
		t.Errorf("Normalize = %q", got)
	}
	if got := Normalize("всё ёлка"); got != "все елка" {
		t.Errorf("ё must fold to е, got %q", got)
	}
}
