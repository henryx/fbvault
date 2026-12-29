package agent

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/config"
	"fbvault/internal/firebird"
)

const key = "a key of sales, with spaces and è"

func bearer(key string) string { return keyScheme + base64.StdEncoding.EncodeToString([]byte(key)) }

// The e2e tests cover the connection.
func TestAuthenticate(t *testing.T) {
	server := NewServer(slog.New(slog.DiscardHandler), &config.AgentConfig{Stanzas: map[string]*config.Config{
		"sales": {StanzaKey: key}, "empty": {},
	}}, func(*config.Config) Firebird { return nil })
	refused := `{"error":"` + errRefused.Error() + `"}` + "\n"
	tests := []struct {
		name, protocol, stanza, key string
		status                      int
		body                        string
	}{
		{"right", protocol, "sales", bearer(key), http.StatusNoContent, ""},
		{"wrong key", protocol, "sales", bearer("another"), http.StatusForbidden, refused},
		{"unknown stanza", protocol, "nosuch", bearer(key), http.StatusForbidden, refused},
		{"unknown stanza and empty key", protocol, "nosuch", bearer(""), http.StatusForbidden, refused},
		{"stanza without a key", protocol, "empty", bearer(""), http.StatusForbidden, refused},
		{"no key", protocol, "sales", "", http.StatusForbidden, refused},
		{"no scheme", protocol, "sales", strings.TrimPrefix(bearer(key), keyScheme), http.StatusForbidden, refused},
		{"not base64", protocol, "sales", keyScheme + "%", http.StatusForbidden, refused},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, checkPath, nil)
			r.Header.Set(protocolHeader, tt.protocol)
			r.Header.Set(stanzaHeader, tt.stanza)
			r.Header.Set(keyHeader, tt.key)
			w := httptest.NewRecorder()
			server.handler().ServeHTTP(w, r)
			assert.Equal(t, tt.status, w.Code)
			assert.Equal(t, tt.body, w.Body.String())
			assert.Equal(t, protocol, w.Header().Get(protocolHeader))
		})
	}
}

func TestCheckAnswer(t *testing.T) {
	tests := []struct {
		name, protocol string
		status         int
		body, want     string
	}{
		{"success", protocol, http.StatusOK, "", ""},
		{"error", protocol, http.StatusForbidden, `{"error":"no"}`, "no"},
		{"not JSON", protocol, http.StatusBadGateway, "<html>", "502 Bad Gateway"},
		{"redirection", protocol, http.StatusFound, "", "302 Found"},
		{"another version", "2", http.StatusOK, "", "protocol 2"},
		{"not an agent", "", http.StatusOK, "", "protocol unknown"},
		{"strange version", "1\x1b[2J", http.StatusOK, "", `"1\x1b[2J"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			w.Header().Set(protocolHeader, tt.protocol)
			w.WriteHeader(tt.status)
			_, err := w.WriteString(tt.body)
			require.NoError(t, err)
			response := w.Result()
			defer func() { assert.NoError(t, response.Body.Close()) }()
			err = checkAnswer(response)
			if tt.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.want)
			}
		})
	}
}

type fakeFirebird struct {
	Firebird // the methods that a test doesn't expect
	history  []firebird.HistoryEntry
	err      error
	asked    string // the database
}

func (f *fakeFirebird) Version(context.Context) (string, error) { return "Firebird 5", f.err }

func (f *fakeFirebird) Check(context.Context) error { return f.err }

func (f *fakeFirebird) History(_ context.Context, database string) ([]firebird.HistoryEntry, error) {
	f.asked = database
	return f.history, f.err
}

// direct sends the requests of a client to a handler, without a connection.
type direct struct{ handler http.Handler }

func (d direct) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	d.handler.ServeHTTP(w, r)
	return w.Result(), nil
}

func TestRequests(t *testing.T) {
	const database = "/data/a b&ü?.fdb"
	fb := &fakeFirebird{history: []firebird.HistoryEntry{
		{Number: 1, Level: 0, Time: time.Date(2026, 12, 29, 12, 0, 1, 0, time.UTC), GUID: "{A}", SCN: 7, File: "/tmp/<a>"},
		{Number: 2, Level: 1},
	}}
	server := NewServer(slog.New(slog.DiscardHandler), &config.AgentConfig{Stanzas: map[string]*config.Config{"sales": {StanzaKey: key}}},
		func(cfg *config.Config) Firebird { assert.Equal(t, config.Secret(key), cfg.StanzaKey); return fb })
	client := &Client{http: &http.Client{Transport: direct{server.handler()}}, address: "h:1", stanza: "sales", key: key}

	require.NoError(t, client.Connect(t.Context()))
	version, err := client.Version(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "Firebird 5", version)
	require.NoError(t, client.Check(t.Context()))
	history, err := client.History(t.Context(), database)
	require.NoError(t, err)
	assert.Equal(t, fb.history, history)
	assert.Equal(t, database, fb.asked)

	fb.history = []firebird.HistoryEntry{}
	history, err = client.History(t.Context(), database)
	require.NoError(t, err)
	assert.Equal(t, fb.history, history, "empty, as without an agent, and not nil")

	fb.err = errors.New("no such <database>")
	_, err = client.Version(t.Context())
	require.EqualError(t, err, "the agent h:1: no such <database>")
	require.EqualError(t, client.Check(t.Context()), "the agent h:1: no such <database>")
	_, err = client.History(t.Context(), database)
	require.EqualError(t, err, "the agent h:1: no such <database>")
}
