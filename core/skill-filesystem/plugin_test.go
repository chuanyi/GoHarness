// Wire + behavior tests for skill-filesystem.
package skillfilesystem_test

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gocordis/cordis"

	"go-harness/core/skill"
	skillfilesystem "go-harness/core/skill-filesystem"
)

// writeSkill writes one markdown file under root with the given name
// (without the .md extension).
func writeSkill(t *testing.T, root, name, body string) {
	t.Helper()
	path := filepath.Join(root, name+".md")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("WriteFile %s: %v", path, err)
	}
}

// TestListReadsKebabCaseSkills verifies the provider scans *.md files
// in the root and exposes them by kebab-case name.
func TestListReadsKebabCaseSkills(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "alpha", "First skill description.\n\nBody line.\n")
	writeSkill(t, dir, "beta", "Second skill description.\n\nMore body.\n")
	// Skip files with non-kebab-case identifiers.
	writeSkill(t, dir, "Invalid_Name", "not a kebab name\n")
	// Skip non-md files.
	if err := os.WriteFile(filepath.Join(dir, "raw.txt"), []byte("not markdown"), 0o644); err != nil {
		t.Fatal(err)
	}

	p := skillfilesystem.NewLocalProvider("filesystem", dir)
	defs := p.List()
	if len(defs) != 2 {
		t.Fatalf("want 2 definitions, got %d", len(defs))
	}
	if defs[0].Name != "alpha" || defs[1].Name != "beta" {
		t.Errorf("order/contents: %+v", defs)
	}
	if defs[0].Description != "First skill description." {
		t.Errorf("alpha description: %q", defs[0].Description)
	}
	if !contains(defs[1].Content, "More body.") {
		t.Errorf("beta body: %q", defs[1].Content)
	}
	if defs[0].Provider != "filesystem" {
		t.Errorf("provider label: %q", defs[0].Provider)
	}
	if !defs[0].Invocation.ModelInvocable || !defs[0].Invocation.UserInvocable {
		t.Errorf("invocation defaults: %+v", defs[0].Invocation)
	}
}

// TestEmptyRootReturnsEmpty verifies the provider tolerates a
// non-existent or empty root (returns nil).
func TestEmptyRootReturnsEmpty(t *testing.T) {
	p := skillfilesystem.NewLocalProvider("filesystem", filepath.Join(t.TempDir(), "missing"))
	if got := p.List(); len(got) != 0 {
		t.Errorf("missing root: want empty, got %+v", got)
	}
}

// TestFrontmatterStripped ensures a `---\n…\n---\n` prefix is
// removed before the description/body split.
func TestFrontmatterStripped(t *testing.T) {
	dir := t.TempDir()
	body := "---\nname: stub\n---\nMy description.\n\nBody.\n"
	writeSkill(t, dir, "fronty", body)
	defs := skillfilesystem.NewLocalProvider("filesystem", dir).List()
	if len(defs) != 1 {
		t.Fatalf("want 1, got %d", len(defs))
	}
	if defs[0].Description != "My description." {
		t.Errorf("description: %q", defs[0].Description)
	}
	if contains(defs[0].Content, "name: stub") {
		t.Errorf("frontmatter should be stripped from body: %q", defs[0].Content)
	}
	if !contains(defs[0].Content, "Body.") {
		t.Errorf("body missing: %q", defs[0].Content)
	}
}

// TestMultiParagraphDescriptionJoinsLines verifies multi-line first
// paragraphs collapse into a single space-joined description.
func TestMultiParagraphDescriptionJoinsLines(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "multi", "First line.\nSecond line.\n\nBody.\n")
	defs := skillfilesystem.NewLocalProvider("filesystem", dir).List()
	if len(defs) != 1 {
		t.Fatalf("want 1, got %d", len(defs))
	}
	if defs[0].Description != "First line. Second line." {
		t.Errorf("description: %q", defs[0].Description)
	}
}

func contains(s, substr string) bool {
	for i := 0; i+len(substr) <= len(s); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// ─── S2-2 surface: YAML frontmatter, single-paragraph body, multi-root ───

// TestSingleParagraphFileHasBody is the S2-0 regression: a skill file
// without a blank line inside it should still expose the full body
// via skills.get (older port returned "\n").
func TestSingleParagraphFileHasBody(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "single", "Echo the user's input verbatim.\n")
	defs := skillfilesystem.NewLocalProvider("filesystem", dir).List()
	if len(defs) != 1 {
		t.Fatalf("want 1, got %d", len(defs))
	}
	if defs[0].Description != "Echo the user's input verbatim." {
		t.Errorf("description: %q", defs[0].Description)
	}
	if !contains(defs[0].Content, "Echo the user's input verbatim.") {
		t.Errorf("body should preserve the full text, got %q", defs[0].Content)
	}
}

