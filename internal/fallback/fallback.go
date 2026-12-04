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

// Package fallback answers a turn when the model backend is unavailable.
//
// The utterance is decoded by the local wake service and matched against a
// fixed set of commands, and the reply is a pre-rendered phrase. It keeps the
// lights and the player usable when the cloud is out of quota, unreachable or
// broken, at the price of understanding only what it was taught.
package fallback

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/coder/websocket"
)

// Modes accepted by [State.SetMode].
const (
	// ModeOff never answers locally: a failed turn is reported to the device.
	ModeOff = "off"
	// ModeAuto answers locally for Window after a provider failure.
	ModeAuto = "auto"
	// ModeForce stays on until the operator switches it off.
	ModeForce = "force"
)

// DefaultWindow is how long an automatic fallback lives after a failure.
const DefaultWindow = 15 * time.Minute

// State decides whether turns are answered locally.
type State struct {
	mu     sync.Mutex
	mode   string
	window time.Duration
	until  time.Time
	reason string
}

// NewState returns a state in mode, with window as the length of an automatic
// activation.
func NewState(mode string, window time.Duration) (*State, error) {
	s := &State{window: window}
	if s.window <= 0 {
		s.window = DefaultWindow
	}
	if err := s.SetMode(mode); err != nil {
		return nil, err
	}
	return s, nil
}

// SetMode switches the mode; an empty mode means ModeAuto.
func (s *State) SetMode(mode string) error {
	mode = strings.TrimSpace(strings.ToLower(mode))
	if mode == "" {
		mode = ModeAuto
	}
	switch mode {
	case ModeOff, ModeAuto, ModeForce:
	default:
		return fmt.Errorf("fallback: unknown mode %q", mode)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if mode != s.mode {
		s.until, s.reason = time.Time{}, ""
	}
	s.mode = mode
	return nil
}

// Mode returns the configured mode.
func (s *State) Mode() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mode
}

// Active reports whether the next turn is answered locally.
func (s *State) Active() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeLocked(time.Now())
}

func (s *State) activeLocked(now time.Time) bool {
	switch s.mode {
	case ModeForce:
		return true
	case ModeAuto:
		return now.Before(s.until)
	default:
		return false
	}
}

// Until is when an automatic activation ends; zero for the other modes.
func (s *State) Until() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mode != ModeAuto {
		return time.Time{}
	}
	return s.until
}

// Reason explains the latest automatic activation.
func (s *State) Reason() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reason
}

// Fail arms the fallback after a provider error and reports whether turns are
// answered locally now. In ModeForce it only records the reason.
func (s *State) Fail(reason string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.reason = reason
	if s.mode == ModeAuto {
		s.until = now.Add(s.window)
	}
	return s.activeLocked(now)
}

// Recover ends an automatic activation: the provider answered again.
func (s *State) Recover() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.until, s.reason = time.Time{}, ""
}

// Status is the panel view of the state.
type Status struct {
	Mode   string `json:"mode"`
	Active bool   `json:"active"`
	// Until is set only while an automatic activation is running: a zero
	// time would serialize as year 1 and read as garbage in the panel.
	Until   *time.Time `json:"until,omitempty"`
	Reason  string     `json:"reason,omitempty"`
	WindowS int        `json:"window_seconds"`
}

// Status returns a snapshot for the panel.
func (s *State) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	st := Status{
		Mode:    s.mode,
		Active:  s.activeLocked(now),
		Reason:  s.reason,
		WindowS: int(s.window / time.Second),
	}
	if s.mode == ModeAuto && now.Before(s.until) {
		until := s.until
		st.Until = &until
	}
	return st
}

// Kind is what a fallback turn does.
type Kind string

// Kinds of fallback commands.
const (
	KindUnknown Kind = "unknown"
	KindHome    Kind = "home"
	KindMusic   Kind = "music"
	KindVolume  Kind = "volume"
	KindRetry   Kind = "retry"
	KindTime    Kind = "time"
)

// Command is a parsed utterance.
type Command struct {
	Kind Kind
	// Text is the phrase as heard; the home plugin parses it itself.
	Text   string
	Action string // music action: pause, resume, stop, next, previous
	Delta  int    // volume change, percent
}

// musicActions maps the stem of a word to the player action it asks for.
//
// Stems, not whole words: the recogniser happily returns "следующее",
// "следующая" or "остановил", and a closed list of forms misses exactly the
// short commands the fallback exists for. Order decides the winner when a
// phrase carries two: "предыдущий" wins over "верни".
var musicActions = []struct {
	action string
	stems  []string
}{
	{"previous", []string{"предыдущ", "назад", "верни"}},
	{"next", []string{"следующ", "дальше"}},
	{"resume", []string{"продолж", "играй", "возобнов"}},
	{"pause", []string{"пауз", "приостанов", "замри"}},
	{"stop", []string{"стоп", "останов", "хватит", "замолч"}},
}

