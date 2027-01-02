package repo

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFormatSize(t *testing.T) {
	for size, want := range map[int64]string{
		0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 10189: "10 KiB", 1536 << 10: "1.5 MiB",
		1<<20 - 1: "1.0 MiB", 412 << 20: "412 MiB", 1<<63 - 1: "8.0 EiB",
	} {
		assert.Equal(t, want, FormatSize(size))
	}
}
