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

package light

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLux(t *testing.T) {
	dir := t.TempDir()
	write := func(name, v string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(v+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("name", "bh1730")
	write("in_illuminance_raw", "200")
	write("in_illuminance_scale", "0.5")
	s := Open(dir)
	if got, err := s.Lux(); err != nil || got != 100 {
		t.Errorf("raw*scale: Lux() = %v, %v; want 100", got, err)
	}
	write("in_illuminance_input", "42.5")
	if got, err := s.Lux(); err != nil || got != 42.5 {
		t.Errorf("processed: Lux() = %v, %v; want 42.5", got, err)
	}
	if s.Name() != "bh1730" {
		t.Errorf("Name() = %q", s.Name())
	}
	// A bare zero is the driver between integrations after a gain change, not a
	// dark room: a room that is dark reads a few hundredths of a lux.
	write("in_illuminance_input", "0")
	if _, err := s.Lux(); !errors.Is(err, ErrStale) {
		t.Errorf("zero reading: err = %v, want ErrStale", err)
	}
}

// TestAutoGain pins the reason for the range switch: at the lowest gain a dark
// room sits on the first count, and one count of noise reads as a doubling of
// the light.
func TestAutoGain(t *testing.T) {
	dir := t.TempDir()
	write := func(name, v string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(v+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gain := func() string {
		b, err := os.ReadFile(filepath.Join(dir, "hardwaregain"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
	write("in_illuminance_input", "1.29")
	write("hardwaregain", "1")
	write("in_intensity_clear_raw", "1")
	s := Open(dir)
	if got, err := s.Lux(); err != nil || got != 1.29 {
		t.Fatalf("Lux() = %v, %v; want 1.29", got, err)
	}
	if got := gain(); got != "64" {
		t.Errorf("gain in the dark = %s, want 64", got)
	}

	// The same switch in daylight goes the other way round.
	write("hardwaregain", "64")
	write("in_intensity_clear_raw", "60000")
	if _, err := s.Lux(); err != nil {
		t.Fatal(err)
	}
	if got := gain(); got != "1" {
		t.Errorf("gain in the light = %s, want 1", got)
	}

	// A room in the middle keeps the gain it has.
	write("hardwaregain", "1")
	write("in_intensity_clear_raw", "500")
	if _, err := s.Lux(); err != nil {
		t.Fatal(err)
	}
	if got := gain(); got != "1" {
		t.Errorf("gain in a lit room = %s, want 1", got)
	}

	// A sensor without a gain control is read as it is.
	plain := t.TempDir()
	if err := os.WriteFile(filepath.Join(plain, "in_illuminance_input"), []byte("42\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := Open(plain).Lux(); err != nil || got != 42 {
		t.Errorf("plain sensor: Lux() = %v, %v; want 42", got, err)
	}
}
