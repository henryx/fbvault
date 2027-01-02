//go:build e2e

package e2e

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/test/e2e/services"
)

// s3Settings returns the variables of a repository in a new bucket.
func s3Settings(t *testing.T) []string {
	t.Helper()
	silo, err := servers.Silo(t.Context())
	require.NoError(t, err)
	bucket, err := silo.NewBucket(t.Context())
	require.NoError(t, err)
	return []string{
		"FBVAULT_REPO_TYPE=s3", "FBVAULT_REPO_PATH=/fbvault", "FBVAULT_REPO_S3_BUCKET=" + bucket, "FBVAULT_REPO_S3_ENDPOINT=" + silo.Endpoint,
		"FBVAULT_REPO_S3_REGION=" + services.SiloRegion, "FBVAULT_REPO_S3_URI_STYLE=path", "FBVAULT_REPO_S3_KEY=" + silo.Key,
		"FBVAULT_REPO_S3_KEY_SECRET=" + silo.Secret, "FBVAULT_REPO_S3_CA_FILE=" + silo.CAFile,
	}
}

func TestS3(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		useServerRepository(t, fb, "s301", "InBucket", s3Settings(t), `s3://test-[a-z0-9]+/fbvault`)
	})
}

// useServerRepository runs the commands with a repository on a server, whose
// settings are in variables and whose files have a URL that starts as url.
func useServerRepository(t *testing.T, fb *services.Firebird, stanza, database string, settingsOfIt []string, url string) {
	t.Helper()
	createSharedDatabase(t, fb, database)
	_, remoteEnv := remote(t, servedWithData(fb, stanza)+"allow-restore = true\n")
	local := append(withData(fb, settings(fb, stanza, "")), settingsOfIt...)
	agent := append(remoteEnv(stanza, ""), settingsOfIt...)
	run := func(env []string, args ...string) result {
		t.Helper()
		r := fbvaultEnv(t, env, args...)
		require.Equal(t, 0, r.code, r.stderr)
		assert.NotContains(t, r.stderr, "level=WARN")
		cleanSpool(t, fb, stanza)
		return r
	}
	r := fbvaultEnv(t, local, "backup", "--db", database)
	assert.Equal(t, 1, r.code)
	assert.Contains(t, r.stderr, "stanza-create")
	run(local, "stanza-create")
	run(agent, "stanza-create")

	steps := []struct {
		env                  []string
		mode, kind, compress string
	}{
		{local, "physical", "full", "zst"}, {local, "physical", "incr", "gz"}, {agent, "physical", "incr", "zst"},
		{local, "logical", "", "none"}, {agent, "logical", "", "gz"}, {local, "archive", "", "zst"}, {agent, "archive", "", "none"},
	}
	for _, step := range steps {
		addRow(t, fb, database)
		args := []string{"-M", step.mode, "-Z", step.compress, "backup", "--db", database}
		if step.kind != "" {
			args = append(args, "--type", step.kind)
		}
		run(step.env, args...)
		assertLocked(t, fb, database, false)
	}
	run(local, "verify")
	backups := list(t, local)
	require.Len(t, backups, len(steps))
	for i, b := range backups {
		env := [][]string{agent, local}[i%2]
		target := fb.DataPath + "/" + stanza + "-" + b.ID + ".fdb"
		run(env, "restore", "--db", database, "--set", b.ID, "--target", target)
		assertRows(t, fb, target, i+1)
	}
	files := strings.Fields(run(local, "restore", "--db", database, "--set", backups[1].ID, "--list-files").stdout)
	require.Len(t, files, 2)
	assert.Regexp(t, `^`+url+`/backup/`+stanza+`/`+database+`/`+backups[0].ID+`/database\.nbk\.zst$`, files[0])
	assert.Equal(t, "completed", parseStatus(t, run(local, "status", "-o", "json"))[0].State)
	assert.Contains(t, run(agent, "info", database).stdout, backups[0].ID)

	r = fbvaultEnv(t, local, "delete", "--db", database, "--set", backups[0].ID)
	assert.Equal(t, 1, r.code)
	assert.Contains(t, r.stderr, "--cascade")
	run(local, "delete", "--db", database, "--set", backups[2].ID)
	run(local, "--repo-retention-full", "1", "expire")
	assert.Len(t, list(t, local), 4)
}

