// Package util provides small formatting helpers shared by the CLI.
package util

import (
	"fmt"
	"strconv"
)

// HumanBytes formats a byte count in binary units.
func HumanBytes(b int64) string {
	neg := b < 0
	// Convert to a magnitude before negating: -math.MinInt64 overflows.
	u := uint64(b) // #nosec G115 -- two's-complement magnitude; negatives are corrected below.
	if neg {
		u = uint64(-(b + 1)) + 1 // #nosec G115 -- b+1 cannot be MinInt64, so negation is safe.
	}
	prefix := ""
	if neg {
		prefix = "-"
	}
	const unit = 1024
	if u < unit {
		return prefix + strconv.FormatUint(u, 10) + " B"
	}
	div, exp := uint64(unit), 0
	for n := u / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return prefix + fmt.Sprintf("%.2f %cB", float64(u)/float64(div), "KMGTPE"[exp])
}
