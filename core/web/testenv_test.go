package web

import "os"

// osLookup / osSetenv / osUnsetenv are thin wrappers around os that the
// runtime_test.go uses via lookupEnv/setEnv/unsetEnv. Keeping them in a
// separate _test.go file keeps the runtime_test.go surface clean while
// still letting the runtime tests manipulate env vars without importing
// os in the file that defines the test types.
func osLookup(key string) (string, bool) {
	v, ok := os.LookupEnv(key)
	return v, ok
}
func osSetenv(key, value string) { os.Setenv(key, value) }
func osUnsetenv(key string)      { os.Unsetenv(key) }
