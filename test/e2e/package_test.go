//go:build e2e

package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	again   string // installs the package again, as an update does
	remove  string
	systemd string // installs systemd and what the test of the service uses
	list    string // prints the files of the package
	doc     string // folder of the documentation
	compare string // fails unless the version $1 comes before $2
}

var (
	rhel   = rpmDistribution("registry.access.redhat.com/ubi10/ubi:latest", "el10")
	fedora = rpmDistribution("docker.io/library/fedora:45", "fc45")
	debian = distribution{
		image:   "docker.io/library/debian:13",
		folder:  "TEST_DEB_DIR",
		pattern: "fbvault_*_amd64.deb",
		setup:   "apt-get -qq update",
		install: "apt-get -qq -y install",
		again:   "apt-get -qq -y install --reinstall",
		// The image has a policy that no package may start or stop services.
		systemd: "echo exit 0 > /usr/sbin/policy-rc.d && apt-get -qq update && apt-get -qq -y install systemd-sysv openssl acl",
		remove:  "apt-get -qq -y purge fbvault",
		list:    "dpkg -L fbvault",
		doc:     "/usr/share/doc/fbvault/README.md.gz /usr/share/doc/fbvault/changelog.gz /usr/share/doc/fbvault/copyright",
		compare: `dpkg --compare-versions "$1" lt "$2"`,
	}
)

// rpmDistribution returns how to test the RPM package of a distribution, whose
// release ends with a tag.
func rpmDistribution(image, release string) distribution {
	return distribution{
		image:   image,
		folder:  "TEST_RPM_DIR",
		pattern: "fbvault-*." + release + ".x86_64.rpm",
		install: "dnf -q -y install",
		again:   "dnf -q -y reinstall",
		systemd: "dnf -q -y install systemd openssl acl util-linux",
		remove:  "dnf -q -y remove fbvault",
		list:    "rpm -ql fbvault",
		doc:     "/usr/share/doc/fbvault/README.md /usr/share/doc/fbvault/CHANGELOG.md /usr/share/licenses/fbvault/LICENSE /usr/share/licenses/fbvault/vendor/github.com/nakagami/firebirdsql/LICENSE",
		compare: `test "$(rpm --eval "%{lua: print(rpm.vercmp('$1', '$2'))}")" = -1`,
	}
}

// packageFile returns the package under test, the only one of its distribution.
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
for f in /usr/bin/fbvault /usr/share/man/man1/fbvault.1.gz /etc/fbvault /usr/lib/systemd/system/fbvault-agent.service /usr/lib/sysusers.d/fbvault.conf ` + d.doc + `; do
	grep -qxF "$f" /tmp/files || { echo "the package has no $f"; exit 1; }
done
test -z "$(ls -A /etc/fbvault)"
getent passwd fbvault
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
	t.Run("rpm-rhel", func(t *testing.T) { rhel.testVersions(t, rpms) })
	t.Run("rpm-fedora", func(t *testing.T) { fedora.testVersions(t, rpms) })
	t.Run("deb", func(t *testing.T) { debian.testVersions(t, debs) })
}

func TestPackageInstall(t *testing.T) {
	t.Run("rpm-rhel", rhel.testInstall)
	t.Run("rpm-fedora", fedora.testInstall)
	t.Run("deb", debian.testInstall)
}

