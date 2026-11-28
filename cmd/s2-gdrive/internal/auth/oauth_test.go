package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	gdrive "github.com/mojatter/s2-gdrive"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

func clientJSON(tokenURL string) []byte {
	return fmt.Appendf(nil, `{"installed":{"client_id":"cid","client_secret":"csecret","project_id":"proj","auth_uri":"https://accounts.example/auth","token_uri":%q,"redirect_uris":["http://localhost"]}}`, tokenURL)
}

func TestParseClient(t *testing.T) {
	testCases := []struct {
		caseName    string
		json        string
		wantProject string
		wantErr     string
	}{
		{caseName: "desktop app", json: string(clientJSON("https://oauth2.example/token")), wantProject: "proj"},
		{caseName: "web application", json: `{"web":{"client_id":"cid"}}`, wantErr: "Desktop app"},
		{caseName: "service account key", json: `{"type":"service_account"}`, wantErr: "no \"installed\""},
		{caseName: "not JSON", json: `nope`, wantErr: "not an OAuth client JSON"},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			c, err := parseClient([]byte(tc.json))
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantProject, c.projectID)
			require.Equal(t, "cid", c.config.ClientID)
		})
	}
}

func TestParseRedirect(t *testing.T) {
	testCases := []struct {
		caseName string
		raw      string
		wantCode string
		wantErr  string
	}{
		{caseName: "code", raw: "http://127.0.0.1:5000/?state=s&code=c&scope=x", wantCode: "c"},
		{caseName: "declined", raw: "http://127.0.0.1:5000/?error=access_denied&state=s", wantErr: "declined"},
		{caseName: "error without state", raw: "http://127.0.0.1:5000/?error=access_denied", wantErr: "another sign-in"},
		{caseName: "another attempt", raw: "http://127.0.0.1:5000/?state=other&code=c", wantErr: "another sign-in"},
		{caseName: "no code", raw: "http://127.0.0.1:5000/?state=s", wantErr: "no code"},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			code, err := parseRedirect(tc.raw, "s")
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantCode, code)
		})
	}
}

// tokenServer answers the code exchange, requiring the PKCE verifier.
func tokenServer(t *testing.T, refreshToken string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		if r.Form.Get("code") != "the-code" || r.Form.Get("code_verifier") == "" {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "refresh_token": refreshToken, "token_type": "Bearer", "expires_in": 3600})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// redirectFor is the address Google sends the browser back to after a sign-in at authURL.
func redirectFor(t *testing.T, authURL, query string) string {
	t.Helper()
	u, err := url.Parse(authURL)
	require.NoError(t, err)
	q := u.Query()
	require.Equal(t, "offline", q.Get("access_type"))
	require.Equal(t, "S256", q.Get("code_challenge_method"))
	return q.Get("redirect_uri") + "?state=" + url.QueryEscape(q.Get("state")) + "&" + query
}

func TestLogin(t *testing.T) {
	testCases := []struct {
		caseName     string
		refreshToken string
		// paste sends the redirect through the terminal instead of the loopback port.
		paste   bool
		query   string
		wantErr string
	}{
		{caseName: "browser comes back", refreshToken: "rt", query: "code=the-code"},
		{caseName: "address pasted", refreshToken: "rt", query: "code=the-code", paste: true},
		{caseName: "declined", query: "error=access_denied", wantErr: "declined"},
		{caseName: "no refresh token", query: "code=the-code", wantErr: "no refresh token"},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			c, err := parseClient(clientJSON(tokenServer(t, tc.refreshToken).URL))
			require.NoError(t, err)
			in, typed := io.Pipe()
			defer func() { _ = typed.Close() }()

			p := newPrompter(in, io.Discard)
			open := func(authURL string) error {
				redirect := redirectFor(t, authURL, tc.query)
				go func() {
					if tc.paste {
						_, _ = fmt.Fprintln(typed, redirect)
						return
					}
					res, err := http.Get(redirect)
					if err == nil {
						_ = res.Body.Close()
					}
				}()
				return nil
			}
			tok, err := login(context.Background(), c, p, open)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "rt", tok.RefreshToken)
		})
	}
}

func TestWriteCredentials(t *testing.T) {
	c, err := parseClient(clientJSON("https://oauth2.example/token"))
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "sub", "credentials.json")
	require.NoError(t, writeCredentials(path, c, &oauth2.Token{RefreshToken: "rt"}))

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"authorized_user","client_id":"cid","client_secret":"csecret","refresh_token":"rt"}`, string(b))
	entries, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	require.Len(t, entries, 1, "the temporary file is gone")
}

func TestMapRefreshError(t *testing.T) {
	expired := &oauth2.RetrieveError{ErrorCode: "invalid_grant"}
	require.ErrorIs(t, mapRefreshError(fmt.Errorf("get: %w", expired)), gdrive.ErrSignInExpired)
	require.NotErrorIs(t, mapRefreshError(&oauth2.RetrieveError{ErrorCode: "invalid_client"}), gdrive.ErrSignInExpired)
	require.NoError(t, mapRefreshError(nil))
}
