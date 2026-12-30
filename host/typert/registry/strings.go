package typertregistry

// Tiny string helpers used by registry.go's toSlash / toDot. Centralized
// so tests can override and so registry.go stays free of stdlib strings
// (which is purely cosmetic — strings.Replace / strings.IndexAny are
// fine; we just keep imports minimal).

// hasDot reports whether s contains a "." character.
func hasDot(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '.' {
			return true
		}
	}
	return false
}

// hasSlash reports whether s contains a "/" character.
func hasSlash(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '/' {
			return true
		}
	}
	return false
}

// replaceDot returns s with each "." replaced by "/".
func replaceDot(s string) string {
	out := make([]byte, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '.' {
			out[i] = '/'
		} else {
			out[i] = s[i]
		}
	}
	return string(out)
}

// replaceSlash returns s with each "/" replaced by ".".
func replaceSlash(s string) string {
	out := make([]byte, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '/' {
			out[i] = '.'
		} else {
			out[i] = s[i]
		}
	}
	return string(out)
}
