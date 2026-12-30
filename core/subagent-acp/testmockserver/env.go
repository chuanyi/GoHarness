package testmockserver

import (
	"os"
	"strconv"
)

// osGetenv is the default getenv implementation, factored out so
// tests can stub it via the package-level `getenv` variable.
func osGetenv(key string) string { return os.Getenv(key) }

// strconvParseBool is the default parseBool implementation.
func strconvParseBool(v string) (bool, error) { return strconv.ParseBool(v) }
