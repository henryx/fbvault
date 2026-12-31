package api

import (
	"os"
	"strings"
	"testing"

	"github.com/alecthomas/kong"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/config"
)

// The man page is written by hand: it must have every command and flag.
func TestManPage(t *testing.T) {
	data, err := os.ReadFile("../../docs/fbvault.1")
	require.NoError(t, err)
	page := strings.ReplaceAll(string(data), `\-`, "-")
	_, parser := parse(t, "version")
	name := func(f *kong.Flag) string {
		if f.Short == 0 {
			return "\\fB--" + f.Name
		}
		return "-" + string(f.Short) + ", --" + f.Name
	}
	flags := func(where string, flags []*kong.Flag) {
		for _, f := range flags {
			want := name(f)
			assert.Contains(t, page, want, "%s: %s is not in the man page", where, want)
		}
	}
	flags("global", parser.Model.Flags)
	for _, command := range parser.Model.Children {
		_, section, ok := strings.Cut(page, "\n.SS "+command.Name)
		if !assert.True(t, ok, "the command %s is not in the man page", command.Name) {
			continue
		}
		section, _, _ = strings.Cut(section, "\n.S")
		for _, f := range command.Flags {
			want := name(f)
			assert.Contains(t, section, want, "%s: %s is not in the man page", command.Name, want)
		}
	}
	assert.Contains(t, page, config.DefaultFile)
}
