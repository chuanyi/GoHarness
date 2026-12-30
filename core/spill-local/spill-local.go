// Package spilllocal is the Go port of @deepseek-ai/dsh-spill-local: the
// host-filesystem spill backend. Files land under <root>/session-<hash>/
// with unpredictable names, exclusive owner-only writes, and a private
// root — a spilled tool result must not be readable by other local users
// or redirectable via a planted symlink.
//
// Windows note: 0600/0700 modes are advisory (ACLs govern); the exclusive
// create still defeats planted targets.
package spilllocal

import (
	"path/filepath"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/core/spill"
)

// Store is the local-filesystem spill backend (dsh LocalSpillStore).
type Store struct {
	root string
}

// NewStore creates the backend with an explicit root ("" → lazy private
// temp default).
func NewStore(root string) *Store {
	if root == "" {
		root = PrivateRoot()
	}
	return &Store{root: root}
}

// Root returns the resolved spill root.
func (s *Store) Root() string { return s.root }

// SaveText persists the full content verbatim to a session-scoped private
// file (dsh LocalSpillStore.saveText).
func (s *Store) SaveText(input spill.SaveText) (spill.Ref, error) {
	path, bytes, err := saveTextFile(s.root, input.Owner.SessionID, input.SuggestedName, input.Content)
	if err != nil {
		return spill.Ref{}, err
	}
	return spill.Ref{
		Locator:       path,
		Bytes:         bytes,
		RetrievalHint: "Use read with offset/limit, or grep this path to search within it.",
	}, nil
}

func init() { loader.Register("spill-local", Plugin()) }

// Plugin mounts the spillStore service (dsh: LocalSpillStore extends
// SpillStore, service "spillStore").
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name: "spill-local",
		Apply: func(ctx *cordis.Context, config any) error {
			root := ""
			if m, ok := config.(map[string]any); ok {
				if r, ok := m["root"].(string); ok && r != "" {
					abs, err := filepath.Abs(r)
					if err != nil {
						return err
					}
					root = abs
				}
			}
			_, err := ctx.Provide("spillStore", NewStore(root), nil)
			return err
		},
	}
}
