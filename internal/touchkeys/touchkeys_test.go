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
package touchkeys

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/yawaflua/marusya-gemini/internal/audio"
	"github.com/yawaflua/marusya-gemini/internal/controller"
	"github.com/yawaflua/marusya-gemini/internal/models"
	"github.com/yawaflua/marusya-gemini/internal/wakeword"
)

type fakeVolume struct {
	mu    sync.Mutex
	level int
}

func (v *fakeVolume) Get(context.Context) (models.VolumeState, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return models.VolumeState{Level: v.level}, nil
}

func (v *fakeVolume) Set(_ context.Context, l int) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.level = l
	return nil
}

func (v *fakeVolume) SetMuted(context.Context, bool) error { return nil }

type fakeBT struct{ paired chan struct{} }

func (b *fakeBT) Pair(context.Context, time.Duration) error { close(b.paired); return nil }
func (b *fakeBT) Connect(context.Context, string) error     { return nil }
func (b *fakeBT) Disconnect(context.Context, string) error  { return nil }
func (b *fakeBT) Devices(context.Context) ([]models.BluetoothDevice, error) {
	return nil, nil
}

type overlays struct {
	mu   sync.Mutex
	text []string
}

func (o *overlays) Overlay(s string, _ time.Duration) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.text = append(o.text, s)
}

func event(code uint16, value int32) []byte {
	b := make([]byte, 24)
	binary.LittleEndian.PutUint16(b[16:], 1) // EV_KEY
	binary.LittleEndian.PutUint16(b[18:], code)
	binary.LittleEndian.PutUint32(b[20:], uint32(value))
	return b
}

// TestVolumeSilentWhileBusy covers the case the owner asked for: while the
// assistant is answering, the volume keys change the level but stay silent,
// because a click on top of her voice makes the answer hard to hear.
func TestVolumeSilentWhileBusy(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "event0")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip("mkfifo:", err)
	}
	vol := &fakeVolume{level: 50}
	var (
		mu     sync.Mutex
		sounds []audio.Earcon
	)
	var busy atomic.Bool
	busy.Store(true)
	cfg := DefaultConfig()
	cfg.Device = fifo
	p := &Panel{
		Config:     cfg,
		Dispatcher: &controller.Dispatcher{Volume: vol, Bluetooth: &fakeBT{paired: make(chan struct{})}},
		Display:    &overlays{},
		OnSound: func(e audio.Earcon) {
			mu.Lock()
			sounds = append(sounds, e)
			mu.Unlock()
		},
		Busy: busy.Load,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx, nil, make(chan wakeword.Detection, 4))

	w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	send := func(code uint16, v int32) { w.Write(event(code, v)) }

	send(KeyVolumeUp, 1)
	send(KeyVolumeUp, 0)
	time.Sleep(100 * time.Millisecond)
	if lvl, _ := vol.Get(ctx); lvl.Level != 55 {
		t.Errorf("level while busy = %d, want 55", lvl.Level)
	}
	mu.Lock()
	if len(sounds) != 0 {
		t.Errorf("sounds while busy = %v, want none", sounds)
	}
	mu.Unlock()

	busy.Store(false)
	send(KeyVolumeUp, 1)
	send(KeyVolumeUp, 0)
	time.Sleep(100 * time.Millisecond)
	if lvl, _ := vol.Get(ctx); lvl.Level != 60 {
		t.Errorf("level when idle = %d, want 60", lvl.Level)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []audio.Earcon{audio.EarconVolume}; !slices.Equal(sounds, want) {
		t.Errorf("sounds when idle = %v, want %v", sounds, want)
	}
}