// targets are words that make a phrase a home command. The home plugin does
// the real matching; this list only decides where to send the phrase.
var targets = []string{
	"свет", "светильник", "светильника", "светильнике", "лампа", "лампу", "лампы", "лампе",
	"люстра", "люстру", "люстры", "люстре", "подсветка", "подсветку", "подсветки", "кольцо",
	"кольца", "ночник", "ночника", "ночнике", "розетка", "розетку", "розетки", "розетке",
	"шторы", "штору", "штор", "занавес", "тюль", "кондиционер", "кондиционера", "пылесос",
	"пылесоса", "обогреватель", "увлажнитель", "телевизор", "вентилятор", "утюг", "зарядка",
	"ярче", "темнее", "теплее", "холоднее",
}

// Normalize lowercases text and drops everything that is not a letter, a digit
// or a space, so "Включи, светильник!" and "включи светильник" compare equal.
func Normalize(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	space := false
	for _, r := range strings.ToLower(strings.ReplaceAll(text, "ё", "е")) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			space = false
		case !space:
			b.WriteByte(' ')
			space = true
		}
	}
	return strings.TrimSpace(b.String())
}

// Parse turns an utterance into a command. Unknown phrases are reported as
// KindUnknown, never as an error: the caller only has to choose a reply.
func Parse(text string) Command {
	norm := Normalize(text)
	cmd := Command{Kind: KindUnknown, Text: strings.TrimSpace(text)}
	if norm == "" {
		return cmd
	}
	words := strings.Fields(norm)
	has := func(prefix string) bool {
		for _, w := range words {
			if strings.HasPrefix(w, prefix) {
				return true
			}
		}
		return false
	}

	// The operator's own switch comes first: "вернись в обычный режим" is
	// still a retry even though it names no device.
	if has("облак") || (has("обычн") && has("режим")) || (has("верни") && has("обычн")) {
		cmd.Kind = KindRetry
		return cmd
	}
	if strings.Contains(norm, "который час") || strings.Contains(norm, "сколько времени") ||
		norm == "время" {
		cmd.Kind = KindTime
		return cmd
	}
	// Music before home: "выключи музыку" names a player, not a lamp.
	if has("музык") && (has("выключ") || has("стоп") || has("останов") || has("тихо")) {
		cmd.Kind, cmd.Action = KindMusic, "stop"
		return cmd
	}
	if action, ok := parseMusic(words); ok {
		cmd.Kind, cmd.Action = KindMusic, action
		return cmd
	}
	if has("громче") || has("погромче") {
		cmd.Kind, cmd.Delta = KindVolume, 10
		return cmd
	}
	if has("тише") || has("потише") {
		cmd.Kind, cmd.Delta = KindVolume, -10
		return cmd
	}
	// A phrase like "turn off everything in the nursery" names no device: the
	// plugin handles the room, the phrase only has to reach it.
	if (has("все") || has("весь") || has("всю")) && (has("выключ") || has("включ") || has("погаси")) {
		cmd.Kind = KindHome
		return cmd
	}
	for _, w := range words {
		for _, t := range targets {
			if w == t || strings.HasPrefix(w, t) {
				cmd.Kind = KindHome
				return cmd
			}
		}
	}
	return cmd
}

// parseMusic reports the requested player action, if any.
func parseMusic(words []string) (string, bool) {
	for _, m := range musicActions {
		for _, w := range words {
			for _, stem := range m.stems {
				if strings.HasPrefix(w, stem) {
					return m.action, true
				}
			}
		}
	}
	return "", false
}

// Voice holds the pre-rendered replies: 16-bit mono PCM at the provider's
// output rate, one file per phrase.
type Voice struct {
	dir   string
	mu    sync.Mutex
	cache map[string][]byte
	// stamp is the modification time the cached audio was read at: phrases
	// get re-rendered with another voice, and a long-lived server must pick
	// the new file up without a restart.
	stamp map[string]time.Time
}

// NewVoice returns a voice reading from dir. A missing dir is not an error:
// the fallback then answers silently, which still keeps the house working.
func NewVoice(dir string) *Voice {
	return &Voice{dir: dir, cache: map[string][]byte{}, stamp: map[string]time.Time{}}
}

// Has reports whether a phrase exists.
func (v *Voice) Has(key string) bool {
	_, err := v.PCM(key)
	return err == nil
}

