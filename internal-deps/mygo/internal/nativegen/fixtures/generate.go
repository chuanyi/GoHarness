//go:build ignore

// Run go run generate.go here to refresh the native generator test fixtures.
package main

import (
	"log"

	"github.com/egoist/mygo/internal/nativegen"
)

func main() {
	for _, dir := range []string{"language", "motion", "places"} {
		if _, err := nativegen.Generate(dir); err != nil {
			log.Fatal(err)
		}
	}
}
