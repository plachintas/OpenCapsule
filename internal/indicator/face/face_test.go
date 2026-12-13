// Copyright 2026 The Marusya-Gemini Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package face

import (
	"fmt"
	"log/slog"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yawaflua/marusya-gemini/internal/indicator"
	"github.com/yawaflua/marusya-gemini/internal/models"
)

type fakePanel struct {
	mu  sync.Mutex
	log []string
}

func (p *fakePanel) Show(d [4]byte, nose bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.log = append(p.log, fmt.Sprintf("%02x%02x%02x%02x/%v", d[0], d[1], d[2], d[3], nose))
	return nil
}

func (p *fakePanel) Text(s string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.log = append(p.log, "text:"+s)
	return nil
}

func (p *fakePanel) Off() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.log = append(p.log, "off")
}

func (p *fakePanel) Colon(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.log = append(p.log, fmt.Sprintf("colon:%v", on))
}

func (p *fakePanel) last() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.log[len(p.log)-1]
}

func (p *fakePanel) all() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.log)
}

// TestIdleClock covers the idle mode the owner asked for: the panel shows the
// time, the colon dots blink once a second, and the clock steps aside as soon
// as the assistant is in a conversation.
func TestIdleClock(t *testing.T) {
	p := &fakePanel{}
	at := time.Date(2026, 11, 29, 10, 42, 0, 0, time.UTC) // even second
	f := &Face{r: p, log: slog.New(slog.DiscardHandler), ch: make(chan msg, 8),
		state: indicator.Idle, now: func() time.Time { return at }}

	if !f.showClock() {
		t.Fatal("idle without overrides must show the clock")
	}
	if got, want := p.all()[0], "text:1042"; got != want {
		t.Errorf("clock text = %q, want %q", got, want)
	}
	if got, want := p.last(), "colon:true"; got != want {
		t.Errorf("colon on an even second = %q, want %q", got, want)
	}

	// Half a second later the dots go out — that is the blink: on, off,
	// on, off, one full cycle a second.
	at = at.Add(clockBlink)
	f.now = func() time.Time { return at }
	f.showClock()
	if got, want := p.last(), "colon:false"; got != want {
		t.Errorf("colon on an odd second = %q, want %q", got, want)
	}

	// Eyes belong to a conversation, not to the clock.
	for _, st := range []indicator.State{indicator.Listening, indicator.Thinking, indicator.Speaking} {
		f.state = st
		if f.showClock() {
			t.Errorf("state %v must not show the clock", st)
		}
	}

	// A manual override (text, off) owns the panel.
	f.state = indicator.Idle
	f.manual = &override{mode: "text", text: "HI", until: at.Add(time.Hour)}
	if f.showClock() {
		t.Error("a text override must keep the clock away")
	}
}

// TestHoldAfterEvent covers the owner's rule: a change — the microphone key,
// the room light — shows its face for a couple of seconds, then the clock
// comes back. Neither darkness nor a muted microphone hides the clock for good.
func TestHoldAfterEvent(t *testing.T) {
	at := time.Date(2026, 11, 29, 10, 42, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		apply func(f *Face)
		want  string
	}{
		{"muted", func(f *Face) { v := true; f.apply(msg{muted: &v}) }, "40000040/true"},
		{"dark", func(f *Face) { v := 0.0; f.apply(msg{lux: &v}) }, "40000040/true"},
		{"unmuted", func(f *Face) { f.muted = true; v := false; f.apply(msg{muted: &v}) }, "63000063/true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &fakePanel{}
			f := &Face{r: p, log: slog.New(slog.DiscardHandler), ch: make(chan msg, 8),
				rnd: rand.New(rand.NewSource(1)), state: indicator.Idle,
				now: func() time.Time { return at }}
			tc.apply(f)
			if f.hold == nil {
				t.Fatal("the change was not acknowledged with a face")
			}
			f.holdUntil = at.Add(50 * time.Millisecond)
			if !f.showHold() {
				t.Fatal("the face was not drawn")
			}
			if got := p.last(); got != tc.want {
				t.Errorf("hold frame = %q, want %q", got, tc.want)
			}
			at = at.Add(time.Second)
			if f.showHold() {
				t.Error("the face stayed instead of giving way to the clock")
			}
			if !f.showClock() {
				t.Error("showClock did not take the panel")
			}
			if want := "text:" + at.Format("1504"); !slices.Contains(p.all(), want) {
				t.Errorf("panel did not return to the clock: %v", p.all())
			}
		})
	}
}

func TestWideEyes(t *testing.T) {
	f := neutral(0)
	if f.Digits[1] != 0 || f.Digits[2] != 0 || f.Digits[0] == 0 || f.Digits[3] == 0 || !f.Nose {
		t.Errorf("neutral face = %v, want eyes on the outer digits with the nose", f)
	}
}

