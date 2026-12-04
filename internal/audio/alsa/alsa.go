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

// Package alsa implements [audio.Capturer] and [audio.Player] by driving the
// alsa-utils arecord/aplay binaries.
//
// Using the command line tools instead of libasound keeps the agent a static
// pure-Go binary (CGO_ENABLED=0), which makes cross-compiling for the
// speaker's arm64 SoC trivial.
package alsa

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yawaflua/marusya-gemini/internal/audio"
	"github.com/yawaflua/marusya-gemini/internal/models"
)

// Config configures the ALSA backend.
// Muter is an ALSA mixer control that can be switched off, e.g. a
// [github.com/yawaflua/marusya-gemini/internal/controller/amixer.Volume].
type Muter interface {
	SetMuted(ctx context.Context, muted bool) error
}

// muteIdleDelay is how long the amplifier stays on after the last stream ends.
// Earcons are tens of milliseconds long, so without the delay every click
// switched the mixer off under the music that was still playing.
const muteIdleDelay = time.Second

type Config struct {
	// CaptureDevice and PlaybackDevice are ALSA PCM names, e.g. "default",
	// "plughw:0,0" or a dsnoop/dmix device from asound.conf.
	CaptureDevice  string
	PlaybackDevice string
	// ArecordPath and AplayPath override the binaries' locations.
	ArecordPath string
	AplayPath   string
	// Mute silences the amplifier while nothing plays, and unmutes it before
	// the first sample: the speaker's amplifier hisses on digital silence.
	// nil disables it.
	Mute Muter
	// MuteIdle overrides how long the amplifier stays on after the last
	// stream ends. Defaults to [muteIdleDelay].
	MuteIdle time.Duration
	// FrameDuration is the size of captured frames. Defaults to 20 ms.
	FrameDuration time.Duration
	Logger        *slog.Logger
}

