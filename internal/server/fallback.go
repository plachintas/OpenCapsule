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

package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/yawaflua/marusya-gemini/internal/fallback"
	"github.com/yawaflua/marusya-gemini/internal/models"
	"github.com/yawaflua/marusya-gemini/internal/provider"
)

// fallbackMaxAudio bounds the audio kept for one local turn: twelve seconds
// at 16 kHz, 16-bit. A longer "utterance" is noise, and a stuck stream must
// not grow the buffer without limit.
const fallbackMaxAudio = 12 * 16000 * 2

// fallbackTurnTimeout bounds a locally answered turn: transcribing and
// running a plugin is fast, and the device waits for its answer.
const fallbackTurnTimeout = 20 * time.Second

// fallbackFail arms the local answers after a provider error and reports
// whether this turn can be answered without the model.
func (s *Server) fallbackFail(err error) bool {
	active := s.fb.Fail(err.Error())
	if !active {
		return false
	}
	s.cfg.Logger.Warn("fallback: answering locally", "mode", s.fb.Mode(),
		"reason", err.Error(), "until", s.fb.Until())
	s.events.publish(Event{Kind: EventSettings})
	return true
}

// beginFallbackTurn starts a turn answered locally. The device behaves as
// usual — it streams the utterance — but the audio goes to the wake spotter
// instead of a model.
func (d *deviceSession) beginFallbackTurn(turnID, reason string) {
	d.mu.Lock()
	d.turnID, d.inTurn, d.awaiting, d.suppress = turnID, true, false, false
	d.source, d.ending, d.output, d.retryText = SourceVoice, false, false, ""
	d.fbTurn, d.fbPCM = true, d.fbPCM[:0]
	d.used = true
	d.heard.Reset()
	d.said.Reset()
	if d.idle != nil {
		d.idle.Stop()
	}
	d.mu.Unlock()
	d.log.Info("fallback turn", "turn", turnID, "reason", reason)
	d.srv.events.devicesChanged()
}

// appendTurnAudio keeps the utterance for the local decoder.
func (d *deviceSession) appendTurnAudio(pcm []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.fbTurn || len(d.fbPCM) >= fallbackMaxAudio {
		return
	}
	room := fallbackMaxAudio - len(d.fbPCM)
	if len(pcm) > room {
		pcm = pcm[:room]
	}
	d.fbPCM = append(d.fbPCM, pcm...)
}

// answerLocally transcribes the turn with the wake spotter, runs the command
// and speaks a pre-rendered reply. Errors still end the turn: the device must
// not wait for a model that is not there.
func (d *deviceSession) answerLocally(turnID string, pcm []byte) {
	ctx, cancel := context.WithTimeout(d.ctx, fallbackTurnTimeout)
	defer cancel()
	start := time.Now()
	text, err := fallback.Decode(ctx, d.srv.cfg.WakeURL, pcm)
	if err != nil {
		d.log.Warn("fallback: decode", "err", err)
	}
	cmd := fallback.Parse(text)
	var runErr error
	switch cmd.Kind {
	case fallback.KindRetry:
		// The operator asked to try the cloud again: the next turn opens a
		// fresh session instead of waiting out the window.
		d.srv.fb.Recover()
	case fallback.KindHome:
		runErr = d.runFallbackTool(ctx, "home_text", map[string]any{"phrase": cmd.Text})
	case fallback.KindMusic:
		runErr = d.runFallbackTool(ctx, "music_control", map[string]any{"action": cmd.Action})
	case fallback.KindVolume:
		runErr = d.runFallbackTool(ctx, "volume_adjust", map[string]any{"delta": float64(cmd.Delta)})
	}
	key := fallback.ReplyKey(cmd, runErr, time.Now())
	d.log.Info("fallback answered", "turn", turnID, "text", text, "kind", cmd.Kind,
		"reply", key, "err", runErr, "latency", time.Since(start))
	if audio, err := d.srv.voice.PCM(key); err == nil {
		d.playPCM(ctx, audio)
	} else {
		d.log.Warn("fallback: no reply audio", "phrase", key, "err", err)
	}
	d.send(&models.Message{Type: models.TypeTurnComplete, TurnID: turnID})
	// The turn is over: without this the session stays "thinking" and every
	// wake word is dropped as if the speaker were still busy, so it goes deaf
	// after the first local answer.
	d.mu.Lock()
	d.awaiting = false
	d.mu.Unlock()
	d.srv.events.devicesChanged()
}

// runFallbackTool calls a plugin tool without a model in the middle.
func (d *deviceSession) runFallbackTool(ctx context.Context, name string, args map[string]any) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	res, ok := d.execute("", provider.ToolCall{ID: "fallback-" + name, Name: name, Args: args}, false)
	if !ok {
		return fmt.Errorf("fallback: %s не найден", name)
	}
	if res.Err != "" {
		return errors.New(res.Err)
	}
	return nil
}

// playPCM streams a pre-rendered reply at the pace of real speech: the device
// buffers a bounded amount, so dumping the whole phrase at once would clip it.
func (d *deviceSession) playPCM(ctx context.Context, pcm []byte) {
	const (
		chunk = 4800 // 100 ms at 24 kHz, 16-bit
		pause = 90 * time.Millisecond
	)
	for len(pcm) > 0 {
		n := chunk
		if n > len(pcm) {
			n = len(pcm)
		}
		if err := d.conn.SendAudio(ctx, pcm[:n]); err != nil {
			d.log.Warn("fallback: send reply", "err", err)
			return
		}
		pcm = pcm[n:]
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return
		}
	}
}
