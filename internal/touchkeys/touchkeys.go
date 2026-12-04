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

// Package touchkeys handles the speaker's touch panel (Hynitron CSK05T):
//
//	VOL+ / VOL-     volume, auto-repeat while held, level shown on the display
//	centre, short   activate the assistant
//	centre, long    Bluetooth pairing (bt-pair)
//	PROG1           next track
//	MICMUTE         mute the microphone
//
// [Panel] is a [wakeword.Detector], so the centre key activates the agent
// exactly like a wake word.
package touchkeys

import (
	"context"
	"log/slog"
	"strconv"
	"time"

	"github.com/yawaflua/marusya-gemini/internal/audio"
	"github.com/yawaflua/marusya-gemini/internal/controller"
	"github.com/yawaflua/marusya-gemini/internal/evdev"
	"github.com/yawaflua/marusya-gemini/internal/wakeword"
)

// DefaultDeviceName is the input device name of the touch controller.
const DefaultDeviceName = "Hynitron CSK05T"

// Linux key codes used by the panel.
const (
	KeyVolumeDown = 114
	KeyVolumeUp   = 115
	KeyProg1      = 148
	KeyMicMute    = 248
	KeyVoice      = 582
)

// Config configures a [Panel].
type Config struct {
	// Device is the evdev node; empty looks it up by Name.
	Device string
	Name   string

	CenterKey, NextKey, MicKey, VolumeUpKey, VolumeDownKey uint16

	// VolumeStep is the change per press, per cent.
	VolumeStep int
	// LongPress is how long the centre key must be held to start listening.
	LongPress time.Duration
	// PairHold is how long the microphone key must be held for Bluetooth
	// pairing. The centre key used to own this gesture, but a tap has to stay
	// snappy for play/pause.
	PairHold time.Duration
	// RepeatDelay and RepeatInterval control volume auto-repeat.
	RepeatDelay, RepeatInterval time.Duration
	// PairTimeout is passed to [controller.Bluetooth.Pair].
	PairTimeout time.Duration
}

// DefaultConfig returns the VK Capsula Mini layout.
func DefaultConfig() Config {
	return Config{
		Name:           DefaultDeviceName,
		CenterKey:      KeyVoice,
		NextKey:        KeyProg1,
		MicKey:         KeyMicMute,
		VolumeUpKey:    KeyVolumeUp,
		VolumeDownKey:  KeyVolumeDown,
		VolumeStep:     5,
		LongPress:      1500 * time.Millisecond,
		PairHold:       5 * time.Second,
		RepeatDelay:    400 * time.Millisecond,
		RepeatInterval: 150 * time.Millisecond,
		PairTimeout:    2 * time.Minute,
	}
}

// KeyName returns the name of a key of the panel: "voice", "next", "mic",
// "volume_up", "volume_down", or "key_<code>" for any other key.
func (c Config) KeyName(code uint16) string {
	switch code {
	case c.CenterKey:
		return "voice"
	case c.NextKey:
		return "next"
	case c.MicKey:
		return "mic"
	case c.VolumeUpKey:
		return "volume_up"
	case c.VolumeDownKey:
		return "volume_down"
	}
	return "key_" + strconv.Itoa(int(code))
}

// Overlayer shows short feedback, e.g. the volume level.
type Overlayer interface {
	Overlay(text string, hold time.Duration)
}

type nopOverlay struct{}

func (nopOverlay) Overlay(string, time.Duration) {}

// Panel reads the touch keys and performs their actions.
type Panel struct {
	Config     Config
	Dispatcher *controller.Dispatcher
	// Display shows feedback; optional.
	Display Overlayer
	// OnMicMute is called when the microphone is muted or unmuted.
	OnMicMute func(muted bool)
	// OnSound plays short feedback for the keys that have no sound of their
	// own: the microphone key and the volume keys. The centre key already has
	// an earcon when the assistant starts listening.
	OnSound func(audio.Earcon)
	// Busy reports that the assistant is talking (or listening): then the
	// volume keys change the level silently, because a click covers the reply
	// the user is trying to hear.
	Busy func() bool
	// OnKey, if set, is called for every press and release with the key
	// name (see [Config.KeyName]), before the key's own action.
	OnKey  func(name string, code uint16, pressed bool)
	Logger *slog.Logger

	muted bool
	// lastActivate is when the centre key last woke the assistant, for the
	// debounce in [Panel.activate].
	lastActivate time.Time
}

