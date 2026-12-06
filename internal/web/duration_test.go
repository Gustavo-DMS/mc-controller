package web

import (
	"testing"
	"time"
)

func TestHumanDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		15 * time.Minute: "15 minutes",
		time.Minute:      "1 minute",
		time.Hour:        "1 hour",
		12 * time.Hour:   "12 hours",
		90 * time.Minute: "1 h 30 min",
	} {
		if got := humanDuration(d); got != want {
			t.Errorf("%s: got %q, want %q", d, got, want)
		}
	}
}
