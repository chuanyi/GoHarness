// gocordis runs a cordis application from a config file — the Go
// counterpart of the upstream `node .../cordis/bin.js` launcher: it mounts
// the loader, reads ./cordis.yml, watches it (plus includes)
// for hot reload, and tears the whole tree down gracefully on Ctrl+C.
//
// Usage: gocordis [-watch] [config.yml]   (default: ./cordis.yml)
package main

import (
	"flag"
	"log"
	"os"
	"os/signal"

	"gocordis/cordis"
	"gocordis/loader"
)

func main() {
	watch := flag.Bool("watch", true, "reload the config and includes on change")
	flag.Parse()
	config := "cordis.yml"
	if flag.NArg() > 0 {
		config = flag.Arg(0)
	}

	ctx := cordis.New()
	l := loader.New(ctx)
	if err := l.LoadFile(config); err != nil {
		log.Fatal(err)
	}
	if *watch {
		if _, err := l.Watch(loader.WatchOptions{}); err != nil {
			log.Fatal(err)
		}
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	<-sig
	if err := ctx.Dispose(); err != nil {
		log.Print(err)
	}
}