var _ wakeword.Detector = (*Panel)(nil)

// WantsAudio implements [wakeword.Detector].
func (p *Panel) WantsAudio() bool { return false }

// Run implements [wakeword.Detector].
func (p *Panel) Run(ctx context.Context, _ <-chan []byte, out chan<- wakeword.Detection) error {
	if p.Display == nil {
		p.Display = nopOverlay{}
	}
	if p.Logger == nil {
		p.Logger = slog.Default()
	}
	dev := p.Config.Device
	if dev == "" {
		var err error
		if dev, err = evdev.FindByName(p.Config.Name); err != nil {
			return err
		}
	}
	p.Logger.Info("touch keys enabled", "device", dev)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	events := make(chan evdev.KeyEvent, 16)
	errc := make(chan error, 1)
	go func() { errc <- evdev.ReadKeys(ctx, dev, events) }()

	var (
		holdT    *time.Timer
		holdC    <-chan time.Time
		holdHit  bool
		center   bool // the centre key is down right now
		centerAt time.Time
		chord    bool // this centre press was used by a chord
		micHeld  *time.Timer
		micC     <-chan time.Time
		micPair  bool // the microphone key was held for pairing
		volDown  bool // a volume key is down right now
		volCode  uint16
		volAt    time.Time
		volStep  int
		repT     *time.Timer
		repC     <-chan time.Time
		repD     int
	)
	stopRepeat := func() {
		if repT != nil {
			repT.Stop()
		}
		repC, repD = nil, 0
	}
	stopHold := func() {
		if holdT != nil {
			holdT.Stop()
		}
		holdC = nil
	}
	stopMic := func() {
		if micHeld != nil {
			micHeld.Stop()
		}
		micC = nil
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-errc:
			return err

		case <-repC:
			// Holding a volume key must not turn into a machine gun: the
			// feedback sound belongs to the first press only.
			p.adjustVolume(ctx, repD, false)
			repT = time.NewTimer(p.Config.RepeatInterval)
			repC = repT.C

		case <-holdC:
			// Held down: talk. Pairing moved to a long press of the
			// microphone key, so a tap can act without any delay.
			holdC, holdHit = nil, true
			p.activate(out)

		case <-micC:
			micC, micPair = nil, true
			p.pair()

		case ev := <-events:
			if ev.Value == evdev.KeyRepeat {
				continue // the kernel's repeat is replaced by ours
			}
			pressed := ev.Value == evdev.KeyPress
			if p.OnKey != nil {
				p.OnKey(p.Config.KeyName(ev.Code), ev.Code, pressed)
			}
			switch ev.Code {
			case p.Config.VolumeUpKey, p.Config.VolumeDownKey:
				if !pressed {
					if volDown && ev.Code == volCode {
						volDown = false
					}
					stopRepeat()
					continue
				}
				step := p.Config.VolumeStep
				if ev.Code == p.Config.VolumeDownKey {
					step = -step
				}
				if volDown && ev.Code != volCode && time.Since(volAt) < 300*time.Millisecond {
					// Both volume keys together: clear the queue. The first key
					// already stepped the volume, so take that step back.
					p.adjustVolume(ctx, -volStep, false)
					volDown = false
					stopRepeat()
					p.press(out, "queue_clear")
					continue
				}
				stopRepeat()
				if center && !holdHit {
					// The centre key is held: this is a track change, not a
					// volume step. Cancel the hold so it does not start
					// listening in the middle of a skip.
					chord = true
					stopHold()
					if ev.Code == p.Config.VolumeUpKey {
						p.press(out, "media_next")
					} else {
						p.press(out, "media_previous")
					}
					continue
				}
				volDown, volCode, volAt, volStep = true, ev.Code, time.Now(), step
				repD = step
				p.adjustVolume(ctx, repD, true)
				repT = time.NewTimer(p.Config.RepeatDelay)
				repC = repT.C

			case p.Config.CenterKey:
				if pressed {
					center, chord, holdHit = true, false, false
					centerAt = time.Now()
					holdT = time.NewTimer(p.Config.LongPress)
					holdC = holdT.C
					continue
				}
				center = false
				stopHold()
				held := time.Since(centerAt)
				p.Logger.Info("touch key: centre released", "held", held.Round(time.Millisecond),
					"hold", holdHit, "chord", chord)
				if holdHit || chord {
					continue
				}

				// Act on release right away: a media button that answers a
				// third of a second later reads as "did not work".
				p.press(out, "media_toggle")

			case p.Config.NextKey:
				if pressed {
					p.press(out, "media_next")
				}

			case p.Config.MicKey:
				if pressed {
					micPair = false
					micHeld = time.NewTimer(p.Config.PairHold)
					micC = micHeld.C
					continue
				}
				stopMic()
				if !micPair {
					p.toggleMic()
				}
			}
		}
	}
}

