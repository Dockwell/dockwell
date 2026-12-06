// SPDX-License-Identifier: AGPL-3.0-only

package human

import (
	"testing"
	"time"
)

func TestDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		time.Hour:               "1 h",
		24 * time.Hour:          "24 h",
		30 * time.Minute:        "30 min",
		90 * time.Minute:        "90 min",
		45 * time.Second:        "45 s",
		15 * time.Second:        "15 s",
		1500 * time.Millisecond: "1.5 s",
		0:                       "0 s",
	} {
		if got := Duration(d); got != want {
			t.Errorf("Duration(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestEither(t *testing.T) {
	for want, names := range map[string][]string{
		"hz-1":            {"hz-1"},
		"hz-1 or hz-2":    {"hz-1", "hz-2"},
		"hz-1, hz-2 or x": {"hz-1", "hz-2", "x"},
	} {
		if got := Either(names); got != want {
			t.Errorf("Either(%q) = %q, want %q", names, got, want)
		}
	}
}

func TestList(t *testing.T) {
	for want, names := range map[string][]string{
		"none":             nil,
		"hz-1":             {"hz-1"},
		"hz-1 and hz-2":    {"hz-1", "hz-2"},
		"hz-1, hz-2 and x": {"hz-1", "hz-2", "x"},
	} {
		if got := List(names); got != want {
			t.Errorf("List(%q) = %q, want %q", names, got, want)
		}
	}
}

func TestSpan(t *testing.T) {
	for d, want := range map[time.Duration]string{
		-time.Second:                    "0 s",
		400 * time.Millisecond:          "0 s",
		59 * time.Second:                "59 s",
		time.Minute:                     "1 min",
		59*time.Minute + 59*time.Second: "59 min",
		time.Hour + 2*time.Minute:       "1 h",
		23*time.Hour + 59*time.Minute:   "23 h",
		24 * time.Hour:                  "1 day",
		47 * time.Hour:                  "1 day",
		41*24*time.Hour + time.Hour:     "41 days",
	} {
		if got := Span(d); got != want {
			t.Errorf("Span(%v) = %q, want %q", d, got, want)
		}
	}
}