// TestFrontmatterDescriptionOverrides is the canonical frontmatter
// shape: `description:` replaces the first-paragraph-derived value.
func TestFrontmatterDescriptionOverrides(t *testing.T) {
	dir := t.TempDir()
	body := "---\ndescription: Hand-written summary.\n---\nThis is the body.\n"
	writeSkill(t, dir, "fm", body)
	defs := skillfilesystem.NewLocalProvider("filesystem", dir).List()
	if len(defs) != 1 {
		t.Fatalf("want 1, got %d", len(defs))
	}
	if defs[0].Description != "Hand-written summary." {
		t.Errorf("description override failed: %q", defs[0].Description)
	}
	if !contains(defs[0].Content, "This is the body.") {
		t.Errorf("body missing: %q", defs[0].Content)
	}
	if defs[0].Invocation.ModelInvocable != true || defs[0].Invocation.UserInvocable != true {
		t.Errorf("invocation defaults not preserved: %+v", defs[0].Invocation)
	}
}

// TestFrontmatterDisableModelInvocation — `disable-model-invocation: true`
// flips ModelInvocable to false; `false` (or absent) keeps the default.
func TestFrontmatterDisableModelInvocation(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "no-model", "---\ndisable-model-invocation: true\n---\nbody\n")
	defs := skillfilesystem.NewLocalProvider("filesystem", dir).List()
	if defs[0].Invocation.ModelInvocable != false {
		t.Errorf("expected ModelInvocable=false, got %+v", defs[0].Invocation)
	}
	if defs[0].Invocation.UserInvocable != true {
		t.Errorf("UserInvocable should remain default true, got %+v", defs[0].Invocation)
	}
}

// TestFrontmatterUserInvocableFalse — `user-invocable: false` flips
// the user-invocable bit; the model can still auto-call it.
func TestFrontmatterUserInvocableFalse(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "no-user", "---\nuser-invocable: false\n---\nbody\n")
	defs := skillfilesystem.NewLocalProvider("filesystem", dir).List()
	if defs[0].Invocation.UserInvocable != false {
		t.Errorf("expected UserInvocable=false, got %+v", defs[0].Invocation)
	}
	if defs[0].Invocation.ModelInvocable != true {
		t.Errorf("ModelInvocable should remain default true, got %+v", defs[0].Invocation)
	}
}

// TestFrontmatterAllFields — all three keys together; the body and
// description both come from the frontmatter.
func TestFrontmatterAllFields(t *testing.T) {
	dir := t.TempDir()
	body := "---\ndescription: short\ndisable-model-invocation: true\nuser-invocable: false\n---\nfull body\n"
	writeSkill(t, dir, "all", body)
	defs := skillfilesystem.NewLocalProvider("filesystem", dir).List()
	if defs[0].Description != "short" {
		t.Errorf("description: %q", defs[0].Description)
	}
	if defs[0].Invocation.ModelInvocable || defs[0].Invocation.UserInvocable {
		t.Errorf("both flags should be false, got %+v", defs[0].Invocation)
	}
	if !contains(defs[0].Content, "full body") {
		t.Errorf("body: %q", defs[0].Content)
	}
}

// TestFrontmatterInvalidYAMLFallsBack — bad YAML must not refuse to
// load the file; the file-derived defaults take over.
func TestFrontmatterInvalidYAMLFallsBack(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "bad", "---\n: not yaml :: at all\n---\nReal body.\n")
	defs := skillfilesystem.NewLocalProvider("filesystem", dir).List()
	if len(defs) != 1 {
		t.Fatalf("want 1, got %d", len(defs))
	}
	if defs[0].Description != "Real body." {
		t.Errorf("description should fall back to first paragraph: %q", defs[0].Description)
	}
	if defs[0].Invocation.ModelInvocable != true || defs[0].Invocation.UserInvocable != true {
		t.Errorf("invocation defaults lost: %+v", defs[0].Invocation)
	}
}

