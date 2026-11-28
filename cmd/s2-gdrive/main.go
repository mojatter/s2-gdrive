// Command s2-gdrive runs s2-server on Google Drive and creates the credentials it signs in with.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"

	"github.com/mojatter/s2-gdrive/cmd/s2-gdrive/internal/auth"

	_ "github.com/mojatter/s2-gdrive" // Register the gdrive storage
	_ "github.com/mojatter/s2/fs"     // Register FS storage

	_ "github.com/mojatter/s2/server/handlers/console"
	_ "github.com/mojatter/s2/server/handlers/console/buckets"
	_ "github.com/mojatter/s2/server/handlers/console/buckets/objects"
	_ "github.com/mojatter/s2/server/handlers/s3api"
)

const usage = `s2-gdrive runs s2-server on Google Drive.

Usage:
  s2-gdrive auth [flags]     set up an OAuth client and sign in to Google Drive
  s2-gdrive server [flags]   run s2-server on Google Drive; see "s2-gdrive server -h"

Run "s2-gdrive auth" once, then "s2-gdrive server".
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch cmd := os.Args[1]; cmd {
	case "auth":
		// SIGINT is left to end the process: a prompt waiting for input would not notice a cancelled context.
		err = auth.Run(context.Background(), os.Args[2:])
	case "server":
		err = runServer(os.Args[2:])
	case "-h", "--help", "help":
		fmt.Print(usage)
		return
	default:
		fmt.Fprintf(os.Stderr, "s2-gdrive: unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		log.Fatal(err)
	}
}
