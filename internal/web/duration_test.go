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

func TestUptime(t *testing.T) {
	if got := uptime(time.Time{}); got != "" {
		t.Errorf("zero time: got %q, want empty", got)
	}
	for d, want := range map[time.Duration]string{
		20 * time.Second:              "less than a minute",
		5 * time.Minute:               "5 minutes",
		90 * time.Minute:              "1 h 30 min",
		48 * time.Hour:                "2 d",
		53*time.Hour + 10*time.Minute: "2 d 5 h",
	} {
		if got := uptime(time.Now().Add(-d - time.Second)); got != want {
			t.Errorf("%s: got %q, want %q", d, got, want)
		}
	}
}