func TestPanel(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "event0")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip("mkfifo:", err)
	}
	vol := &fakeVolume{level: 50}
	bt := &fakeBT{paired: make(chan struct{})}
	ov := &overlays{}
	var (
		muted  atomic.Bool
		keysMu sync.Mutex
		keys   []string
		sounds []audio.Earcon
	)
	cfg := DefaultConfig()
	cfg.Device = fifo
	cfg.LongPress = 100 * time.Millisecond
	cfg.PairHold = 300 * time.Millisecond
	p := &Panel{
		Config:     cfg,
		Dispatcher: &controller.Dispatcher{Volume: vol, Bluetooth: bt},
		Display:    ov,
		OnMicMute:  func(m bool) { muted.Store(m) },
		OnSound: func(e audio.Earcon) {
			keysMu.Lock()
			sounds = append(sounds, e)
			keysMu.Unlock()
		},
		OnKey: func(name string, _ uint16, pressed bool) {
			if pressed {
				keysMu.Lock()
				keys = append(keys, name)
				keysMu.Unlock()
			}
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan wakeword.Detection, 4)
	go p.Run(ctx, nil, out)

	w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	send := func(code uint16, v int32) { w.Write(event(code, v)) }

	// A short centre press is a media button; the server routes it to the queue.
	send(KeyVoice, 1)
	send(KeyVoice, 0)
	select {
	case d := <-out:
		if d.Source != "touch-key" || d.Keyword != "media_toggle" {
			t.Errorf("detection = %q/%q, want touch-key/media_toggle", d.Source, d.Keyword)
		}
	case <-time.After(time.Second):
		t.Fatal("short press did not report a media button")
	}

	// Holding the centre key asks the assistant to listen.
	send(KeyVoice, 1)
	select {
	case d := <-out:
		if d.Source != "touch" {
			t.Errorf("long press source = %q, want touch", d.Source)
		}
	case <-time.After(time.Second):
		t.Fatal("long press did not activate the assistant")
	}
	send(KeyVoice, 0)

	// Centre held plus volume up skips the track and leaves the volume alone.
	send(KeyVoice, 1)
	send(KeyVolumeUp, 1)
	send(KeyVolumeUp, 0)
	send(KeyVoice, 0)
	select {
	case d := <-out:
		if d.Source != "touch-key" || d.Keyword != "media_next" {
			t.Errorf("chord = %q/%q, want touch-key/media_next", d.Source, d.Keyword)
		}
	case <-time.After(time.Second):
		t.Fatal("chord did not report the next track")
	}

	// Volume up by one step.
	send(KeyVolumeUp, 1)
	send(KeyVolumeUp, 0)

	// Mic mute by a tap.
	send(KeyMicMute, 1)
	send(KeyMicMute, 0)

	// Holding the microphone key pairs instead of muting.
	send(KeyMicMute, 1)
	select {
	case <-bt.paired:
	case <-time.After(2 * time.Second):
		t.Fatal("holding the microphone key did not start pairing")
	}
	send(KeyMicMute, 0)

	time.Sleep(100 * time.Millisecond)
	if lvl, _ := vol.Get(ctx); lvl.Level != 55 {
		t.Errorf("volume = %d, want 55", lvl.Level)
	}
	if !muted.Load() {
		t.Error("microphone should be muted")
	}
	if len(out) != 0 {
		t.Error("only the short press, the hold and the chord report a detection")
	}
	keysMu.Lock()
	if want := []string{"voice", "voice", "voice", "volume_up", "volume_up", "mic", "mic"}; !slices.Equal(keys, want) {
		t.Errorf("OnKey presses = %v, want %v", keys, want)
	}
	// The volume key and the mute key answer with tones; nothing else does.
	if want := []audio.Earcon{audio.EarconVolume, audio.EarconMute}; !slices.Equal(sounds, want) {
		t.Errorf("sounds = %v, want %v", sounds, want)
	}
	keysMu.Unlock()
	ov.mu.Lock()
	defer ov.mu.Unlock()
	// Muting shows no text: the ring and the face show it.
	if want := []string{"55", "bt"}; len(ov.text) != 2 || ov.text[0] != want[0] || ov.text[1] != want[1] {
		t.Errorf("overlays = %v, want %v", ov.text, want)
	}
}

// TestVolumeChordClearsQueue covers "«+» and «−» together": the queue is
// cleared instead of the volume being stepped twice.
func TestVolumeChordClearsQueue(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "event0")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip("mkfifo:", err)
	}
	vol := &fakeVolume{level: 50}
	cfg := DefaultConfig()
	cfg.Device = fifo
	p := &Panel{Config: cfg, Dispatcher: &controller.Dispatcher{Volume: vol}, Display: &overlays{}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan wakeword.Detection, 4)
	go p.Run(ctx, nil, out)

	w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	send := func(code uint16, v int32) { w.Write(event(code, v)) }

	send(KeyVolumeUp, 1)
	time.Sleep(30 * time.Millisecond)
	send(KeyVolumeDown, 1)
	send(KeyVolumeDown, 0)
	send(KeyVolumeUp, 0)

	select {
	case d := <-out:
		if d.Source != "touch-key" || d.Keyword != "queue_clear" {
			t.Fatalf("detection = %q/%q, want touch-key/queue_clear", d.Source, d.Keyword)
		}
	case <-time.After(time.Second):
		t.Fatal("the chord did not report a queue clear")
	}
	time.Sleep(50 * time.Millisecond)
	if lvl, _ := vol.Get(ctx); lvl.Level != 50 {
		t.Fatalf("volume = %d, want 50: the chord must not change it", lvl.Level)
	}
}
