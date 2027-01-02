package repo

import (
	"fmt"
	"strconv"
)

// FormatSize formats a number of bytes with a binary unit, and a decimal if it
// is less than 10.
func FormatSize(bytes int64) string {
	if bytes < 1024 {
		return strconv.FormatInt(bytes, 10) + " B"
	}
	size, unit := float64(bytes), -1
	const units = "KMGTPE"
	for ; size >= 1023.5 && unit < len(units)-1; unit++ {
		size /= 1024
	}
	decimals := 0
	if size < 9.95 {
		decimals = 1
	}
	return fmt.Sprintf("%.*f %ciB", decimals, size, units[unit])
}
