package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mojatter/s2/server"
	"github.com/stretchr/testify/require"
)

func TestConfigFileArg(t *testing.T) {
	testCases := []struct {
		caseName string
		args     []string
		env      string
		want     string
	}{
		{caseName: "separate", args: []string{"-listen", ":9000", "-f", "a.json"}, want: "a.json"},
		{caseName: "joined", args: []string{"--f=b.json"}, want: "b.json"},
		{caseName: "environment", env: "c.json", want: "c.json"},
		{caseName: "after --", args: []string{"--", "-f", "a.json"}},
		{caseName: "other flag", args: []string{"-root", "f"}},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			t.Setenv(server.EnvS2ServerConfig, tc.env)
			require.Equal(t, tc.want, configFileArg(tc.args))
		})
	}
}

func TestApplyDefaults(t *testing.T) {
	testCases := []struct {
		caseName string
		file     string
		envType  string
		envRoot  string
		wantType string
		wantRoot string
	}{
		{caseName: "nothing set", wantType: "gdrive", wantRoot: defaultRoot},
		{caseName: "type from the environment", envType: "osfs", wantType: "osfs", wantRoot: "data"},
		{caseName: "root from the environment", envRoot: "folderID", wantType: "gdrive", wantRoot: "data"},
		{caseName: "type from the file", file: `{"type":"osfs"}`, wantType: "", wantRoot: "data"},
		{caseName: "gdrive in the file without a root", file: `{"type":"gdrive"}`, wantType: "", wantRoot: defaultRoot},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			saved := server.DefaultRoot
			defer func() { server.DefaultRoot = saved }()

			server.DefaultRoot = "data"
			t.Setenv(server.EnvS2ServerType, tc.envType)
			t.Setenv(server.EnvS2ServerRoot, tc.envRoot)
			t.Setenv(server.EnvS2ServerConfig, "")
			var args []string
			if tc.file != "" {
				f := filepath.Join(t.TempDir(), "s2.json")
				require.NoError(t, os.WriteFile(f, []byte(tc.file), 0o600))
				args = []string{"-f", f}
			}
			applyDefaults(args)
			// A type the file sets is left there, so S2_SERVER_TYPE stays as it was.
			want := tc.wantType
			if tc.envType != "" {
				want = tc.envType
			}
			require.Equal(t, want, os.Getenv(server.EnvS2ServerType))
			require.Equal(t, tc.wantRoot, server.DefaultRoot)
		})
	}
}

func TestHelpArg(t *testing.T) {
	testCases := []struct {
		caseName string
		args     []string
		want     bool
	}{
		{caseName: "none", args: []string{"-listen", ":9001"}},
		{caseName: "-h", args: []string{"-h"}, want: true},
		{caseName: "--help", args: []string{"--help"}, want: true},
		{caseName: "-h=false", args: []string{"-h=false"}},
		{caseName: "after flags", args: []string{"-f", "x", "-h"}, want: true},
		{caseName: "after --", args: []string{"--", "-h"}},
	}
	for _, tc := range testCases {
		t.Run(tc.caseName, func(t *testing.T) {
			require.Equal(t, tc.want, helpArg(tc.args))
		})
	}
}
