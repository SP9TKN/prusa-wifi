package main

import (
	"testing"
	"time"
)

func TestCzasPL(t *testing.T) {
	przypadki := []struct {
		utc string
		pl  string
	}{
		{"2026-12-12T12:09:19Z", "13:09:19"},
		{"2026-03-29T00:59:59Z", "01:59:59"}, // jeszcze zima
		{"2026-03-29T01:00:00Z", "03:00:00"}, // lato
		{"2026-07-01T10:00:00Z", "12:00:00"},
		{"2026-10-25T00:59:59Z", "02:59:59"}, // jeszcze lato
		{"2026-10-25T01:00:00Z", "02:00:00"}, // zima
		{"2027-03-28T01:00:00Z", "03:00:00"},
	}
	for _, p := range przypadki {
		u, _ := time.Parse(time.RFC3339, p.utc)
		if g := czasPL(u).Format("15:04:05"); g != p.pl {
			t.Errorf("%s: %s, ma być %s", p.utc, g, p.pl)
		}
	}
}