func (p *Panel) activate(out chan<- wakeword.Detection) {
	if p.muted {
		p.Display.Overlay("OFF", 800*time.Millisecond)
		return
	}
	// One tap often reaches us twice: the panel reports the key again right
	// after, and the second activation cancelled the listening that had just
	// started. A short window keeps a single press single.
	now := time.Now()
	if now.Sub(p.lastActivate) < 400*time.Millisecond {
		return
	}
	p.lastActivate = now
	select {
	case out <- wakeword.Detection{Source: "touch", At: time.Now()}:
	default:
	}
}

func (p *Panel) adjustVolume(ctx context.Context, delta int, feedback bool) {
	v := p.Dispatcher.Volume
	if v == nil {
		return
	}
	st, err := v.Get(ctx)
	if err == nil {
		level := max(0, min(100, st.Level+delta))
		if err = v.Set(ctx, level); err == nil {
			p.Display.Overlay(strconv.Itoa(level), 1500*time.Millisecond)
			// While the assistant speaks the click would land on top of her
			// voice: the level changes, the sound stays out of the way.
			if feedback && (p.Busy == nil || !p.Busy()) {
				p.sound(audio.EarconVolume)
			}
			return
		}
	}
	p.Logger.Warn("touch keys: volume", "err", err)
	p.Display.Overlay("Err", time.Second)
}

func (p *Panel) pair() {
	bt := p.Dispatcher.Bluetooth
	if bt == nil {
		return
	}
	p.Display.Overlay("bt", 2*time.Second)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := bt.Pair(ctx, p.Config.PairTimeout); err != nil {
			p.Logger.Warn("touch keys: bluetooth pairing", "err", err)
			p.Display.Overlay("Err", 1500*time.Millisecond)
		}
	}()
}

// press reports a tap of the centre key. What it means depends on the media
// queue, which lives in a plugin, so the server routes it.
func (p *Panel) press(out chan<- wakeword.Detection, action string) {
	p.Logger.Info("touch key: tap", "action", action)
	select {
	case out <- wakeword.Detection{Source: "touch-key", Keyword: action, At: time.Now()}:
	default:
	}
}

func (p *Panel) toggleMic() {
	p.muted = !p.muted
	// No text on the display: the LED ring and the face show the state, and the
	// sound says which way the key went.
	if p.OnMicMute != nil {
		p.OnMicMute(p.muted)
	}
	if p.muted {
		p.sound(audio.EarconMute)
	} else {
		p.sound(audio.EarconUnmute)
	}
}

// sound plays feedback if anyone listens.
func (p *Panel) sound(e audio.Earcon) {
	if p.OnSound != nil {
		p.OnSound(e)
	}
}