// slowS3 returns the variables to reach the S3 server through a slow proxy: a
// backup of a database of fill, not compressed, then takes some seconds, while a
// request for the lock is still fast.
func slowS3(t *testing.T) []string {
	t.Helper()
	silo, err := servers.Silo(t.Context())
	require.NoError(t, err)
	endpoint, err := url.Parse(silo.Endpoint)
	require.NoError(t, err)
	p := startProxy(t, endpoint.Host)
	p.setSlow(true)
	endpoint.Host = net.JoinHostPort(endpoint.Hostname(), portOf(t, p.address))
	return []string{"FBVAULT_REPO_S3_ENDPOINT=" + endpoint.String()}
}

// startServerBackup starts a backup with the variables of a slow proxy, and waits
// until it writes to the repository.
func startServerBackup(t *testing.T, env, slow []string, database string) (*exec.Cmd, *log) {
	t.Helper()
	cmd := command(t, append(env[:len(env):len(env)], slow...), "-M", "archive", "-Z", "none", "backup", "--db", database)
	stderr := &log{}
	cmd.Stderr = stderr
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	require.Eventually(t, func() bool {
		jobs := parseStatus(t, fbvaultEnv(t, env, "status", "-o", "json"))
		return len(jobs) > 0 && jobs[0].State == "running" && strings.Contains(jobs[0].Message, "copying the database")
	}, 30*time.Second, 20*time.Millisecond, stderr)
	// It must not end before the test does what it has to.
	require.NoError(t, cmd.Process.Signal(syscall.SIGSTOP))
	return cmd, stderr
}

// The database is larger than a part of an upload.
func TestS3Interrupted(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		interruptServerRepository(t, fb, "s302", "InterruptedInBucket", s3Settings(t), slowS3(t))
	})
}

// interruptServerRepository stops backups to a repository on a server, whose
// settings are in variables. Those of slow replace some, to reach the server
// through a slow proxy.
func interruptServerRepository(t *testing.T, fb *services.Firebird, stanza, database string, settingsOfIt, slow []string) {
	t.Helper()
	createSharedDatabase(t, fb, database)
	fill(t, fb, database)
	env := append(withData(fb, settings(fb, stanza, "")), settingsOfIt...)
	require.Equal(t, 0, fbvaultEnv(t, env, "stanza-create").code)
	resume := func(cmd *exec.Cmd) { require.NoError(t, cmd.Process.Signal(syscall.SIGCONT)) }

	// Another command finds the lock, and cancel stops the backup.
	cmd, stderr := startServerBackup(t, env, slow, database)
	r := fbvaultEnv(t, env, "expire", "--repo-retention-full", "1")
	assert.Equal(t, 1, r.code)
	assert.Contains(t, r.stderr, "backup on the host")
	cancelled, asked := command(t, env, "cancel"), &log{}
	cancelled.Stderr = asked
	require.NoError(t, cancelled.Start())
	// Otherwise the backup may end first.
	require.Eventually(t, func() bool { return strings.Contains(asked.String(), "msg=cancelling") }, 20*time.Second, 10*time.Millisecond, asked)
	// The backup looks for a request every half second: it does so at once
	// when it goes on, rather than after the copy.
	time.Sleep(time.Second)
	resume(cmd)
	require.NoError(t, cancelled.Wait(), asked)
	_ = cmd.Wait()
	assert.Equal(t, 1, cmd.ProcessState.ExitCode(), stderr)
	assert.Empty(t, list(t, env))
	assertLocked(t, fb, database, false)

	// stanza-unlock asks the backup to stop, which cleans up.
	cmd, stderr = startServerBackup(t, env, slow, database)
	assert.Equal(t, 1, fbvaultEnv(t, env, "stanza-unlock").code)
	unlock := command(t, env, "stanza-unlock", "--force")
	require.NoError(t, unlock.Start())
	// The backup looks at its lock every 15 seconds: it does so at once when
	// it goes on, rather than after the copy.
	time.Sleep(16 * time.Second)
	resume(cmd)
	require.NoError(t, unlock.Wait())
	_ = cmd.Wait()
	assert.Equal(t, 1, cmd.ProcessState.ExitCode(), stderr)
	assert.Contains(t, stderr.String(), "stanza-unlock asked")
	assertLocked(t, fb, database, false)
	assert.Empty(t, list(t, env))

	// Killed: the lock stays until it expires, or stanza-unlock takes it.
	cmd, _ = startServerBackup(t, env, slow, database)
	require.NoError(t, cmd.Process.Kill())
	_ = cmd.Wait()
	r = fbvaultEnv(t, env, "backup", "--db", database)
	assert.Equal(t, 1, r.code)
	assert.Contains(t, r.stderr, "locked by another command")
	assertLocked(t, fb, database, true)
	r = fbvaultEnv(t, env, "stanza-unlock", "--force", "--timeout", "1s")
	require.Equal(t, 0, r.code, r.stderr)
	assertLocked(t, fb, database, false)
	assert.Empty(t, list(t, env), "no incomplete backup")
	assert.Equal(t, "interrupted", parseStatus(t, fbvaultEnv(t, env, "status", "-o", "json"))[0].State)
	r = fbvaultEnv(t, env, "-M", "archive", "backup", "--db", database)
	require.Equal(t, 0, r.code, r.stderr)
	require.Equal(t, 0, fbvaultEnv(t, env, "verify").code)
	assert.Len(t, list(t, env), 1)
}

