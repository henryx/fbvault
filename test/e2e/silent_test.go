//go:build e2e

package e2e

import (
	"bytes"
	"net"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/test/e2e/services"
)

// proxy forwards connections to a server until it goes silent: then it keeps
// them open, and accepts others, but forwards nothing.
type proxy struct {
	address, server string

	mu       sync.Mutex // protects the fields below
	answers  []int      // of the server, by connection
	silentAt [2]int     // the connection and its answer, from 1, that is not forwarded; 0, 0 for none
	silent   bool
	slow     bool // to interrupt a transfer in the middle
	conns    []net.Conn
}

func startProxy(t *testing.T, server string) *proxy {
	t.Helper()
	listener := listen(t)
	p := &proxy{address: listener.Addr().String(), server: server}
	var running sync.WaitGroup
	// It ends when the cleanup closes the listener, and the others when it
	// closes their connections.
	running.Go(func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			var dialer net.Dialer
			conn, err := dialer.DialContext(t.Context(), "tcp", server)
			if err != nil {
				_ = client.Close()
				return
			}
			p.mu.Lock()
			i := len(p.answers)
			p.answers = append(p.answers, 0)
			p.conns = append(p.conns, client, conn)
			p.mu.Unlock()
			turn := &turn{}
			running.Go(func() { p.forward(conn, client, func() bool { turn.asked(); return p.isSilent() }) })
			running.Go(func() { p.forward(client, conn, func() bool { return p.answer(i, turn.answered()) }) })
		}
	})
	t.Cleanup(func() {
		assert.NoError(t, listener.Close())
		p.reset(0, 0)
		running.Wait()
	})
	return p
}

// turn tells the first part of each answer from the others.
type turn struct {
	mu      sync.Mutex // protects waiting
	waiting bool
}

func (t *turn) asked() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.waiting = true
}

func (t *turn) answered() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	first := t.waiting
	t.waiting = false
	return first
}

func (p *proxy) isSilent() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.silent
}

// answer counts an answer, if it is a new one, and tells whether to drop it.
func (p *proxy) answer(conn int, first bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if first && conn < len(p.answers) {
		p.answers[conn]++
		if p.silentAt == [2]int{conn, p.answers[conn]} {
			p.silent = true
		}
	}
	return p.silent
}

func (p *proxy) forward(dst, src net.Conn, drop func() bool) {
	buffer := make([]byte, 64*1024)
	for {
		p.mu.Lock()
		slow := p.slow
		p.mu.Unlock()
		if slow {
			time.Sleep(5 * time.Millisecond)
		}
		n, err := src.Read(buffer)
		if n > 0 && !drop() {
			if _, err := dst.Write(buffer[:n]); err != nil {
				return
			}
		}
		if err != nil {
			if !p.isSilent() {
				_ = dst.Close()
			}
			return
		}
	}
}

// reset closes the connections made until now, sets when to go silent, and
// returns how many answers each connection had.
func (p *proxy) reset(conn, answer int) (answers []int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		_ = c.Close()
	}
	p.conns = nil
	answers, p.answers = p.answers, nil
	p.silentAt, p.silent = [2]int{conn, answer}, false
	return answers
}

// The server goes silent in the middle of a request of an archive backup, whose
// connections are always the same: it reads the version of the server, then the
// state of the database, locks it, and unlocks it.
func TestSilentServer(t *testing.T) {
	const version, state, lock, unlock = 0, 1, 2, 3
	eachFirebird(t, func(t *testing.T, fb *services.Firebird) {
		prepare := func(t *testing.T, name string) (*proxy, []string) {
			t.Helper()
			createSharedDatabase(t, fb, name)
			p := startProxy(t, fb.Address)
			env := append(withData(fb, settings(fb, strings.ToLower(name), t.TempDir())),
				"FBVAULT_MODE=archive", "FBVAULT_SQL_DSN="+fb.User+"@"+p.address)
			require.Equal(t, 0, fbvaultEnv(t, env, "stanza-create").code)
			p.reset(0, 0)
			return p, env
		}
		p, env := prepare(t, "Silent")
		require.Equal(t, 0, fbvaultEnv(t, env, "backup", "--db", "Silent").code)
		answers := p.reset(0, 0)
		require.Len(t, answers, 4, "the connections of a backup")

		for _, tt := range []struct {
			name       string
			connection int
			last       int // the answers after the one that is missing
			signals    int // that end the command; none: it gives up
			state      string
		}{
			{"Version", version, 1, 1, "cancelled"},
			{"State", state, 3, 1, "cancelled"},
			{"StateEnd", state, 2, 1, "cancelled"},
			{"Lock", lock, 3, 2, "interrupted"},
			{"Unlock", unlock, 3, 2, "interrupted"},
			{"GivesUp", unlock, 3, 0, "failed"},
		} {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				name := "Silent" + tt.name
				p, env := prepare(t, name)
				p.reset(tt.connection, answers[tt.connection]-tt.last)
				cmd := command(t, env, "backup", "--db", name)
				var stderr bytes.Buffer
				cmd.Stderr = &stderr
				require.NoError(t, cmd.Start())
				ended := make(chan struct{})
				// It ends when the command does: at the latest, killed by the cleanup.
				go func() { defer close(ended); _ = cmd.Wait() }()
				t.Cleanup(func() { _ = cmd.Process.Kill(); <-ended })
				endsIn := func(limit time.Duration) bool {
					select {
					case <-ended:
						return true
					case <-time.After(limit):
						return false
					}
				}
				require.Eventually(t, p.isSilent, 30*time.Second, 10*time.Millisecond)
				require.False(t, endsIn(500*time.Millisecond), "it doesn't wait for the server")

				limit := 5 * time.Second
				if tt.signals == 0 {
					limit = 3 * time.Minute
				}
				for i := range tt.signals {
					require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
					if i < tt.signals-1 {
						require.False(t, endsIn(time.Second), "it must try to unlock the database")
					}
				}
				require.True(t, endsIn(limit), "it still waits for the server")
				assert.NotEqual(t, 0, cmd.ProcessState.ExitCode())
				if tt.signals == 0 {
					assert.Contains(t, stderr.String(), "the server doesn't answer any more")
					assert.Contains(t, stderr.String(), "ALTER DATABASE END BACKUP")
				}

				// The server is back.
				p.reset(0, 0)
				assert.Equal(t, tt.state, parseStatus(t, fbvaultEnv(t, env, "status", "-o", "json"))[0].State)
				r := fbvaultEnv(t, env, "backup", "--db", name)
				require.Equal(t, 0, r.code, r.stderr)
				assertLocked(t, fb, name, false)
			})
		}
	})
}
