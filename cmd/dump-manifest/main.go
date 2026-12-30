package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
)

func main() {
	resp, err := http.Get("http://127.0.0.1:3080/")
	if err != nil {
		fmt.Fprintln(os.Stderr, "get:", err)
		os.Exit(1)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	fmt.Println("=== first 500 chars ===")
	fmt.Println(string(body[:500]))
	fmt.Println("=== last 500 chars ===")
	fmt.Println(string(body[len(body)-500:]))
	fmt.Println("=== contains __DSH_BOOT__:", contains(body, "__DSH_BOOT__"))
}

func contains(b []byte, s string) bool {
	for i := 0; i+len(s) <= len(b); i++ {
		if string(b[i:i+len(s)]) == s {
			return true
		}
	}
	return false
}