func (c *Config) setDefaults() {
	if c.CaptureDevice == "" {
		c.CaptureDevice = "default"
	}
	if c.PlaybackDevice == "" {
		c.PlaybackDevice = "default"
	}
	if c.ArecordPath == "" {
		c.ArecordPath = "arecord"
	}
	if c.AplayPath == "" {
		c.AplayPath = "aplay"
	}
	if c.FrameDuration == 0 {
		c.FrameDuration = 20 * time.Millisecond
	}
	if c.MuteIdle <= 0 {
		c.MuteIdle = muteIdleDelay
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
}

func formatArgs(dev string, f models.AudioFormat) []string {
	return []string{
		"-q", "-D", dev, "-t", "raw", "-f", "S16_LE",
		"-r", strconv.Itoa(f.SampleRateHertz), "-c", strconv.Itoa(f.Channels),
	}
}

// Capture records from an ALSA device.
type Capture struct {
	cfg    Config
	format models.AudioFormat
}

var _ audio.Capturer = (*Capture)(nil)

// NewCapture creates a capturer producing audio in format f.
func NewCapture(cfg Config, f models.AudioFormat) *Capture {
	cfg.setDefaults()
	return &Capture{cfg: cfg, format: f}
}

// Format implements [audio.Capturer].
func (c *Capture) Format() models.AudioFormat { return c.format }

// Run implements [audio.Capturer]. The recorder is restarted if it exits
// unexpectedly.
func (c *Capture) Run(ctx context.Context, out chan<- []byte) error {
	backoff := time.Second
	for {
		err := c.record(ctx, out)
		if ctx.Err() != nil {
			return nil
		}
		c.cfg.Logger.Error("capture stopped, restarting", "err", err, "in", backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, 30*time.Second)
	}
}

func (c *Capture) record(ctx context.Context, out chan<- []byte) error {
	cmd := exec.CommandContext(ctx, c.cfg.ArecordPath, formatArgs(c.cfg.CaptureDevice, c.format)...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", c.cfg.ArecordPath, err)
	}
	defer cmd.Wait()

	size := c.format.FrameSize(c.cfg.FrameDuration)
	for {
		frame := make([]byte, size)
		if _, err := io.ReadFull(stdout, frame); err != nil {
			cmd.Process.Kill()
			return fmt.Errorf("read capture: %w", err)
		}
		select {
		case out <- frame:
		default: // consumer is behind; drop the frame rather than stall ALSA
		}
	}
}

// Player plays to an ALSA device.
type Player struct {
	cfg  Config
	gate *muteGate
}

var _ audio.Player = (*Player)(nil)

// NewPlayer creates a player.
func NewPlayer(cfg Config) *Player {
	cfg.setDefaults()
	p := &Player{cfg: cfg}
	if cfg.Mute != nil {
		p.gate = newMuteGate(cfg.Mute, cfg.MuteIdle, cfg.Logger)
	}
	return p
}

// Open implements [audio.Player].
func (p *Player) Open(ctx context.Context, f models.AudioFormat) (audio.Stream, error) {
	release := func() {}
	if p.gate != nil {
		p.gate.acquire(ctx)
		release = p.gate.release
	}
	cmd := exec.Command(p.cfg.AplayPath, formatArgs(p.cfg.PlaybackDevice, f)...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		release()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		release()
		return nil, fmt.Errorf("start %s: %w", p.cfg.AplayPath, err)
	}
	s := &stream{cmd: cmd, stdin: stdin, queue: make(chan []byte, playbackQueue), done: make(chan struct{}), release: release, log: p.cfg.Logger}
	go s.loop()
	return s, nil
}

// muteGate owns the idle-mute control for every stream of one player.
//
// Each stream unmuted the amplifier when it opened and muted it again when it
// ended, regardless of the other streams: a short earcon (volume click, mute
// key, listen chime) finishing under a playing music stream switched the
// amplifier off, and the music went silent without stopping. The gate counts
// open streams and mutes only after the last one has been gone for the idle
// delay, which also keeps the amplifier from clicking between back-to-back
// sounds.
type muteGate struct {
	mu    sync.Mutex
	mute  Muter
	idle  time.Duration
	log   *slog.Logger
	open  int
	muted bool
	timer *time.Timer
}

func newMuteGate(m Muter, idle time.Duration, log *slog.Logger) *muteGate {
	if idle <= 0 {
		idle = muteIdleDelay
	}
	// The agent mutes the control before the first stream, so the gate starts
	// out muted and the first stream always unmutes. Assuming the worst costs
	// one harmless mixer write.
	return &muteGate{mute: m, idle: idle, log: log, muted: true}
}

// acquire reports a stream that is starting: it cancels the pending mute and
// unmutes the amplifier if it was muted.
func (g *muteGate) acquire(ctx context.Context) {
	g.mu.Lock()
	g.open++
	if g.timer != nil {
		g.timer.Stop()
		g.timer = nil
	}
	need := g.muted
	g.mu.Unlock()
	if need {
		g.set(ctx, false)
	}
}

// release reports a stream that ended. Once the last one is gone the amplifier
// is muted after the idle delay.
func (g *muteGate) release() {
	g.mu.Lock()
	if g.open > 0 {
		g.open--
	}
	if g.open > 0 || g.timer != nil {
		g.mu.Unlock()
		return
	}
	g.timer = time.AfterFunc(g.idle, g.quiet)
	g.mu.Unlock()
}

func (g *muteGate) quiet() {
	g.mu.Lock()
	g.timer = nil
	idle := g.open == 0
	g.mu.Unlock()
	if idle {
		g.set(context.Background(), true)
	}
}

func (g *muteGate) set(ctx context.Context, muted bool) {
	if err := g.mute.SetMuted(ctx, muted); err != nil {
		g.log.Debug("alsa: idle mute", "muted", muted, "err", err)
		return
	}
	g.mu.Lock()
	g.muted = muted
	g.mu.Unlock()
}

// playbackQueue bounds the buffered audio: a few seconds. A longer queue hid a
// dead aplay for minutes, because the writer kept filling it without a sound.
const playbackQueue = 64

// ErrOverflow is returned when the playback queue is full.
var ErrOverflow = errors.New("alsa: playback queue overflow")

// errStreamClosed is returned by Write after Drain or Abort.
var errStreamClosed = errors.New("alsa: stream closed")

type stream struct {
	cmd     *exec.Cmd
	release func()
	log     *slog.Logger
	stdin   io.WriteCloser
	queue   chan []byte
	done    chan struct{}
	err     error
	dead    atomic.Bool // the device is gone; writes fail from now on

	mu     sync.Mutex
	closed bool
}

func (s *stream) loop() {
	defer close(s.done)
	var werr error
	for b := range s.queue {
		if werr != nil {
			continue // discard the rest after a failure or abort
		}
		if _, werr = s.stdin.Write(b); werr != nil {
			// aplay died or lost the PCM: the producer must hear about it
			// right away instead of buffering minutes of silence.
			s.dead.Store(true)
		}
	}
	s.stdin.Close()
	err := s.cmd.Wait()
	s.err = errors.Join(werr, err)
	// This stream is done; the mute gate decides whether the amplifier may go
	// back to sleep or another stream is still using it.
	s.release()
}

func (s *stream) Write(pcm []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.dead.Load() {
		return errStreamClosed
	}
	select {
	case s.queue <- pcm:
		return nil
	default:
		return ErrOverflow
	}
}

func (s *stream) closeQueue() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.closed = true
	close(s.queue)
	return true
}

func (s *stream) Drain() error {
	s.closeQueue()
	<-s.done
	return s.err
}

func (s *stream) Abort() error {
	s.closeQueue()
	s.cmd.Process.Kill() // harmless if the process already exited
	<-s.done
	return nil
}
