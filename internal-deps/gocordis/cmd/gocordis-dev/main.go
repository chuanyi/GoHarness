// gocordis-dev is the development supervisor CLI: it watches Go sources
// under the working directory, rebuilds on change, and restarts the app
// binary (docs/01-loader-design.md §7). Config-level hot reload inside the
// app is handled by loader.Watch.
package main

import (
	"flag"
	"log"
	"os"
	"path/filepath"

	"gocordis/dev"
)

func main() {
	dir := flag.String("dir", ".", "source root to watch")
	out := flag.String("out", filepath.Join(os.TempDir(), "gocordis-dev-app"), "build output binary")
	flag.Parse()

	s := &dev.Supervisor{
		Dir:  *dir,
		Out:  *out,
		Args: flag.Args(),
	}
	if err := s.Start(); err != nil {
		log.Fatal(err)
	}
}
