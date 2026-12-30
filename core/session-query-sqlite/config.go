// Config validation + defaulting.

package sessionquerysqlite

import (
	"fmt"
	"os"
	"strings"
)

// homeProvider is the boot home service shape (an interface avoids a boot
// import cycle).
type homeProvider interface {
	DirPath() string
}

// ResolveConfig maps a cordis.yml config map to a validated
// ResolvedConfig. Invalid configs fail-fast at Apply() so a wrong
// deployment cannot serve corrupt searches. homeDir (the boot home
// service, "" when absent) backs ${GOHARNESS_HOME} when the variable is
// unset — otherwise the default path would expand to the drive root.
func resolveConfig(raw any, homeDir string) (ResolvedConfig, error) {
	cfg := ResolvedConfig{
		Path:         "",
		OpenAt:       OpenAtStartup,
		JournalMode:  JournalWal,
		DefaultLimit: DefaultLimit,
		MaxLimit:     MaxLimit,
		SnippetChars: DefaultSnippetChars,
	}
	if m, ok := raw.(map[string]any); ok {
		if s, ok := m["path"].(string); ok {
			// Expand ${VAR} / $VAR references against the ambient env
			// (gocordis does not pre-expand env vars in YAML values).
			cfg.Path = expandPath(s, homeDir)
		}
		if cfg.Path == "" {
			return cfg, fmt.Errorf("path must not be blank")
		}
		if s, ok := m["openAt"].(string); ok {
			switch OpenAt(s) {
			case OpenAtStartup, OpenAtFirstSearch, OpenAtNever:
				cfg.OpenAt = OpenAt(s)
			default:
				return cfg, fmt.Errorf("openAt is not supported: %s", s)
			}
		}
		if s, ok := m["journalMode"].(string); ok {
			mode := JournalMode(strings.ToLower(s))
			switch mode {
			case JournalWal, JournalDelete, JournalTruncate, JournalPersist:
				cfg.JournalMode = mode
			default:
				return cfg, fmt.Errorf("journalMode is not supported: %s", s)
			}
		}
		if n, ok := m["defaultLimit"].(int); ok && n > 0 {
			cfg.DefaultLimit = n
		}
		if n, ok := m["maxLimit"].(int); ok && n > 0 {
			cfg.MaxLimit = n
		}
		if cfg.DefaultLimit > cfg.MaxLimit {
			return cfg, fmt.Errorf("defaultLimit must be <= maxLimit")
		}
		if n, ok := m["snippetChars"].(int); ok && n > 0 {
			cfg.SnippetChars = n
		}
	} else if raw == nil {
		return cfg, fmt.Errorf("path is required (set cordis.yml config.path)")
	} else {
		return cfg, fmt.Errorf("invalid config type")
	}
	return cfg, nil
}

// expandPath expands env references in a configured path; an unset
// GOHARNESS_HOME resolves to homeDir (boot's default ~/.go-harness).
func expandPath(s, homeDir string) string {
	return os.Expand(s, func(key string) string {
		if v, ok := os.LookupEnv(key); ok && v != "" {
			return v
		}
		if key == "GOHARNESS_HOME" {
			return homeDir
		}
		return ""
	})
}
