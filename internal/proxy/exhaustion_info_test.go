package proxy

import (
	"testing"
	"time"
)

func TestParseLooseDuration(t *testing.T) {
	cases := map[string]time.Duration{
		"34.5s":               34500 * time.Millisecond,
		"1h2m3.5s":            time.Hour + 2*time.Minute + 3500*time.Millisecond,
		"2 hours, 27 minutes": 2*time.Hour + 27*time.Minute,
		"1 hour and 5 mins":   time.Hour + 5*time.Minute,
		"250ms":               250 * time.Millisecond,
		"5 more accounts":     0,
		"":                    0,
	}
	for in, want := range cases {
		if got := parseLooseDuration(in); got != want {
			t.Errorf("parseLooseDuration(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestDelayTextFindsCompactDuration(t *testing.T) {
	m := reDelayText.FindStringSubmatch("Your quota will reset after 1h2m3.5s.")
	if m == nil || parseLooseDuration(m[1]) != time.Hour+2*time.Minute+3500*time.Millisecond {
		t.Fatalf("compact duration in free text not parsed: %q", m)
	}
}