func TestStatesAndOverlay(t *testing.T) {
	p := &fakePanel{}
	f := newFace(p, nil, 100*time.Millisecond)
	defer f.Close()
	wait := func() { time.Sleep(40 * time.Millisecond) }

	wait()
	if !showsClock(p) { // idle is a clock now
		t.Errorf("idle: %v, want the clock", p.all())
	}
	f.Show(indicator.Listening)
	wait()
	if got, want := p.last(), "3f00003f/true"; got != want { // big round eyes
		t.Errorf("listening: %s, want %s", got, want)
	}
	f.Overlay("42", 50*time.Millisecond)
	wait()
	if got := p.last(); got != "text:42" {
		t.Errorf("overlay: %s, want text:42", got)
	}
	time.Sleep(60 * time.Millisecond)
	if got, want := p.last(), "3f00003f/true"; got != want {
		t.Errorf("after overlay: %s, want listening face %s", got, want)
	}
	f.Show(indicator.Error)
	wait()
	if got, want := p.last(), "54000054/true"; got != want { // sad
		t.Errorf("error: %s, want %s", got, want)
	}
	time.Sleep(120 * time.Millisecond)
	if !showsClock(p) {
		t.Errorf("error should revert to the idle clock, got %s", strings.Join(p.all(), " "))
	}
}

type dimPanel struct {
	fakePanel
	mu  sync.Mutex
	pct []int
}

func (p *dimPanel) SetBrightness(pct int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pct = append(p.pct, pct)
	return nil
}

// showsClock reports whether the panel drew the idle clock for the current
// minute. Idle is a clock now, not a face, so the old neutral-face assertions
// read this instead.
func showsClock(p interface{ all() []string }) bool {
	return slices.Contains(p.all(), "text:"+time.Now().Format("1504"))
}

func TestAmbient(t *testing.T) {
	for lux, want := range map[float64]int{0: 1, 0.05: 1, 0.2: 12, 10: 41, 100: 70, 5000: 100} {
		if got := BrightnessFor(lux); got != want {
			t.Errorf("BrightnessFor(%v) = %d, want %d", lux, got, want)
		}
	}

	p := &dimPanel{}
	f := newFace(p, nil, time.Second)
	defer f.Close()
	f.SetAmbient(0)
	time.Sleep(50 * time.Millisecond)
	// The sleeping face is an acknowledgement of the light going out; the
	// clock then keeps running (dimmed, the brightness follows the sensor).
	if !slices.Contains(p.all(), "40000040/true") {
		t.Errorf("dark: no sleeping face in %v", p.all())
	}
	// Brightness follows the light once three readings in a row agree on it.
	f.SetAmbient(0.05) // same mode, no restart, same brightness bucket
	time.Sleep(20 * time.Millisecond)
	f.SetAmbient(0.05)
	time.Sleep(20 * time.Millisecond)
	f.SetAmbient(200)
	time.Sleep(20 * time.Millisecond)
	f.SetAmbient(200)
	time.Sleep(20 * time.Millisecond)
	f.SetAmbient(200)
	time.Sleep(50 * time.Millisecond)
	if !showsClock(&p.fakePanel) {
		t.Errorf("light: %v, want the idle clock", p.all())
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if want := []int{1, 79}; !slices.Equal(p.pct, want) {
		t.Errorf("brightness = %v, want %v", p.pct, want)
	}
}

// TestBrightnessNoise pins the reason for the confirmation count: the sensor
// reads one count in a dark room, so a single reading can mean a doubling of
// the light, and acting on it made the clock jump between steps.
func TestBrightnessNoise(t *testing.T) {
	p := &dimPanel{}
	f := newFace(p, nil, time.Second)
	defer f.Close()
	read := func(lux float64) {
		f.SetAmbient(lux)
		time.Sleep(25 * time.Millisecond)
	}
	read(200)
	read(200)
	read(200)
	p.mu.Lock()
	got := slices.Clone(p.pct)
	p.mu.Unlock()
	if want := []int{79}; !slices.Equal(got, want) {
		t.Fatalf("after three bright readings brightness = %v, want %v", got, want)
	}

	// A lone dark sample, and a flicker that comes back at once, change nothing.
	read(0.05)
	read(200)
	read(0.05)
	read(200)
	p.mu.Lock()
	got = slices.Clone(p.pct)
	p.mu.Unlock()
	if len(got) != 1 {
		t.Errorf("brightness followed sensor noise: %v", got)
	}

	// Three readings that agree do move it.
	read(0.05)
	read(0.05)
	read(0.05)
	p.mu.Lock()
	got = slices.Clone(p.pct)
	p.mu.Unlock()
	if want := []int{79, 1}; !slices.Equal(got, want) {
		t.Errorf("after a stable dark reading brightness = %v, want %v", got, want)
	}
}

// panelBrightness returns the brightness values the panel was asked for.
func panelBrightness(p *dimPanel) []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.pct)
}

