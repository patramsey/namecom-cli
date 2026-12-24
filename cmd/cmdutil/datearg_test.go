package cmdutil

import (
	"testing"
	"time"
)

func TestDateArg(t *testing.T) {
	// Already the 2nd in UTC.
	now := time.Date(2027, 3, 1, 20, 0, 0, 0, time.FixedZone("MST", -7*3600))
	for _, tc := range []struct {
		in   string
		dir  int
		want string // "" for an error
	}{
		{"2026-09-01", Past, "2026-09-01"},
		{"30d", Future, "2027-04-01"},
		{"30d", Past, "2027-01-31"},
		{"0d", Future, "2027-03-02"},
		{"-1d", Future, "2027-03-01"},
		{"-1d", Past, ""},
		{"+1d", Future, ""},
		{"--1d", Future, ""},
		{"d", Future, ""},
		{"-d", Future, ""},
		{"1.5d", Future, ""},
		{"999999999999d", Future, ""},
		{"30", Future, ""},
		{"30D", Future, ""},
		{"2w", Future, ""},
		{"tomorrow", Future, ""},
		{"2000-02-29", Past, "2000-02-29"},
		{"", Past, ""},
		{"01-01-2024", Past, ""},
		{"2024/01/01", Past, ""},
		{"2024-13-01", Past, ""},
		{"2024-1-1", Past, ""},
	} {
		got, err := DateArg(tc.in, "f", tc.dir, now)
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("DateArg(%q, %d) = %q, %v; want %q", tc.in, tc.dir, got, err, tc.want)
		}
	}
}