// TestFrontmatterUnclosedFenceTreatsFileAsBody — a `---` opening
// without a matching close falls back to the whole file as body, so
// the user does not lose their skill to a typo.
func TestFrontmatterUnclosedFenceTreatsFileAsBody(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "open", "---\nno closer\nReal description.\n")
	defs := skillfilesystem.NewLocalProvider("filesystem", dir).List()
	if len(defs) != 1 {
		t.Fatalf("want 1, got %d", len(defs))
	}
	if !contains(defs[0].Content, "Real description.") {
		t.Errorf("body should include the unclosed-frontmatter text: %q", defs[0].Content)
	}
}

// TestFrontmatterEmptyIsHarmless — opening + closing with no keys is
// equivalent to absent frontmatter.
func TestFrontmatterEmptyIsHarmless(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "empty-fm", "---\n---\nFirst paragraph.\n\nBody.\n")
	defs := skillfilesystem.NewLocalProvider("filesystem", dir).List()
	if defs[0].Description != "First paragraph." {
		t.Errorf("description: %q", defs[0].Description)
	}
	if !contains(defs[0].Content, "Body.") {
		t.Errorf("body: %q", defs[0].Content)
	}
}

// TestLongDescriptionTruncated — a 500+ char first paragraph is
// truncated to 240 chars (dsh catalogDescriptionMaxLength default).
func TestLongDescriptionTruncated(t *testing.T) {
	dir := t.TempDir()
	long := strings.Repeat("a", 500) + "."
	writeSkill(t, dir, "long", long+"\n\nbody\n")
	defs := skillfilesystem.NewLocalProvider("filesystem", dir).List()
	if len(defs[0].Description) > 240 {
		t.Errorf("description should be truncated to ≤240 chars, got %d", len(defs[0].Description))
	}
}

// TestLongFrontmatterDescriptionTruncated — same cap on the
// frontmatter description override.
func TestLongFrontmatterDescriptionTruncated(t *testing.T) {
	dir := t.TempDir()
	long := strings.Repeat("z", 500)
	writeSkill(t, dir, "long-fm", "---\ndescription: "+long+"\n---\nbody\n")
	defs := skillfilesystem.NewLocalProvider("filesystem", dir).List()
	if len(defs[0].Description) > 240 {
		t.Errorf("frontmatter description should be truncated to ≤240 chars, got %d", len(defs[0].Description))
	}
}

// TestSourceLabelMatchesProvider — the Summary.Source and Provider
// fields both reflect the LocalProvider's name, so a downstream
// front-end can render a per-source pill.
func TestSourceLabelMatchesProvider(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "alpha", "First.\n")
	defs := skillfilesystem.NewLocalProvider("project-dsh", dir).List()
	if defs[0].Source != "project-dsh" || defs[0].Provider != "project-dsh" {
		t.Errorf("source/provider label drift: %+v", defs[0].Summary)
	}
}

// TestParseFilePreservesCRLFLines — Windows-authored files with CRLF
// line endings should not be mis-parsed (the first paragraph still
// covers the right lines, body retains the trailing \r).
func TestParseFilePreservesCRLFLines(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "crlf", "First.\r\n\r\nBody.\r\n")
	defs := skillfilesystem.NewLocalProvider("filesystem", dir).List()
	if defs[0].Description != "First." {
		t.Errorf("description: %q", defs[0].Description)
	}
	if !contains(defs[0].Content, "Body.") {
		t.Errorf("body: %q", defs[0].Content)
	}
}

// ─── S2-8 surface: resourceBase + folder-style skills ───

// TestSingleFileSkillHasResourceBaseRootDir — for a `foo.md` skill
// the resourceBase is the absolute path of the containing root so
// the model can reach sibling directories like scripts/.
func TestSingleFileSkillHasResourceBaseRootDir(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "alpha", "First.\n")
	defs := skillfilesystem.NewLocalProvider("filesystem", dir).List()
	if len(defs) != 1 {
		t.Fatalf("want 1, got %d", len(defs))
	}
	absRoot, _ := filepath.Abs(dir)
	if defs[0].ResourceBase != absRoot {
		t.Errorf("resourceBase = %q, want %q", defs[0].ResourceBase, absRoot)
	}
}

