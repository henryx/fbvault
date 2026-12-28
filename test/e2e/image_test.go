//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/test/e2e/services"
)

const imageUser = "65532"

// containerTool runs docker or podman.
func containerTool(t *testing.T, args ...string) result {
	t.Helper()
	tool := os.Getenv("TEST_CONTAINER_TOOL")
	if tool == "" {
		tool = "docker"
	}
	cmd := exec.CommandContext(t.Context(), tool, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		require.NoError(t, err)
	}
	return result{stdout.String(), stderr.String(), cmd.ProcessState.ExitCode()}
}

// image returns the image under test. Without one the test is skipped.
func image(t *testing.T) string {
	t.Helper()
	name := os.Getenv("TEST_IMAGE")
	if name == "" {
		t.Skip("TEST_IMAGE is not set: run make test-image")
	}
	return name
}

func TestImageVersion(t *testing.T) {
	name := image(t)
	r := containerTool(t, "run", "--rm", name, "version")
	require.Equal(t, 0, r.code, r.stderr)
	assert.Equal(t, "fbvault "+os.Getenv("TEST_IMAGE_VERSION")+"\n", r.stdout)

	r = containerTool(t, "run", "--rm", name, "backup")
	assert.Equal(t, 2, r.code, "the exit code of fbvault is that of the container")
}

func TestImageContent(t *testing.T) {
	name := image(t)
	r := containerTool(t, "image", "inspect", name)
	require.Equal(t, 0, r.code, r.stderr)
	var images []struct {
		Config struct {
			User       string
			Entrypoint []string
			Labels     map[string]string
		}
	}
	require.NoError(t, json.Unmarshal([]byte(r.stdout), &images))
	require.Len(t, images, 1)
	config := images[0].Config
	assert.Equal(t, imageUser+":"+imageUser, config.User)
	require.Len(t, config.Entrypoint, 1)
	assert.Equal(t, "fbvault", path.Base(config.Entrypoint[0]))
	assert.Equal(t, os.Getenv("TEST_IMAGE_VERSION"), config.Labels["org.opencontainers.image.version"])

	r = containerTool(t, "run", "--rm", "--entrypoint", "/bin/sh", name, "-c", "true")
	assert.NotEqual(t, 0, r.code, "the image has a shell")
}

// It mounts what the README says, with the access it says.
func TestImageBackupAndRestore(t *testing.T) {
	name := image(t)
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		const stanza = "image01"
		// In the spool folder because the server's container, whose user is
		// root, can then delete the files that the user of the image leaves.
		repo := filepath.Join(fb.SpoolLocalPath, "image-repo")
		require.NoError(t, os.Mkdir(repo, 0o750))
		t.Cleanup(func() {
			ctx := context.WithoutCancel(t.Context()) // it is done by now
			out, err := fb.Exec(ctx, "rm", "-r", path.Join(fb.SpoolPath, "image-repo"))
			assert.NoError(t, err, out)
		})
		config := filepath.Join(t.TempDir(), "fbvault.toml")
		require.NoError(t, os.WriteFile(config, []byte(`[stanza.`+stanza+`]
sql-dsn = "`+fb.DSN()+`"
spool-path = "`+fb.SpoolPath+`"
spool-local-path = "/spool"

[stanza.`+stanza+`.repo]
path = "/repo"
`), 0o644))
		out, err := exec.CommandContext(t.Context(), "setfacl", "-m", "u:"+imageUser+":rwx",
			"-m", "d:u:"+imageUser+":rwx", fb.SpoolLocalPath, repo).CombinedOutput()
		require.NoError(t, err, string(out))

		run := func(args ...string) result {
			t.Helper()
			// The server is on a port of this host.
			r := containerTool(t, append([]string{"run", "--rm", "--network", "host",
				"-v", config + ":/etc/fbvault/fbvault.toml:ro,z",
				"-v", fb.SpoolLocalPath + ":/spool:z",
				"-v", repo + ":/repo:z",
				"-e", "FBVAULT_SQL_PASSWORD=" + fb.Password,
				"-e", "FBVAULT_STANZA=" + stanza,
				name}, args...)...)
			require.Equal(t, 0, r.code, r.stderr)
			return r
		}
		createDatabase(t, fb, "Image")
		run("stanza-create")
		addRow(t, fb, "Image")
		run("backup", "--db", "Image", "--type", "full")
		addRow(t, fb, "Image")
		run("backup", "--db", "Image")
		assert.Len(t, table(run("list").stdout), 3)
		const target = "/var/lib/firebird/data/image-restored.fdb"
		run("restore", "--db", "Image", "--target", target)
		assertRows(t, fb, target, 2)
		cleanSpool(t, fb, stanza)
	})
}
