package services

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	firebirdImage = "docker.io/firebirdsql/firebird"
	firebirdPort  = "3050/tcp"
	firebirdUID   = 84 // the user firebird of the image
	spoolPath     = "/srv/firebird/spool"
	databasePath  = "/var/lib/firebird/data/test.fdb"
	dataPath      = "/srv/firebird/data"
)

// Versions returns the Firebird versions to test, one for each supported major
// version.
func Versions() []string {
	return []string{"3.0.14", "4.0.5", "5.0.4"}
}

// Firebird is a running Firebird server with an empty database.
type Firebird struct {
	Version        string
	Address        string // host:port, as the tests reach the server
	User           string
	Password       string
	Database       string // path of the database on the server
	SpoolPath      string // the spool folder, as the server sees it
	SpoolLocalPath string // the spool folder, as the tests see it
	DataPath       string // a folder for databases that the tests can read, as the server sees it
	DataLocalPath  string // the same folder, as the tests see it

	container testcontainers.Container
	aliases   sync.Mutex // protects databases.conf in the container
}

// DSN returns the server as the setting sql-dsn has it: user@host:port.
func (f *Firebird) DSN() string {
	return f.User + "@" + f.Address
}

// Exec runs a command in the container and returns its output, with an error if
// the exit code isn't 0.
func (f *Firebird) Exec(ctx context.Context, command ...string) (string, error) {
	code, r, err := f.container.Exec(ctx, command, tcexec.Multiplexed())
	if err != nil {
		return "", fmt.Errorf("run %s: %w", command[0], err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		return "", fmt.Errorf("read the output of %s: %w", command[0], err)
	}
	if code != 0 {
		return string(out), fmt.Errorf("run %s: exit code %d", command[0], code)
	}
	return string(out), nil
}

func (f *Firebird) close(ctx context.Context) error {
	err := testcontainers.TerminateContainer(f.container, testcontainers.StopContext(ctx))
	return errors.Join(err, os.RemoveAll(f.SpoolLocalPath), os.RemoveAll(f.DataLocalPath))
}

func startFirebird(ctx context.Context, version string, conf map[string]string) (_ *Firebird, err error) {
	spool, err := newSharedFolder(ctx)
	if err != nil {
		return nil, err
	}
	data, err := newSharedFolder(ctx)
	if err != nil {
		return nil, errors.Join(err, os.RemoveAll(spool))
	}
	fb := &Firebird{
		Version:        version,
		User:           "SYSDBA",
		Password:       rand.Text(),
		Database:       databasePath,
		SpoolPath:      spoolPath,
		SpoolLocalPath: spool,
		DataPath:       dataPath,
		DataLocalPath:  data,
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, fb.close(context.WithoutCancel(ctx)))
		}
	}()

	env := map[string]string{
		"FIREBIRD_ROOT_PASSWORD": fb.Password,
		"FIREBIRD_DATABASE":      databasePath,
		// Not UTC (it is UTC+3), so the tests see a time that isn't converted.
		"TZ": "Etc/GMT-3",
	}
	for name, value := range conf {
		env["FIREBIRD_CONF_"+name] = value
	}
	c, err := testcontainers.Run(ctx, firebirdImage+":"+version,
		testcontainers.WithEnv(env),
		testcontainers.WithExposedPorts(firebirdPort),
		testcontainers.WithHostConfigModifier(func(hc *container.HostConfig) {
			hc.Binds = append(hc.Binds, spool+":"+spoolPath+":z", data+":"+dataPath+":z")
		}),
		// An open port isn't enough: Docker's proxy opens it before the server.
		testcontainers.WithWaitStrategy(wait.ForExec([]string{
			"fbsvcmgr", "localhost:service_mgr", "user", fb.User, "password", fb.Password,
			"info_server_version",
		}).WithStartupTimeout(2*time.Minute)),
	)
	// The container is returned with an error too, if it was created.
	if c != nil {
		fb.container = c
	}
	if err != nil {
		return nil, fmt.Errorf("start Firebird %s: %w", version, err)
	}

	host, err := c.Host(ctx)
	if err != nil {
		return nil, fmt.Errorf("host of Firebird %s: %w", version, err)
	}
	port, err := c.MappedPort(ctx, firebirdPort)
	if err != nil {
		return nil, fmt.Errorf("port of Firebird %s: %w", version, err)
	}
	fb.Address = host + ":" + port.Port()
	return fb, nil
}

// newSharedFolder makes a folder where both the server and the user of the tests can
// read and write each other's files.
func newSharedFolder(ctx context.Context) (string, error) {
	dir, err := os.MkdirTemp("", "fbvault-shared-")
	if err != nil {
		return "", fmt.Errorf("make a shared folder: %w", err)
	}
	server := "u:" + strconv.Itoa(firebirdUID) + ":rwx"
	tests := "u:" + strconv.Itoa(os.Getuid()) + ":rwx"
	//nolint:gosec // the arguments are numbers and a folder made here
	out, err := exec.CommandContext(ctx, "setfacl",
		"-m", server, "-m", "d:"+server, "-m", "d:"+tests, dir).CombinedOutput()
	if err != nil {
		return "", errors.Join(fmt.Errorf("setfacl: %w: %s", err, out), os.RemoveAll(dir))
	}
	return dir, nil
}

// CreateDatabase creates a database with an empty table T (I integer), and an
// alias for it. It returns its path on the server.
func (f *Firebird) CreateDatabase(ctx context.Context, alias string) (string, error) {
	return f.createDatabase(ctx, alias, "/var/lib/firebird/data/")
}

// CreateSharedDatabase is CreateDatabase in the folder DataPath.
func (f *Firebird) CreateSharedDatabase(ctx context.Context, alias string) (string, error) {
	return f.createDatabase(ctx, alias, f.DataPath+"/")
}

func (f *Firebird) createDatabase(ctx context.Context, alias, folder string) (string, error) {
	path := folder + alias + ".fdb"
	// Firebird 4 reads databases.conf again only if its time has changed, in
	// whole seconds: each change must move it, even two in the same second. The
	// file is replaced in one step, as one that is changed can have its new time
	// before its new content, and the server would not read it again.
	const script = `set -e
echo "create database 'localhost:$2' user '$3' password '$4'; create table t (i integer); commit;" |
	/opt/firebird/bin/isql -q -b
conf=/opt/firebird/databases.conf
old=$(stat -c %Y $conf)
now=$(date +%s)
cp -p $conf $conf.new
printf '\n%s = %s\n' "$1" "$2" >> $conf.new
touch -d "@$((now > old ? now : old + 1))" $conf.new
mv $conf.new $conf`
	f.aliases.Lock()
	out, err := f.Exec(ctx, "sh", "-c", script, "sh", alias, path, f.User, f.Password)
	f.aliases.Unlock()
	if err != nil {
		return "", fmt.Errorf("create the database %s: %w: %s", alias, err, out)
	}
	if _, err := f.SQL(ctx, alias, "select count(*) from t;"); err != nil {
		return "", fmt.Errorf("the server doesn't know the new alias %s: %w", alias, err)
	}
	return path, nil
}

// SQL runs statements on a database, an alias or a path on the server, and
// returns the output of isql.
func (f *Firebird) SQL(ctx context.Context, database, statements string) (string, error) {
	out, err := f.Exec(ctx, "sh", "-c",
		`echo "$1" | /opt/firebird/bin/isql -q -b -user "$2" -password "$3" "localhost:$4"`,
		"sh", statements, f.User, f.Password, database)
	if err != nil {
		return "", fmt.Errorf("run SQL on %s: %w: %s", database, err, out)
	}
	return out, nil
}
