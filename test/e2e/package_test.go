//go:build e2e

package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// distribution is how to test the packages of one.
type distribution struct {
	image   string
	folder  string // variable with the folder of the packages, set by make
	pattern string // of the package in it
	setup   string // commands to run first
	install string // as the README says, then the package
	remove  string
	list    string // prints the files of the package
	doc     string // folder of the documentation
	compare string // fails unless the version $1 comes before $2
}

var (
	fedora = distribution{
		image:   "docker.io/library/fedora:45",
		folder:  "TEST_RPM_DIR",
		pattern: "fbvault-*.x86_64.rpm",
		install: "dnf -q -y install",
		remove:  "dnf -q -y remove fbvault",
		list:    "rpm -ql fbvault",
		doc:     "/usr/share/doc/fbvault/README.md /usr/share/doc/fbvault/CHANGELOG.md /usr/share/licenses/fbvault/LICENSE /usr/share/licenses/fbvault/vendor/github.com/nakagami/firebirdsql/LICENSE",
		compare: `test "$(rpm --eval "%{lua: print(rpm.vercmp('$1', '$2'))}")" = -1`,
	}
	debian = distribution{
		image:   "docker.io/library/debian:13",
		folder:  "TEST_DEB_DIR",
		pattern: "fbvault_*_amd64.deb",
		setup:   "apt-get -qq update",
		install: "apt-get -qq -y install",
		remove:  "apt-get -qq -y purge fbvault",
		list:    "dpkg -L fbvault",
		doc:     "/usr/share/doc/fbvault/README.md.gz /usr/share/doc/fbvault/changelog.gz /usr/share/doc/fbvault/copyright",
		compare: `dpkg --compare-versions "$1" lt "$2"`,
	}
)

// packageFile returns the package under test, the only one in its folder.
// Without a folder the test is skipped.
func (d distribution) packageFile(t *testing.T) string {
	t.Helper()
	folder := os.Getenv(d.folder)
	if folder == "" {
		t.Skip(d.folder + " is not set: run make test-rpm or make test-deb")
	}
	files, err := filepath.Glob(filepath.Join(folder, d.pattern))
	require.NoError(t, err)
	require.Len(t, files, 1)
	return files[0]
}

func (d distribution) testInstall(t *testing.T) {
	file := d.packageFile(t)
	script := `set -eu
exec 3>&1 >&2
` + d.setup + `
` + d.install + ` "/packages/` + filepath.Base(file) + `"
fbvault version >&3
` + d.list + ` > /tmp/files
for f in /usr/bin/fbvault /usr/share/man/man1/fbvault.1.gz /etc/fbvault ` + d.doc + `; do
	grep -qxF "$f" /tmp/files || { echo "the package has no $f"; exit 1; }
done
test -z "$(ls -A /etc/fbvault)"
echo '# mine' > /etc/fbvault/fbvault.toml
` + d.remove + `
test ! -e /usr/bin/fbvault
grep -q mine /etc/fbvault/fbvault.toml || { echo "removing the package deleted the configuration"; exit 1; }
`
	r := containerTool(t, "run", "--rm", "-v", filepath.Dir(file)+":/packages:ro,z", d.image, "sh", "-c", script)
	require.Equal(t, 0, r.code, r.stderr)
	assert.Equal(t, "fbvault "+os.Getenv("TEST_PACKAGE_VERSION")+"\n", r.stdout)
}

// packageVersions returns the versions of the RPM and the deb package of a
// commit, from what git describe --long says of it.
func packageVersions(t *testing.T, describe string) (rpm, deb string) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "../../packaging/build.sh", "versions", describe).CombinedOutput()
	require.NoError(t, err, string(out))
	fields := strings.Fields(string(out))
	require.Len(t, fields, 2)
	return fields[0], fields[1]
}

func (d distribution) testVersions(t *testing.T, versions []string) {
	d.packageFile(t) // skips the test if it is not for this distribution
	script := "set -e\nbefore() { " + d.compare + " || { echo \"$1 is not before $2\"; exit 1; }; }\n"
	for i := 1; i < len(versions); i++ {
		script += "before '" + versions[i-1] + "' '" + versions[i] + "'\n"
	}
	r := containerTool(t, "run", "--rm", d.image, "sh", "-c", script)
	assert.Equal(t, 0, r.code, r.stdout+r.stderr)
}

func TestPackageVersions(t *testing.T) {
	rpm, deb := packageVersions(t, "v0.2.0-3-gabc1234")
	assert.Equal(t, "0.2.0^3.gabc1234", rpm)
	assert.Equal(t, "0.2.0+git3.gabc1234", deb)
	rpm, deb = packageVersions(t, "v0.1.0-rc.1-0-gabc1234")
	assert.Equal(t, "0.1.0~rc.1", rpm)
	assert.Equal(t, "0.1.0~rc.1", deb)

	var rpms, debs []string
	for _, describe := range []string{
		"v0.2.0-rc.1-0-gfff0000", "v0.2.0-rc.1-2-gaaa0000", "v0.2.0-rc.2-0-g0000000", "v0.2.0-0-gfff1111",
		"v0.2.0-3-gfff2222", "v0.2.0-10-g0002222", "v0.2.1-rc.1-0-g0000001", "v0.2.1-0-g0000002",
	} {
		rpm, deb := packageVersions(t, describe)
		rpms, debs = append(rpms, rpm), append(debs, deb)
	}
	t.Run("rpm", func(t *testing.T) { fedora.testVersions(t, rpms) })
	t.Run("deb", func(t *testing.T) { debian.testVersions(t, debs) })
}

func TestPackageInstall(t *testing.T) {
	t.Run("rpm", fedora.testInstall)
	t.Run("deb", debian.testInstall)
}
