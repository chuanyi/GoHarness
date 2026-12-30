// Package main demonstrates the <markdown> element and the Markdown component.
//
// To build and run:
//
//	go run ../../cmd/tui generate markdown.gsx
//	go run .
package main

import (
	"fmt"
	"os"

	tui "github.com/grindlemire/go-tui"
)

//go:generate go run ../../cmd/tui generate markdown.gsx

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintf(os.Stderr, "Usage: %s <markdown-file.md>\n", os.Args[0])
		os.Exit(1)
	}

	data, err := os.ReadFile(os.Args[1])
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error reading %s: %v\n", os.Args[1], err)
		os.Exit(1)
	}

	app, err := tui.NewApp(
		tui.WithRootComponent(Viewer(string(data))),
		// Mouse reporting is left off so the terminal keeps native text
		// selection and OSC 8 link clicking. Full-screen mode then enables
		// alternate-scroll, so the mouse wheel still scrolls (the terminal
		// sends arrow keys, which the keymap handles).
		tui.WithoutMouse(),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	defer app.Close()

	if err := app.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
