package util

import (
	"math"
	"testing"
)

func TestHumanBytes(t *testing.T) {
	tests := []struct {
		in   int64
		want string
	}{
		{0, "0 B"},
		{1, "1 B"},
		{1023, "1023 B"},
		{1024, "1.00 KB"},
		{1 << 20, "1.00 MB"},
		{1 << 30, "1.00 GB"},
		{-1, "-1 B"},
		{-1024, "-1.00 KB"},
		{math.MinInt64, "-8.00 EB"},
	}
	for _, tt := range tests {
		if got := HumanBytes(tt.in); got != tt.want {
			t.Fatalf("HumanBytes(%d) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