// changeAnswers returns the URL of a proxy of the S3 server that changes its
// answers.
func changeAnswers(t *testing.T, change func(r *http.Response)) string {
	t.Helper()
	silo, err := servers.Silo(t.Context())
	require.NoError(t, err)
	target, err := url.Parse(silo.Endpoint)
	require.NoError(t, err)
	ca, err := os.ReadFile(silo.CAFile)
	require.NoError(t, err)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(ca))
	proxy := httptest.NewServer(&httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			r.Out.Host = r.In.Host // it is in the signature
		},
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}},
		ModifyResponse: func(r *http.Response) error {
			change(r)
			return nil
		},
	})
	t.Cleanup(proxy.Close)
	return proxy.URL
}

// cutDownloads returns the URL of a proxy of the S3 server, which closes the
// connection in the middle of the data of the backup with an ID, each time. With
// resumable, a new request for the rest brings some of it.
func cutDownloads(t *testing.T, id string, resumable bool) string {
	t.Helper()
	return changeAnswers(t, func(r *http.Response) {
		if strings.Contains(r.Request.URL.Path, "/"+id+"/database.") {
			length := (r.ContentLength + 1) / 2
			if r.Request.Header.Get("Range") != "" && !resumable {
				length = 0
			}
			r.Body = struct {
				io.Reader
				io.Closer
			}{io.LimitReader(r.Body, length), r.Body}
		}
	})
}

func TestS3WithoutConditions(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		env := append(settings(fb, "s304", ""), s3Settings(t)...)
		conditional := func(r *http.Response) bool {
			return r.Request.Header.Get("If-Match") != "" || r.Request.Header.Get("If-None-Match") != ""
		}
		through := func(change func(r *http.Response)) []string {
			return append(env[:len(env):len(env)], "FBVAULT_REPO_S3_ENDPOINT="+changeAnswers(t, change))
		}
		// As if the server had done what it refused.
		ignores := through(func(r *http.Response) {
			if conditional(r) && r.StatusCode == http.StatusPreconditionFailed {
				r.StatusCode = http.StatusOK
			}
		})
		refuses := through(func(r *http.Response) {
			if conditional(r) {
				r.StatusCode = http.StatusNotImplemented
			}
		})
		for _, tt := range []struct {
			env  []string
			want string
		}{{ignores, "ignores If-None-Match"}, {refuses, "refuses If-None-Match"}} {
			r := fbvaultEnv(t, tt.env, "stanza-create")
			assert.Equal(t, 1, r.code)
			assert.Contains(t, r.stderr, tt.want)
			assert.Contains(t, r.stderr, "lock-path")
			r = fbvaultEnv(t, env, "list")
			assert.Equal(t, 1, r.code)
			assert.Contains(t, r.stderr, "stanza-create", "there is no stanza")
		}
		r := fbvaultEnv(t, refuses, "--lock-path", t.TempDir(), "stanza-create")
		assert.Equal(t, 0, r.code, r.stderr)
	})
}

