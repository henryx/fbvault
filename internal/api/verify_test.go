package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/job"
)

func TestVerifyError(t *testing.T) {
	tests := []struct {
		results []string
		want    string
	}{
		{nil, ""},
		{[]string{job.VerifyOK}, ""},
		{[]string{job.VerifyOK, job.VerifyDamaged, job.VerifyUnusable}, "2 of 3 backups can't be restored"},
		{[]string{job.VerifyOK, job.VerifyUnreadable}, "1 of 2 backups could not be read, or need one that could not, and may be good"},
		{[]string{job.VerifyDamaged, job.VerifyUnreadable},
			"1 of 2 backups can't be restored; 1 of 2 backups could not be read, or need one that could not, and may be good"},
	}
	for _, tt := range tests {
		var results []job.Verification
		for _, r := range tt.results {
			results = append(results, job.Verification{Result: r})
		}
		err := verifyError(results)
		if tt.want == "" {
			require.NoError(t, err)
			continue
		}
		assert.EqualError(t, err, tt.want)
	}
}