// PCM returns the audio of a phrase. Files are cached: they are a few seconds
// long and played over and over.
func (v *Voice) PCM(key string) ([]byte, error) {
	if v == nil || v.dir == "" {
		return nil, fmt.Errorf("fallback: no voice directory")
	}
	if strings.ContainsAny(key, "./\\") {
		return nil, fmt.Errorf("fallback: bad phrase %q", key)
	}
	path := filepath.Join(v.dir, key+".pcm")
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if pcm, ok := v.cache[key]; ok && v.stamp[key].Equal(info.ModTime()) {
		return pcm, nil
	}
	pcm, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("fallback: read %s: %w", path, err)
	}
	v.cache[key], v.stamp[key] = pcm, info.ModTime()
	return pcm, nil
}

// ReplyKey chooses the phrase for a finished command: the action that was
// asked for, or "failed" if the command did not run.
func ReplyKey(cmd Command, err error, now time.Time) string {
	if err != nil {
		return "failed"
	}
	switch cmd.Kind {
	case KindHome:
		norm := " " + Normalize(cmd.Text) + " "
		switch {
		case strings.Contains(norm, " выключ") || strings.Contains(norm, " погаси") ||
			strings.Contains(norm, " закрой") || strings.Contains(norm, " потуши"):
			return "off"
		case strings.Contains(norm, " приглуш") || strings.Contains(norm, " яркост") ||
			strings.Contains(norm, " ярче") || strings.Contains(norm, " темнее"):
			return "done"
		default:
			return "on"
		}
	case KindMusic:
		switch cmd.Action {
		case "pause":
			return "paused"
		case "resume":
			return "resumed"
		case "stop":
			return "stopped"
		case "next":
			return "next"
		case "previous":
			return "previous"
		}
	case KindVolume:
		if cmd.Delta > 0 {
			return "louder"
		}
		return "quieter"
	case KindTime:
		return fmt.Sprintf("hour_%02d", now.Hour())
	case KindRetry:
		return "retry"
	}
	return "unknown"
}

// Decode transcribes one utterance with the wake spotter running at url.
//
// The spotter already holds the Vosk model in memory; asking it beats loading
// a second copy on a 2 GB board. pcm is 16 kHz mono 16-bit, the format the
// device streams during a turn.
func Decode(ctx context.Context, url string, pcm []byte) (string, error) {
	if url == "" {
		return "", fmt.Errorf("fallback: no wake spotter configured")
	}
	if len(pcm) < 3200 {
		return "", fmt.Errorf("fallback: utterance is too short")
	}
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(dctx, url, nil)
	if err != nil {
		return "", fmt.Errorf("fallback: dial %s: %w", url, err)
	}
	defer ws.Close(websocket.StatusNormalClosure, "")

	write := func(b []byte, typ websocket.MessageType) error {
		ctx, cancel := context.WithTimeout(dctx, 5*time.Second)
		defer cancel()
		return ws.Write(ctx, typ, b)
	}
	if err := write([]byte(`{"mode":"decode","sample_rate":16000}`), websocket.MessageText); err != nil {
		return "", fmt.Errorf("fallback: configure: %w", err)
	}
	first, err := readReply(dctx, ws)
	if err != nil {
		return "", fmt.Errorf("fallback: configure: %w", err)
	}
	if !first.Ready {
		return "", fmt.Errorf("fallback: the spotter did not accept decode mode")
	}
	const chunk = 3200 // 100 ms at 16 kHz, 16-bit
	for len(pcm) > 0 {
		n := chunk
		if n > len(pcm) {
			n = len(pcm)
		}
		if err := write(pcm[:n], websocket.MessageBinary); err != nil {
			return "", fmt.Errorf("fallback: send audio: %w", err)
		}
		pcm = pcm[n:]
	}
	if err := write([]byte(`{"flush":true}`), websocket.MessageText); err != nil {
		return "", fmt.Errorf("fallback: flush: %w", err)
	}
	reply, err := readReply(dctx, ws)
	if err != nil {
		return "", fmt.Errorf("fallback: read text: %w", err)
	}
	return reply.Text, nil
}

// decodeReply is one answer of the spotter in decode mode.
type decodeReply struct {
	Ready bool   `json:"ready"`
	Text  string `json:"text"`
	Error string `json:"error"`
}

// readReply reads one JSON answer, skipping audio the spotter may still send.
func readReply(ctx context.Context, ws *websocket.Conn) (*decodeReply, error) {
	for i := 0; i < 8; i++ {
		typ, b, err := ws.Read(ctx)
		if err != nil {
			return nil, err
		}
		if typ != websocket.MessageText {
			continue
		}
		var r decodeReply
		if err := json.Unmarshal(b, &r); err != nil {
			return nil, err
		}
		if r.Error != "" {
			return nil, fmt.Errorf("fallback: %s", r.Error)
		}
		return &r, nil
	}
	return nil, fmt.Errorf("fallback: no answer")
}