// TestFolderStyleSkillHasResourceBaseDir — for a `foo/SKILL.md` skill
// the resourceBase is the absolute path of the foo/ directory.
func TestFolderStyleSkillHasResourceBaseDir(t *testing.T) {
	root := t.TempDir()
	skillDir := filepath.Join(root, "deploy")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"),
		[]byte("Deploy the service.\n\nBody.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Add a sibling resource so the model has something to read.
	if err := os.WriteFile(filepath.Join(skillDir, "rollout.sh"),
		[]byte("#!/bin/sh\necho rolling out\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	defs := skillfilesystem.NewLocalProvider("filesystem", root).List()
	if len(defs) != 1 {
		t.Fatalf("want 1 folder skill, got %d (names=%v)", len(defs), defs)
	}
	if defs[0].Name != "deploy" {
		t.Errorf("name = %q, want deploy", defs[0].Name)
	}
	absSkill, _ := filepath.Abs(skillDir)
	if defs[0].ResourceBase != absSkill {
		t.Errorf("resourceBase = %q, want %q", defs[0].ResourceBase, absSkill)
	}
}

// TestSingleFileSkillExposesAbsolutePath — dsh v0.1.6-alpha.2 parity
// (skill-catalog.ts:81 + types.ts:226): the wire shape carries
// Summary.Path when the filesystem provider has a real file path.
// For a single-file `foo.md` skill, Path is the absolute path of the
// `.md` file itself.
func TestSingleFileSkillExposesAbsolutePath(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "alpha", "First.\n")
	defs := skillfilesystem.NewLocalProvider("filesystem", dir).List()
	if len(defs) != 1 {
		t.Fatalf("want 1, got %d", len(defs))
	}
	want, _ := filepath.Abs(filepath.Join(dir, "alpha.md"))
	if defs[0].Path != want {
		t.Errorf("path = %q, want %q", defs[0].Path, want)
	}
}

// TestFolderStyleSkillExposesAbsolutePath — folder-style skills
// expose the absolute path of the SKILL.md file inside the skill
// directory (not the resourceBase directory itself).
func TestFolderStyleSkillExposesAbsolutePath(t *testing.T) {
	root := t.TempDir()
	skillDir := filepath.Join(root, "deploy")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"),
		[]byte("Deploy the service.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	defs := skillfilesystem.NewLocalProvider("filesystem", root).List()
	if len(defs) != 1 {
		t.Fatalf("want 1 folder skill, got %d", len(defs))
	}
	want, _ := filepath.Abs(filepath.Join(skillDir, "SKILL.md"))
	if defs[0].Path != want {
		t.Errorf("path = %q, want %q", defs[0].Path, want)
	}
}

// TestMixedLayoutCoexists — root with both `foo.md` and `bar/SKILL.md`
// yields two skills with distinct resourceBases.
func TestMixedLayoutCoexists(t *testing.T) {
	root := t.TempDir()
	writeSkill(t, root, "single", "Single.\n")
	folderDir := filepath.Join(root, "foldered")
	if err := os.MkdirAll(folderDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folderDir, "SKILL.md"),
		[]byte("Foldered.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	defs := skillfilesystem.NewLocalProvider("filesystem", root).List()
	if len(defs) != 2 {
		t.Fatalf("want 2 skills, got %d", len(defs))
	}
	absRoot, _ := filepath.Abs(root)
	absFolder, _ := filepath.Abs(folderDir)
	byName := map[string]string{}
	for _, d := range defs {
		byName[d.Name] = d.ResourceBase
	}
	if byName["single"] != absRoot {
		t.Errorf("single.resourceBase = %q, want %q", byName["single"], absRoot)
	}
	if byName["foldered"] != absFolder {
		t.Errorf("foldered.resourceBase = %q, want %q", byName["foldered"], absFolder)
	}
}

// TestFolderWithoutSkillMdisIgnored — a folder that does NOT contain
// SKILL.md is not a skill.
func TestFolderWithoutSkillMdisIgnored(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "not-a-skill"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "not-a-skill", "README.md"),
		[]byte("not the magic name"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeSkill(t, root, "real-skill", "Real skill.\n")
	defs := skillfilesystem.NewLocalProvider("filesystem", root).List()
	if len(defs) != 1 || defs[0].Name != "real-skill" {
		t.Errorf("expected only real-skill, got %+v", defs)
	}
}

// TestFolderKebabCaseEnforced — folder names must follow the kebab-
// case grammar (same rule that applies to file names).
func TestFolderKebabCaseEnforced(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"ok-name", "Bad_Name", "trailing-", "-leading"} {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"),
			[]byte("body\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	defs := skillfilesystem.NewLocalProvider("filesystem", root).List()
	if len(defs) != 1 || defs[0].Name != "ok-name" {
		t.Errorf("expected only ok-name, got %+v", defs)
	}
}

// ─── S2-2.5 surface: fsnotify watcher + Registry.Reload() ───

// TestWatcherPicksUpNewSkill writes a .md file after the provider has
// already been registered, then waits for the debounced Reload and
// asserts the new skill appears in the registry. The debounce is
// 200ms in production; the test waits up to 10s to absorb Windows
// fsnotify's setup latency (ReadDirectoryChangesW).
func TestWatcherPicksUpNewSkill(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "alpha", "First description.\n\nbody alpha\n")

	ctx := cordis.New()
	reg := skill.NewRegistry()
	reg.BindContext(ctx)

	// Subscribe BEFORE Register so the initial emit is counted.
	var fired int32
	cordis.On(ctx, skill.ChangeEvent, func(_ struct{}) {
		atomic.AddInt32(&fired, 1)
	})

	reg.Register(skillfilesystem.NewLocalProvider("filesystem", dir))
	if got := atomic.LoadInt32(&fired); got != 1 {
		t.Fatalf("Register should fire exactly once, got %d", got)
	}
	if got := len(reg.List()); got != 1 {
		t.Fatalf("initial catalog: want 1, got %d", got)
	}

	if err := skillfilesystem.WatchRootForTest(ctx, reg, "filesystem", dir); err != nil {
		t.Fatalf("WatchRootForTest: %v", err)
	}

	// Give fsnotify a moment to attach the kernel notification before
	// we write. On Windows ReadDirectoryChangesW can drop events that
	// arrive during setup.
	time.Sleep(300 * time.Millisecond)

	// Drop a new skill into the watched dir.
	writeSkill(t, dir, "beta", "Second description.\n\nbody beta\n")

	// Wait up to 10s for the watcher to fire Reload (count goes from
	// 1 to ≥ 2).
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if atomic.LoadInt32(&fired) >= 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if atomic.LoadInt32(&fired) < 2 {
		t.Fatalf("watcher never fired skills/change (fired=%d)", fired)
	}
	names := reg.List()
	gotNames := make([]string, 0, len(names))
	for _, s := range names {
		gotNames = append(gotNames, s.Name)
	}
	if !contains(strings.Join(gotNames, ","), "beta") {
		t.Errorf("expected 'beta' in catalog after watcher fired, got %v", gotNames)
	}
}

// TestWatcherIgnoresNonMdFiles — fsnotify emits events for atomic-write
// temp files; the watcher must skip anything that is not a .md file.
func TestWatcherIgnoresNonMdFiles(t *testing.T) {
	dir := t.TempDir()
	ctx := cordis.New()
	reg := skill.NewRegistry()
	reg.BindContext(ctx)

	var fired int32
	cordis.On(ctx, skill.ChangeEvent, func(_ struct{}) {
		atomic.AddInt32(&fired, 1)
	})

	reg.Register(skillfilesystem.NewLocalProvider("filesystem", dir))
	baseline := atomic.LoadInt32(&fired) // expect 1 (initial Register)

	if err := skillfilesystem.WatchRootForTest(ctx, reg, "filesystem", dir); err != nil {
		t.Fatalf("WatchRootForTest: %v", err)
	}
	time.Sleep(300 * time.Millisecond)

	// Write a non-.md file
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("ignore me"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Wait; skills/change must NOT fire beyond the initial Register.
	time.Sleep(800 * time.Millisecond)
	if got := atomic.LoadInt32(&fired); got != baseline {
		t.Errorf("watcher fired on non-.md file (fired=%d, baseline=%d)", got, baseline)
	}
}

// TestRegistryReload rebuilds and fires change — direct API check.
func TestRegistryReload(t *testing.T) {
	ctx := cordis.New()
	reg := skill.NewRegistry()
	reg.BindContext(ctx)
	var fired int
	cordis.On(ctx, skill.ChangeEvent, func(_ struct{}) { fired++ })
	reg.Register(&providerStub{name: "x", defs: []skill.Definition{{Summary: skill.Summary{Name: "a"}}}})
	if fired != 1 {
		t.Fatalf("Register should fire once, got %d", fired)
	}
	reg.Reload()
	if fired != 2 {
		t.Errorf("Reload should fire once, got %d", fired)
	}
}

type providerStub struct {
	name string
	defs []skill.Definition
}

func (p *providerStub) ProviderName() string     { return p.name }
func (p *providerStub) Rank() int                { return 0 }
func (p *providerStub) List() []skill.Definition { return p.defs }