// TestBrightnessRamp pins the reason for the step limit: at the bottom of the
// curve every doubling of the light adds 30·log10(2) ≈ 9 points, so a morning
// that goes from a dim room to a bright one would land as one visible jump.
func TestBrightnessRamp(t *testing.T) {
	p := &dimPanel{}
	f := newFace(p, nil, time.Second)
	defer f.Close()
	read := func(lux float64) {
		f.SetAmbient(lux)
		time.Sleep(20 * time.Millisecond)
	}
	read(0.2)
	read(0.2)
	read(0.2)
	if got := panelBrightness(p); !slices.Equal(got, []int{12}) {
		t.Fatalf("dim start brightness = %v, want [12]", got)
	}

	// 5 lux asks for 33: the panel walks there in small steps.
	for i := 0; i < 30; i++ {
		read(5)
	}
	got := panelBrightness(p)
	if len(got) < 2 {
		t.Fatalf("brightness = %v, want a walk of several steps", got)
	}
	for i := 1; i < len(got); i++ {
		if d := got[i] - got[i-1]; d > brightnessRamp {
			t.Errorf("step %d -> %d is %d points, want at most %d", got[i-1], got[i], d, brightnessRamp)
		}
	}
	if last, want := got[len(got)-1], BrightnessFor(5); abs(last-want) >= brightnessStep {
		t.Errorf("final brightness = %d, want about %d", last, want)
	}
}

func TestOverride(t *testing.T) {
	p := &dimPanel{}
	f := newFace(p, nil, time.Second)
	defer f.Close()
	wait := func() { time.Sleep(40 * time.Millisecond) }
	f.SetAmbient(200)
	wait()
	f.SetAmbient(200)
	wait()
	f.SetAmbient(200) // three readings agree, so the sensor brightness is applied
	wait()

	if _, err := f.Override(models.DisplayRequest{Mode: "text", Text: "Привет"}); err == nil {
		t.Error("Cyrillic text must be rejected")
	}
	if _, err := f.Override(models.DisplayRequest{Text: "hello"}); err == nil {
		t.Error("text longer than 4 characters must be rejected")
	}
	if _, err := f.Override(models.DisplayRequest{Text: "HI", Brightness: 30, Hold: time.Second}); err != nil {
		t.Fatal(err)
	}
	wait()
	if got := p.last(); got != "text:HI" {
		t.Errorf("text override: %s, want text:HI", got)
	}
	f.Show(indicator.Listening)
	wait()
	if got, want := p.last(), "3f00003f/true"; got != want {
		t.Errorf("listening over the override: %s, want %s", got, want)
	}
	f.Show(indicator.Idle)
	wait()
	if got := p.last(); got != "text:HI" {
		t.Errorf("back to the override: %s, want text:HI", got)
	}
	time.Sleep(time.Second)
	if !showsClock(p) {
		t.Errorf("after expiry: want the idle clock, got %s", strings.Join(p.all(), " "))
	}
	p.mu.Lock()
	if want := []int{79, 30, 79}; !slices.Equal(p.pct, want) {
		t.Errorf("brightness = %v, want %v (sensor, override, sensor again)", p.pct, want)
	}
	p.mu.Unlock()

	f.Override(models.DisplayRequest{Mode: "sleep"})
	wait()
	if got, want := p.last(), "40000040/true"; got != want || !f.Asleep() {
		t.Errorf("forced sleep: %s asleep=%v, want %s", got, f.Asleep(), want)
	}
	f.SetAmbient(0)
	f.Override(models.DisplayRequest{Mode: "wake"})
	wait()
	if f.Asleep() || !showsClock(p) {
		t.Errorf("forced awake in the dark: asleep=%v log=%v, want the clock", f.Asleep(), p.all())
	}
	f.ResetOverride()
	wait()
	if !showsClock(p) {
		t.Errorf("reset in the dark: log=%v, want the clock", p.all())
	}

	f.Override(models.DisplayRequest{Mode: "clock"})
	wait()
	if !showsClock(p) {
		t.Errorf("clock override: want %s, got %s", "text:"+time.Now().Format("1504"), strings.Join(p.all(), " "))
	}
	f.Override(models.DisplayRequest{Mode: "off"})
	wait()
	if got, want := p.last(), "00000000/false"; got != want {
		t.Errorf("off: %s, want %s", got, want)
	}
}

func TestOverrideNotDimmable(t *testing.T) {
	f := newFace(&fakePanel{}, nil, time.Second)
	defer f.Close()
	if _, err := f.Override(models.DisplayRequest{Mode: "face", Brightness: 50}); err != ErrNotDimmable {
		t.Errorf("err = %v, want ErrNotDimmable", err)
	}
}
