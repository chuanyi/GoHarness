package main

import (
	"os"
	"path/filepath"
	"time"
)

// scenarioShipped boots the repo's own cordis.tui.yml (the real
// composition, default model) in a scratch home and checks the screen
// comes up with a session. It sends no prompt (no API key needed).
func scenarioShipped(e harnessEnv) error {
	home, _ := os.MkdirTemp(e.work, "home-")
	shipped := harnessEnv{bin: e.bin, cfg: filepath.Join(e.root, "cordis.tui.yml"), root: e.root, work: e.root}
	s, err := shipped.start(home, 100, 34)
	if err != nil {
		return err
	}
	defer s.close()
	defer s.dump("shipped")
	if err := s.waitFor("session: web-", 60*time.Second); err != nil {
		return err
	}
	return s.waitFor("deepseek-flash", 15*time.Second)
}
