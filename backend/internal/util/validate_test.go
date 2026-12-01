package util

import "testing"

func TestNormalizeTime(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"09:00", "09:00", true},
		{"9:20", "09:20", true},
		{"14:00:00", "14:00", true},
		{"2:00 PM", "14:00", true},
		{"2:00pm", "14:00", true},
		{"9 AM", "09:00", true},
		{" 18:00 ", "18:00", true},
		{"", "", false},
		{"25:00", "", false},
		{"not-a-time", "", false},
	}

	for _, tc := range cases {
		got, ok := NormalizeTime(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("NormalizeTime(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}
