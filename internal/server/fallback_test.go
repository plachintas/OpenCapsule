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
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/yawaflua/marusya-gemini/internal/models"
	"github.com/yawaflua/marusya-gemini/internal/provider"
)

// downProvider fails every connection, like a model backend out of quota.
type downProvider struct{ connects int }

func (p *downProvider) Name() string                     { return "down" }
func (p *downProvider) OutputFormat() models.AudioFormat { return models.DefaultOutputFormat }
func (p *downProvider) Connect(context.Context, provider.SessionOptions) (provider.Session, error) {
	p.connects++
	return nil, errors.New("websocket: close 1011: You exceeded your current quota")
}

// decodeSpotter answers decode requests with text.
func decodeSpotter(t *testing.T, text string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close(websocket.StatusNormalClosure, "")
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		for {
			typ, b, err := c.Read(ctx)
			if err != nil {
				return
			}
			if typ != websocket.MessageText {
				continue // the utterance itself
			}
			switch {
			case strings.Contains(string(b), "flush"):
				msg, _ := json.Marshal(map[string]string{"text": text})
				if err := c.Write(ctx, websocket.MessageText, msg); err != nil {
					return
				}
			case strings.Contains(string(b), "decode"):
				if err := c.Write(ctx, websocket.MessageText, []byte(`{"ready":true,"mode":"decode"}`)); err != nil {
					return
				}
			}
		}
	}))
}

// TestFallbackAnswersWithoutProvider checks that a turn is answered locally
// when the model cannot be reached: the device gets a completed turn instead
// of the error it used to see.
func TestFallbackAnswersWithoutProvider(t *testing.T) {
	spot := decodeSpotter(t, "включи светильник")
	defer spot.Close()
	p := &downProvider{}
	s := New(Config{
		Provider:     p,
		Logger:       slog.New(slog.DiscardHandler),
		WakeURL:      "ws" + strings.TrimPrefix(spot.URL, "http"),
		FallbackMode: "auto",
	})
	srv := httptest.NewServer(s)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, ready, err := dialDevice(t, ctx, srv.URL, "", &models.Hello{DeviceID: "d"})
	if err != nil || ready.Type != models.TypeReady {
		t.Fatalf("connect: %+v %v", ready, err)
	}
	if err := conn.Send(ctx, &models.Message{Type: models.TypeTurnStart, TurnID: "t1"}); err != nil {
		t.Fatal(err)
	}
	if err := conn.SendAudio(ctx, make([]byte, 6400)); err != nil {
		t.Fatal(err)
	}
	if err := conn.Send(ctx, &models.Message{Type: models.TypeTurnEnd, TurnID: "t1"}); err != nil {
		t.Fatal(err)
	}

	for {
		f, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("no turn_complete: %v", err)
		}
		if f.Message == nil {
			continue
		}
		if f.Message.Type == models.TypeError {
			t.Fatalf("the turn was reported as an error instead of being answered locally: %+v", f.Message.Error)
		}
		if f.Message.Type == models.TypeTurnComplete && f.Message.TurnID == "t1" {
			break
		}
	}
	if !s.fb.Active() {
		t.Error("a provider failure must arm the automatic fallback")
	}
	// The answered turn must leave the session idle: a session stuck in
	// "thinking" drops every wake word, and the speaker goes deaf after the
	// first local answer.
	for _, d := range s.sessions() {
		if st := d.info().State; st != "idle" {
			t.Errorf("after a local answer the session is %q, want idle", st)
		}
	}
}

// TestFallbackOffReportsError checks the switch: with the fallback off the
// device is told the model is unavailable, as before.
func TestFallbackOffReportsError(t *testing.T) {
	s := New(Config{Provider: &downProvider{}, Logger: slog.New(slog.DiscardHandler), FallbackMode: "off"})
	srv := httptest.NewServer(s)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, ready, err := dialDevice(t, ctx, srv.URL, "", &models.Hello{DeviceID: "d"})
	if err != nil || ready.Type != models.TypeReady {
		t.Fatalf("connect: %+v %v", ready, err)
	}
	if err := conn.Send(ctx, &models.Message{Type: models.TypeTurnStart, TurnID: "t1"}); err != nil {
		t.Fatal(err)
	}
	sawError := false
	for !sawError {
		f, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("no turn_complete: %v", err)
		}
		if f.Message != nil && f.Message.Type == models.TypeError &&
			f.Message.Error != nil && f.Message.Error.Code == models.ErrorCodeUnavailable {
			sawError = true
		}
	}
	if s.fb.Active() {
		t.Error("mode off must never arm the fallback")
	}
}
