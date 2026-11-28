package main

import (
	"fmt"
	"os"
	"strings"

	gdrive "github.com/mojatter/s2-gdrive"
	"github.com/mojatter/s2/server"
)

// defaultRoot is the folder "s2" in My Drive, created by the first write.
const defaultRoot = "root/s2"

// serverHelp goes before s2-server's own help, which names s2-server and its defaults.
const serverHelp = `s2-gdrive server is s2-server with Google Drive as the default storage:
the type defaults to gdrive and the root to root/s2, the folder "s2" of your My Drive.
In the help below, read "s2-gdrive server" for "s2-server".

`

// runServer runs s2-server with gdrive as the default type.
func runServer(args []string) error {
	if helpArg(args) {
		_, _ = fmt.Fprint(os.Stderr, serverHelp)
	}
	applyDefaults(args)
	return server.Run(append([]string{"s2-gdrive server"}, args...))
}

// applyDefaults makes gdrive the type, rooted at My Drive/s2, unless the config file or environment chooses otherwise.
// s2-server's own default is osfs and cannot be changed, so the type goes in through S2_SERVER_TYPE.
func applyDefaults(args []string) {
	cfg := server.DefaultConfig()
	cfg.Type, cfg.Root = "", ""
	if file := configFileArg(args); file != "" {
		// A file that does not load fails s2-server's own startup with a better message.
		_ = cfg.LoadFile(file)
	}
	_ = cfg.LoadEnv()
	if cfg.Type == "" {
		_ = os.Setenv(server.EnvS2ServerType, string(gdrive.Type))
		cfg.Type = gdrive.Type
	}
	if cfg.Type == gdrive.Type && cfg.Root == "" {
		server.DefaultRoot = defaultRoot
	}
}

// configFileArg returns the -f flag in args, else S2_SERVER_CONFIG.
func configFileArg(args []string) string {
	for i, a := range args {
		if a == "--" {
			break
		}
		name, value, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !strings.HasPrefix(a, "-") || name != "f" {
			continue
		}
		if hasValue {
			return value
		}
		if i+1 < len(args) {
			return args[i+1]
		}
	}
	return os.Getenv(server.EnvS2ServerConfig)
}

// helpArg reports whether args ask for help.
func helpArg(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if !strings.HasPrefix(a, "-") {
			continue
		}
		name, value, _ := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if (name == "h" || name == "help") && value != "false" {
			return true
		}
	}
	return false
}