// serviceScript does what the README says, in a container with systemd. $1
// installs the package, $2 installs it again and $3 removes it.
const serviceScript = `set -eu
fail() { echo "FAILED: $*"; systemctl status --no-pager fbvault-agent; journalctl --no-pager -u fbvault-agent; exit 1; }
show() { systemctl show -P "$1" fbvault-agent; }
wait_for() { for _ in $(seq 100); do [ "$(show "$1")" = "$2" ] && return; sleep 0.1; done; fail "$1 is $(show "$1"), not $2"; }
$1
[ "$(systemctl is-enabled fbvault-agent)" = disabled ] || fail "it is enabled"
[ "$(show ActiveState)" = inactive ] || fail "it was started"
systemd-analyze --man=no verify /usr/lib/systemd/system/fbvault-agent.service

mkdir -p /etc/fbvault/tls /srv/firebird/spool
cd /etc/fbvault/tls
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -noenc -days 2 -subj "/CN=CA" -keyout /root/ca.key -out ca.crt
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -noenc -days 2 -subj "/CN=localhost" \
	-addext "subjectAltName=DNS:localhost" -addext "basicConstraints=critical,CA:FALSE" \
	-addext "extendedKeyUsage=serverAuth,clientAuth" -CA ca.crt -CAkey /root/ca.key -keyout sales.key -out sales.crt
cat > /etc/fbvault/fbvault.toml <<END
[tls-agent]
ca-file = "/etc/fbvault/tls/ca.crt"
cert-file = "/etc/fbvault/tls/sales.crt"
key-file = "/etc/fbvault/tls/sales.key"
[stanza.sales]
stanza-key = "0123456789abcdef0123456789abcdef"
sql-dsn = "backup@localhost:1"
spool-path = "/srv/firebird/spool"
END
chown -R root:fbvault /etc/fbvault/fbvault.toml /etc/fbvault/tls
chmod 640 /etc/fbvault/fbvault.toml /etc/fbvault/tls/*
chmod 750 /etc/fbvault/tls
setfacl -m u:fbvault:rwx -m d:u:fbvault:rwx /srv/firebird/spool
systemctl enable --now fbvault-agent
wait_for ActiveState active
pid=$(show MainPID)
[ "$(stat -c %U "/proc/$pid")" = fbvault ] || fail "it runs as another user"
# With the restrictions of the service.
nsenter -t "$pid" -m setpriv --reuid fbvault --regid fbvault --clear-groups touch /srv/firebird/spool/file || fail "it can't write to the spool folder"
if nsenter -t "$pid" -m touch /etc/file /usr/file; then fail "it can write to the system"; fi

use() {
	fbvault -C /dev/null -N sales -K 0123456789abcdef0123456789abcdef -H localhost -S /etc/fbvault/tls/ca.crt \
		-I /etc/fbvault/tls/sales.crt -Y /etc/fbvault/tls/sales.key stanza-create 2>&1 || true
}
for _ in $(seq 50); do use | grep -q "the agent localhost:8050: connect to the Firebird server" && break; sleep 0.1; done
use | grep "the agent localhost:8050: connect to the Firebird server" || fail "it doesn't answer: $(use)"

# An update restarts it.
$2
wait_for ActiveState active
[ "$(show MainPID)" != "$pid" ] || fail "the update didn't restart it"
[ "$(systemctl is-enabled fbvault-agent)" = enabled ] || fail "the update disabled it"
kill -9 "$(show MainPID)"
wait_for NRestarts 1
wait_for ActiveState active
systemctl stop fbvault-agent
[ "$(show Result)" = success ] || fail "it didn't stop well"
$2
[ "$(show ActiveState)" = inactive ] || fail "the update started it"

# A wrong configuration would only fail again.
echo 'nosuch = 1' > /etc/fbvault/fbvault.toml
systemctl start fbvault-agent || true
wait_for ActiveState failed
[ "$(show ExecMainStatus)" = 2 ] || fail "exit code"
sleep 3
[ "$(show ActiveState) $(show NRestarts)" = "failed 0" ] || fail "it was started again"

sed -i '/nosuch/d' /etc/fbvault/fbvault.toml
$3
[ "$(show ActiveState)" != active ] || fail "it still runs"
getent passwd fbvault || fail "the user was removed"
`

func (d distribution) testService(t *testing.T) {
	t.Parallel()
	file := d.packageFile(t)
	r := containerTool(t, "run", "-d", "--rm", "--privileged", "--cgroupns=private", "--tmpfs", "/run",
		"-v", filepath.Dir(file)+":/packages:ro,z", d.image, "sh", "-c", d.systemd+" && exec /sbin/init")
	require.Equal(t, 0, r.code, r.stderr)
	container := strings.TrimSpace(r.stdout)
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context()) // it is done by now
		out, err := exec.CommandContext(ctx, containerToolName(), "stop", "-t", "5", container).CombinedOutput()
		assert.NoError(t, err, string(out))
	})
	require.Eventually(t, func() bool {
		state := strings.TrimSpace(containerTool(t, "exec", container, "systemctl", "is-system-running").stdout)
		return state == "running" || state == "degraded"
	}, 3*time.Minute, time.Second, "systemd doesn't start")

	name := " /packages/" + filepath.Base(file)
	script := strings.NewReplacer("\n$1\n", "\n"+d.install+name+"\n", "\n$2\n", "\n"+d.again+name+"\n", "\n$3\n", "\n"+d.remove+"\n").Replace(serviceScript)
	r = containerTool(t, "exec", container, "bash", "-c", script)
	require.Equal(t, 0, r.code, r.stdout+r.stderr)
}

func TestPackageService(t *testing.T) {
	t.Run("rpm-rhel", rhel.testService)
	t.Run("rpm-fedora", fedora.testService)
	t.Run("deb", debian.testService)
}
