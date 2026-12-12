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

// Package light reads an ambient light sensor through the Linux IIO
// subsystem, e.g. the BH1730 of the VK Capsula Mini.
package light

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Sensor is an IIO illuminance sensor.
type Sensor struct {
	dir string
}

// Find returns the first IIO device that reports illuminance.
func Find() (*Sensor, error) {
	devs, _ := filepath.Glob("/sys/bus/iio/devices/iio:device*")
	for _, d := range devs {
		if s := Open(d); s.supported() {
			return s, nil
		}
	}
	return nil, errors.New("light: no IIO illuminance sensor found")
}

// Open uses the IIO device directory dir.
func Open(dir string) *Sensor { return &Sensor{dir: dir} }

// Dir returns the device directory.
func (s *Sensor) Dir() string { return s.dir }

// Name returns the driver name, e.g. "bh1730".
func (s *Sensor) Name() string { return strings.TrimSpace(s.read("name")) }

func (s *Sensor) read(name string) string {
	b, err := os.ReadFile(filepath.Join(s.dir, name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (s *Sensor) supported() bool {
	return s.read("in_illuminance_input") != "" || s.read("in_illuminance_raw") != ""
}

// Auto-gain: the raw channel is 16 bits wide, which covers neither a dim room
// nor a sunny one, and at the lowest gain a dark room sits on the first count
// or two — one count of noise then reads as a doubling of the light and makes
// anything driven by the reading jump. The sensor is switched to a higher gain
// in the dark and back in the light; the driver recomputes lux for the gain, so
// Lux keeps returning lux.
const (
	gainDark  = 64 // a dim room: about 1/64 lux per count
	gainLight = 1
	// dimBelow is the clear-channel count that switches the higher gain in:
	// at gain 1 it reads about 14 lux, the upper end of a dim room.
	dimBelow = 32
	// brightAbove is the count at which gain 64 is one step from clipping.
	brightAbove = 40000
)

// autoGain switches the gain for the next reading. Sensors without the gain
// attribute or without a raw channel keep whatever they have.
func (s *Sensor) autoGain() {
	cur, err := strconv.Atoi(s.read("hardwaregain"))
	if err != nil {
		return
	}
	raw, err := strconv.Atoi(s.read("in_intensity_clear_raw"))
	if err != nil {
		return
	}
	var want int
	switch {
	case raw < dimBelow && cur < gainDark:
		want = gainDark
	case raw > brightAbove && cur > gainLight:
		want = gainLight
	default:
		return
	}
	// A sensor that refuses the new gain keeps the current one: the reading is
	// still valid, just coarser, so there is nothing to report to the caller.
	_ = os.WriteFile(filepath.Join(s.dir, "hardwaregain"), []byte(strconv.Itoa(want)), 0o644)
}

// ErrStale means the sensor has not produced a value for the current gain yet:
// right after a range switch the driver reports a bare zero until the next
// integration completes, and a room that is actually dark reads a few
// hundredths of a lux, never exactly nothing. Callers should keep the last
// reading instead of treating a zero as darkness.
var ErrStale = errors.New("light: no reading for this gain yet")

// Lux returns the current illuminance. The gain is adjusted after the reading,
// so a sensor that just changed range reports the next reading in the new one.
func (s *Sensor) Lux() (float64, error) {
	defer s.autoGain()
	if v := s.read("in_illuminance_input"); v != "" {
		lux, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return 0, err
		}
		if lux <= 0 {
			return 0, ErrStale
		}
		return lux, nil
	}
	raw, err := strconv.ParseFloat(s.read("in_illuminance_raw"), 64)
	if err != nil {
		return 0, errors.New("light: no illuminance reading")
	}
	scale := 1.0
	if v := s.read("in_illuminance_scale"); v != "" {
		if scale, err = strconv.ParseFloat(v, 64); err != nil {
			return 0, err
		}
	}
	return raw * scale, nil
}
