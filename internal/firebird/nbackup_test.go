package firebird

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// file returns a file of a page with some bytes, in hexadecimal, at offsets.
func file(t *testing.T, parts map[int]string) *bytes.Reader {
	t.Helper()
	page := make([]byte, 4096)
	for offset, s := range parts {
		b, err := hex.DecodeString(s)
		require.NoError(t, err)
		copy(page[offset:], b)
	}
	return bytes.NewReader(page)
}

// The bytes are of files that Firebird 3.0.14 and 5.0.4 made.
func TestReadBackupHeader(t *testing.T) {
	tests := []struct {
		name  string
		parts map[int]string
		want  BackupHeader
	}{
		{"level 0, Firebird 5", map[int]string{0: "01", 16: "00200d80", 128: "071081d92d5ee5a46441a2d62ecabe22f9d10a10"},
			BackupHeader{GUID: "{5E2DD981-A4E5-4164-A2D6-2ECABE22F9D1}"}},
		{"level 0, Firebird 3", map[int]string{0: "01", 16: "00200c80", 132: "0710606900c7d0216f49a06abe3b2c58745f"},
			BackupHeader{GUID: "{C7006960-21D0-496F-A06A-BE3B2C58745F}"}},
		{"level 0, after another entry", map[int]string{0: "01", 16: "00200d80", 128: "0302ffff071081d92d5ee5a46441a2d62ecabe22f9d1"},
			BackupHeader{GUID: "{5E2DD981-A4E5-4164-A2D6-2ECABE22F9D1}"}},
		{"level 1", map[int]string{0: "4e42414b020001003f67eba8e20fa34e874406795c1f33b381d92d5ee5a46441a2d62ecabe22f9d1"},
			BackupHeader{Level: 1, GUID: "{A8EB673F-0FE2-4EA3-8744-06795C1F33B3}", BasedOn: "{5E2DD981-A4E5-4164-A2D6-2ECABE22F9D1}"}},
		{"level 0, more files", map[int]string{0: "01", 16: "00200d80", 128: "071081d92d5ee5a46441a2d62ecabe22f9d102042f622e6603048f010000"},
			BackupHeader{GUID: "{5E2DD981-A4E5-4164-A2D6-2ECABE22F9D1}", MoreFiles: true}},
		{"level 1, more files", map[int]string{0: "4e42414b020001003f67eba8e20fa34e874406795c1f33b381d92d5ee5a46441a2d62ecabe22f9d100080000",
			2048: "01", 2064: "00080d80", 2176: "071081d92d5ee5a46441a2d62ecabe22f9d102042f622e66"},
			BackupHeader{Level: 1, GUID: "{A8EB673F-0FE2-4EA3-8744-06795C1F33B3}", BasedOn: "{5E2DD981-A4E5-4164-A2D6-2ECABE22F9D1}", MoreFiles: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ReadBackupHeader(file(t, tt.parts))
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestReadBackupHeaderErrors(t *testing.T) {
	tests := map[string]*bytes.Reader{
		"empty":            bytes.NewReader(nil),
		"short":            bytes.NewReader([]byte("NBAK")),
		"another file":     file(t, map[int]string{0: "ff"}),
		"no GUID":          file(t, map[int]string{0: "01", 16: "00200d80"}),
		"entry too long":   file(t, map[int]string{0: "01", 16: "00200d80", 128: "03ff", 385: "03ff", 642: "03ff", 899: "07ff"}),
		"future structure": file(t, map[int]string{0: "01", 16: "00200e80"}),
	}
	for name, r := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := ReadBackupHeader(r)
			assert.Error(t, err)
		})
	}
}
