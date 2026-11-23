package gdrive

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/mojatter/s2"
	"github.com/stretchr/testify/require"
)

func TestDecodeConfig(t *testing.T) {
	testCases := []struct {
		caseName string
		extra    string
		want     Config
		wantErr  bool
	}{
		{caseName: "empty"},
		{caseName: "all", extra: `{"credentials_file":"/k.json","subject":"u@example.com","permanent_delete":true}`, want: Config{CredentialsFile: "/k.json", Subject: "u@example.com", PermanentDelete: true}},
		{caseName: "misspelt key", extra: `{"credential_file":"/k.json"}`, wantErr: true},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			got, err := decodeConfig(json.RawMessage(tc.extra))
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestLoadCredentials(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
		return p
	}
	authorizedUser := write("user.json", `{"type":"authorized_user","client_id":"id","client_secret":"secret","refresh_token":"token"}`)
	testCases := []struct {
		caseName string
		cfg      Config
		wantErr  string
	}{
		// gcs pins service_account; a personal Drive needs authorized_user to load.
		{caseName: "authorized_user", cfg: Config{CredentialsFile: authorizedUser}},
		{caseName: "subject without a service account", cfg: Config{CredentialsFile: authorizedUser, Subject: "u@example.com"}, wantErr: "subject needs a service_account"},
		{caseName: "unsupported type", cfg: Config{CredentialsFile: write("gdch.json", `{"type":"gdch_service_account"}`)}, wantErr: "unsupported type"},
		{caseName: "not JSON", cfg: Config{CredentialsFile: write("bad.json", `nope`)}, wantErr: "parse credentials"},
		{caseName: "missing file", cfg: Config{CredentialsFile: filepath.Join(dir, "none.json")}, wantErr: "read credentials"},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			creds, err := loadCredentials(tc.cfg)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, creds)
		})
	}
}

func TestNewStorageRequiresRoot(t *testing.T) {
	_, err := s2.NewStorage(context.Background(), s2.Config{Type: Type})
	require.ErrorIs(t, err, s2.ErrRequiredConfigRoot)
}

func TestLoadDefaultCredentials(t *testing.T) {
	testCases := []struct {
		caseName    string
		credentials string
		wantErr     error
	}{
		{caseName: "written by s2-gdrive auth", credentials: `{"type":"authorized_user","client_id":"id","client_secret":"secret","refresh_token":"token"}`},
		{caseName: "none", wantErr: ErrNoCredentials},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			dir := t.TempDir()
			// Keep the machine's own ADC out of reach.
			t.Setenv("XDG_CONFIG_HOME", dir)
			t.Setenv("HOME", dir)
			t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(dir, "none.json"))
			if tc.credentials != "" {
				def, err := DefaultCredentialsFile()
				require.NoError(t, err)
				require.Equal(t, filepath.Join(dir, "s2-gdrive", "credentials.json"), def)
				require.NoError(t, os.MkdirAll(filepath.Dir(def), 0o700))
				require.NoError(t, os.WriteFile(def, []byte(tc.credentials), 0o600))
			}
			creds, err := loadCredentials(Config{})
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, creds)
		})
	}
}
