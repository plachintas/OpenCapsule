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

package agent

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/yawaflua/marusya-gemini/internal/audio"
	"github.com/yawaflua/marusya-gemini/internal/indicator"
	"github.com/yawaflua/marusya-gemini/internal/models"
)

// countingPlayer records the bytes written to it.
type countingPlayer struct{ played int }

func (p *countingPlayer) Open(context.Context, models.AudioFormat) (audio.Stream, error) {
	return &countingStream{p}, nil
}

type countingStream struct{ p *countingPlayer }

func (s *countingStream) Write(b []byte) error { s.p.played += len(b); return nil }
func (s *countingStream) Drain() error         { return nil }
func (s *countingStream) Abort() error         { return nil }

// TestCancelledReplyStaysSilent covers the owner's "a tap does not cancel her
// while she speaks": stopPlayback closed the stream, but the next audio chunk
// of the same reply opened a new one and the answer carried on.
func TestCancelledReplyStaysSilent(t *testing.T) {
	p := &countingPlayer{}
	s := &session{a: &Agent{log: slog.New(slog.DiscardHandler), player: p, indicator: indicator.Nop{}}, state: stateSpeaking}

	s.dropped = true
	s.onAudio(context.Background(), []byte{1, 2, 3})
	if p.played != 0 {
		t.Fatalf("cancelled reply played %d bytes, want silence", p.played)
	}

	// A fresh turn accepts audio again.
	s.dropped = false
	s.onAudio(context.Background(), []byte{1, 2, 3})
	if p.played != 3 {
		t.Fatalf("new reply played %d bytes, want 3", p.played)
	}
}

// TestButtonEndsThinkingTurn covers "pressing while she thinks cancels
// nothing": the server drops its model session without a turn_complete, so the
// device must leave thinking/speaking on its own or the ring stays green.
func TestButtonEndsThinkingTurn(t *testing.T) {
	s := &session{a: &Agent{log: slog.New(slog.DiscardHandler), indicator: indicator.Nop{}}, state: stateThinking}
	s.onButton(context.Background(), "media_toggle", time.Time{})
	if s.state != stateIdle {
		t.Fatalf("state after the button = %v, want idle", s.state)
	}
	if !s.dropped {
		t.Fatal("the cancelled reply must stay dropped")
	}
}

// TestButtonCancelWindow covers the cancel rules: a press right after a
// button-started recording is the panel's phantom press and must be ignored,
// a later one cancels, and a follow-up window cancels at once.
func TestButtonCancelWindow(t *testing.T) {
	now := time.Now()
	newSession := func(byButton bool) *session {
		return &session{
			a:        &Agent{log: slog.New(slog.DiscardHandler), indicator: indicator.Nop{}},
			state:    stateListening,
			byButton: byButton,
			since:    now,
		}
	}

	s := newSession(true)
	s.onButton(context.Background(), "media_toggle", now.Add(time.Second))
	if s.state != stateListening {
		t.Fatalf("a press inside the phantom window cancelled the recording")
	}
	s.onButton(context.Background(), "media_toggle", now.Add(3*time.Second))
	if s.state != stateIdle {
		t.Fatalf("state after a late press = %v, want idle", s.state)
	}

	follow := newSession(false)
	follow.onButton(context.Background(), "media_toggle", now.Add(300*time.Millisecond))
	if follow.state != stateIdle {
		t.Fatalf("a follow-up press must cancel at once, state = %v", follow.state)
	}
}
