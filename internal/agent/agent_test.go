package agent

import (
	"encoding/base64"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/config"
)

const key = "a key of sales, with spaces and è"

func bearer(key string) string { return keyScheme + base64.StdEncoding.EncodeToString([]byte(key)) }

// The e2e tests cover the connection.
func TestAuthenticate(t *testing.T) {
	server := NewServer(slog.New(slog.DiscardHandler), &config.AgentConfig{Stanzas: map[string]*config.Config{
		"sales": {StanzaKey: key}, "empty": {},
	}})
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
