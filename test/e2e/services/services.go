// Package services starts the servers that the e2e and integration tests need,
// in containers.
package services

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/testcontainers/testcontainers-go"
)

// Unavailable returns why the tests that need services must be skipped, or an
// empty string if they can run. Without a container engine it returns an error
// instead when TEST_REQUIRE_SERVICES is set.
func Unavailable(ctx context.Context) (string, error) {
	if os.Getenv("TEST_NO_SERVICES") != "" {
		return "TEST_NO_SERVICES is set", nil
	}
	err := checkEngine(ctx)
	if err == nil {
		return "", nil
	}
	if os.Getenv("TEST_REQUIRE_SERVICES") != "" {
		return "", fmt.Errorf("TEST_REQUIRE_SERVICES is set: %w", err)
	}
	return err.Error(), nil
}

func checkEngine(ctx context.Context) (err error) {
	// testcontainers panics when it finds no engine to connect to.
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("no container engine: %v", r)
		}
	}()
	provider, err := testcontainers.NewDockerProvider()
	if err != nil {
		return fmt.Errorf("no container engine: %w", err)
	}
	defer func() { err = errors.Join(err, provider.Close()) }()
	if err := provider.Health(ctx); err != nil {
		return fmt.Errorf("no container engine: %w", err)
	}
	return nil
}

// Pool holds the running servers. It is safe for concurrent use.
type Pool struct {
	mu        sync.Mutex        // protects firebirds
	firebirds map[string]*entry // by name: a version, or one with another configuration

	siloOnce sync.Once // starts silo
	silo     *Silo
	siloErr  error

	opensshOnce sync.Once // starts openssh
	openssh     *OpenSSH
	opensshErr  error
}

type entry struct {
	once sync.Once
	fb   *Firebird
	err  error
}

// NewPool returns a pool without servers.
func NewPool() *Pool {
	return &Pool{firebirds: make(map[string]*entry)}
}

// Firebird returns the Firebird server of a version, one of Versions. The first
// call starts it; if that fails, later calls return the same error.
func (p *Pool) Firebird(ctx context.Context, version string) (*Firebird, error) {
	return p.firebird(ctx, version, version, nil)
}

// Unencrypted is Firebird for another server, which never encrypts its
// connections.
func (p *Pool) Unencrypted(ctx context.Context, version string) (*Firebird, error) {
	return p.firebird(ctx, version+" unencrypted", version, map[string]string{"WireCrypt": "Disabled"})
}

// firebird returns the server called name. The first call starts it, with conf
// in its firebird.conf.
func (p *Pool) firebird(ctx context.Context, name, version string, conf map[string]string) (*Firebird, error) {
	p.mu.Lock()
	e, ok := p.firebirds[name]
	if !ok {
		e = &entry{}
		p.firebirds[name] = e
	}
	p.mu.Unlock()

	e.once.Do(func() { e.fb, e.err = startFirebird(ctx, version, conf) })
	return e.fb, e.err
}

// Silo returns the S3 server. The first call starts it; if that fails, later
// calls return the same error.
func (p *Pool) Silo(ctx context.Context) (*Silo, error) {
	p.siloOnce.Do(func() { p.silo, p.siloErr = startSilo(ctx) })
	return p.silo, p.siloErr
}

// OpenSSH returns the SFTP server. The first call starts it; if that fails, later
// calls return the same error.
func (p *Pool) OpenSSH(ctx context.Context) (*OpenSSH, error) {
	p.opensshOnce.Do(func() { p.openssh, p.opensshErr = startOpenSSH(ctx) })
	return p.openssh, p.opensshErr
}

// Close removes the servers and their spool folders. Call it when no other
// call is running.
func (p *Pool) Close(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	var errs []error
	for _, e := range p.firebirds {
		if e.fb != nil {
			errs = append(errs, e.fb.close(ctx))
		}
	}
	clear(p.firebirds)
	if p.silo != nil {
		errs = append(errs, p.silo.close(ctx))
	}
	if p.openssh != nil {
		errs = append(errs, p.openssh.close(ctx))
	}
	return errors.Join(errs...)
}
