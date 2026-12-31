//go:build e2e

// Package e2e tests the fbvault binary against Firebird servers in containers.
package e2e

import (
	"context"
	"fmt"
	"os"
	"testing"

	"fbvault/test/e2e/services"
)

// servers are the Firebird servers of the tests, each started by the first
// test that needs it.
var servers = services.NewPool()

func TestMain(m *testing.M) {
	code := m.Run()
	if err := servers.Close(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "remove the services:", err)
		code = 1
	}
	os.Exit(code)
}

// eachFirebird runs a test against every supported Firebird version. It is
// skipped without services, unless they are required.
func eachFirebird(t *testing.T, test func(t *testing.T, fb *services.Firebird)) {
	t.Helper()
	t.Parallel()
	for _, version := range services.Versions() {
		t.Run("firebird-"+version, func(t *testing.T) {
			t.Parallel()
			if reason, err := services.Unavailable(t.Context()); err != nil {
				t.Fatal(err)
			} else if reason != "" {
				t.Skip(reason)
			}
			fb, err := servers.Firebird(t.Context(), version)
			if err != nil {
				t.Fatal(err)
			}
			test(t, fb)
		})
	}
}
