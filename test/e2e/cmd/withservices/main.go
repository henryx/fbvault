// Withservices runs a command once for each supported Firebird version, with a
// server of that version in a container:
//
//	withservices go test -tags integration ./...
//
// The command finds the server in TEST_SQL_DSN, TEST_SQL_PASSWORD,
// TEST_SPOOL_PATH and TEST_SPOOL_LOCAL_PATH, and an S3 server in
// TEST_S3_ENDPOINT, TEST_S3_BUCKET, TEST_S3_KEY, TEST_S3_KEY_SECRET and
// TEST_S3_CA_FILE, and an SFTP server in TEST_SFTP_HOST, TEST_SFTP_PORT,
// TEST_SFTP_USER, TEST_SFTP_PRIVATE_KEY_FILE and TEST_SFTP_KNOWN_HOSTS_FILE. Without a container engine it runs once without them, unless
// TEST_REQUIRE_SERVICES is set.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"

	"fbvault/test/e2e/services"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: withservices <command> [arguments]")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:])
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "withservices:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, command []string) (err error) {
	reason, err := services.Unavailable(ctx)
	if err != nil {
		return err
	}
	if reason != "" {
		fmt.Fprintln(os.Stderr, "withservices: no services:", reason)
		return runCommand(ctx, command, nil)
	}

	pool := services.NewPool()
	defer func() { err = errors.Join(err, pool.Close(context.WithoutCancel(ctx))) }()

	// Start the servers together; Wait ends the goroutines before Close.
	var wg sync.WaitGroup
	for _, version := range services.Versions() {
		wg.Go(func() {
			// The loop below gets the same error.
			_, _ = pool.Firebird(ctx, version)
		})
	}
	wg.Go(func() { _, _ = pool.Silo(ctx) })
	wg.Go(func() { _, _ = pool.OpenSSH(ctx) })
	wg.Wait()

	silo, err := pool.Silo(ctx)
	if err != nil {
		return err
	}
	openssh, err := pool.OpenSSH(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, version := range services.Versions() {
		fb, err := pool.Firebird(ctx, version)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		bucket, err := silo.NewBucket(ctx)
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		fmt.Fprintf(os.Stderr, "withservices: Firebird %s\n", version)
		if err := runCommand(ctx, command, []string{
			"TEST_SQL_DSN=" + fb.DSN(),
			"TEST_SQL_PASSWORD=" + fb.Password,
			"TEST_SPOOL_PATH=" + fb.SpoolPath,
			"TEST_SPOOL_LOCAL_PATH=" + fb.SpoolLocalPath,
			"TEST_S3_ENDPOINT=" + silo.Endpoint,
			"TEST_S3_BUCKET=" + bucket,
			"TEST_S3_KEY=" + silo.Key,
			"TEST_S3_KEY_SECRET=" + silo.Secret,
			"TEST_S3_CA_FILE=" + silo.CAFile,
			"TEST_SFTP_HOST=" + openssh.Host,
			"TEST_SFTP_PORT=" + openssh.Port,
			"TEST_SFTP_USER=" + services.OpenSSHUser,
			"TEST_SFTP_PRIVATE_KEY_FILE=" + openssh.PrivateKeyFile,
			"TEST_SFTP_KNOWN_HOSTS_FILE=" + openssh.KnownHostsFile,
		}); err != nil {
			errs = append(errs, fmt.Errorf("with Firebird %s: %w", version, err))
		}
	}
	return errors.Join(errs...)
}

func runCommand(ctx context.Context, command, env []string) error {
	cmd := exec.CommandContext(ctx, command[0], command[1:]...) //nolint:gosec // running a given command is the purpose
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("run %s: %w", command[0], err)
	}
	return nil
}