func TestS3VerifyInterrupted(t *testing.T) {
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		const stanza, database = "s303", "UnreadInBucket"
		createSharedDatabase(t, fb, database)
		addRow(t, fb, database)
		env := append(settings(fb, stanza, ""), s3Settings(t)...)
		for _, args := range [][]string{
			{"stanza-create"}, {"backup", "--db", database, "--type", "full"}, {"backup", "--db", database, "--type", "incr"},
			{"backup", "--db", database, "--type", "full"},
		} {
			r := fbvaultEnv(t, env, args...)
			require.Equal(t, 0, r.code, r.stderr)
		}
		id := list(t, env)[0].ID
		through := func(resumable bool) []string {
			return append(env[:len(env):len(env)], "FBVAULT_REPO_S3_ENDPOINT="+cutDownloads(t, id, resumable))
		}

		r := fbvaultEnv(t, through(true), "verify", "-o", "json")
		assert.Equal(t, 0, r.code, r.stderr)
		assert.Equal(t, []string{"ok", "ok", "ok"}, results(parseVerified(t, r)))
		target := fb.DataPath + "/s3-resumed.fdb"
		r = fbvaultEnv(t, through(true), "restore", "--db", database, "--set", id, "--target", target)
		if assert.Equal(t, 0, r.code, r.stderr) {
			assertRows(t, fb, target, 1)
		}

		r = fbvaultEnv(t, through(false), "verify", "-o", "json")
		assert.Equal(t, 1, r.code)
		assert.Contains(t, r.stderr, "2 of 3 backups could not be read")
		assert.NotContains(t, r.stderr, "can't be restored")
		all := parseVerified(t, r)
		require.Equal(t, []string{"unreadable", "unreadable", "ok"}, results(all))
		assert.Contains(t, all[0].Message, "can't be read from the repository")
		assert.Contains(t, all[1].Message, id)
		r = fbvaultEnv(t, env, "verify")
		assert.Equal(t, 0, r.code, r.stderr)
	})
}

func TestS3Problems(t *testing.T) {
	t.Parallel()
	if reason, err := services.Unavailable(t.Context()); err != nil {
		t.Fatal(err)
	} else if reason != "" {
		t.Skip(reason)
	}
	right := append([]string{"FBVAULT_STANZA=fb01"}, s3Settings(t)...)
	secret := ""
	for _, v := range right {
		if s, ok := strings.CutPrefix(v, "FBVAULT_REPO_S3_KEY_SECRET="); ok {
			secret = s
		}
	}
	r := fbvaultEnv(t, right, "list")
	assert.Equal(t, 1, r.code)
	assert.Contains(t, r.stderr, "stanza-create")
	tests := []struct {
		name, variable, want string
		warning              bool
	}{
		{"wrong key", "KEY=nosuch", "InvalidAccessKeyId", false},
		{"wrong secret", "KEY_SECRET=a-wrong-secret", "SignatureDoesNotMatch", false},
		{"missing bucket", "BUCKET=no-such-bucket", "NoSuchBucket", false},
		{"unknown CA", "CA_FILE=", "certificate", false},
		{"no server", "ENDPOINT=http://localhost:1", "refused", true},
		{"certificate not checked", "VERIFY_TLS=false", "not checked", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := fbvaultEnv(t, append(right[:len(right):len(right)], "FBVAULT_REPO_S3_"+tt.variable), "-V", "debug", "list")
			assert.Equal(t, 1, r.code)
			assert.Contains(t, r.stderr, tt.want)
			assert.Equal(t, tt.warning, strings.Contains(r.stderr, "level=WARN"), r.stderr)
			assert.NotContains(t, r.stderr, secret)
			assert.NotContains(t, r.stderr, "a-wrong-secret")
		})
	}
}
