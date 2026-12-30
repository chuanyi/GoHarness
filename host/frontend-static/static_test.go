package static

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go-harness/infra/httpserver"
)

// makeDist builds a fake dsh dist layout.
func makeDist(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("index.html", "<html><head></head><body>shell</body></html>")
	write("assets/app.js", "console.log('shell')")
	// 注册 id 是 npm 包名（与目录名不同）——条目 id 必须取它。
	// Fixture must also carry the literal `exports.apply = ` assignment
	// that the dsh tsdown client config emits on every plugin bundle:
	// BuildBootManifest filters non-apply bundles (library packages
	// like ui-primitives/ui-slots) out of the boot manifest, and the
	// filter checks the bytes (host/frontend-static/static.go:247). A
	// bare __ModuleLoader__.load() call without the apply export is
	// treated as a library and skipped, leaving entries empty — that
	// was the pre-existing failure this commit fixes.
	write("plugins/ui-conversation/client.js", `window.__ModuleLoader__.load({ id: "@deepseek-ai/dsh-client-ui-conversation" }); exports.apply = function() {}`)
	write("plugins/ui-sidebar/client.js", `window.__ModuleLoader__.load({}); exports.apply = function() {}`)
	// hmr 是 dsh 开发期热更新插件：目录存在但 boot 清单必须跳过它。
	write("plugins/hmr/client.js", `window.__ModuleLoader__.load({}); exports.apply = function() {}`)
	return dir
}

func boot(t *testing.T, dist string) (*httpserver.Server, string) {
	t.Helper()
	ws := httpserver.New("127.0.0.1", 0)
	s := New(dist, ws)
	ws.RegisterPrefix("/plugins/", s.Handler)
	if err := ws.RegisterFallback(s.Handler); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.TapIndex(s.InjectManifest()); err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = ws.Start(t.Context())
	}()
	select {
	case <-ws.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("server did not bind")
	}
	return ws, "http://" + ws.Addr()
}

func get(t *testing.T, url string) (int, string, http.Header) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), resp.Header
}

func TestIndexServedWithBootManifest(t *testing.T) {
	_, base := boot(t, makeDist(t))
	code, body, _ := get(t, base+"/")
	if code != 200 || !strings.Contains(body, "shell") {
		t.Fatalf("index: %d %q", code, body)
	}
	// 注入的清单包含两个插件，且排除 hmr（dsh 开发期插件，加载它会让
	// 浏览器报 EventSource MIME 错）。
	if !strings.Contains(body, "__DSH_BOOT__") ||
		!strings.Contains(body, "ui-conversation") ||
		!strings.Contains(body, "ui-sidebar") ||
		strings.Contains(body, "hmr") {
		t.Fatalf("boot manifest wrong: %q", body)
	}
	// entries 必须是数组（官方客户端 manifest.ts 校验 Array.isArray；
	// Go 的 nil 切片会序列化成 null，曾导致浏览器白屏），且每行带
	// id/url/rev。
	if !strings.Contains(body, `"entries":[`) {
		t.Fatalf("entries must be an array: %q", body)
	}
	if !strings.Contains(body, `"rev":"`) || !strings.Contains(body, `/plugins/??`) {
		t.Fatalf("entry rows must carry combo-form url: %q", body)
	}
	// combo URL terminates with `<id>/client.js\u0026rev=<hash>`. encoding/json
	// HTML-escapes `&` to the 6-char \u0026 Unicode escape inside the
	// injected <script> payload (it would otherwise be ambiguous to a
	// naive HTML parser); the body literally contains the 10-char
	// sequence `\u0026rev=`. The browser's JSON.parse() then converts
	// the escape back to `&` when reading the boot manifest, so the
	// URL the script tag ultimately fetches is the canonical `&`-form.
	if !strings.Contains(body, `client.js\u0026rev=`) {
		t.Fatalf("entry rows must carry combo url with rev hash: %q", body)
	}
	// 条目 id 必须是 bundle 注册的包名（浏览器按 id 匹配注册）。
	if !strings.Contains(body, `@deepseek-ai/dsh-client-ui-conversation`) {
		t.Fatalf("entry id must be the registered package name: %q", body)
	}
}

func TestPluginBundleAndAssetsServed(t *testing.T) {
	_, base := boot(t, makeDist(t))
	if code, body, _ := get(t, base+"/plugins/ui-conversation/client.js"); code != 200 || !strings.Contains(body, "ModuleLoader") {
		t.Fatalf("plugin bundle: %d %q", code, body)
	}
	if code, body, _ := get(t, base+"/assets/app.js"); code != 200 || !strings.Contains(body, "shell") {
		t.Fatalf("asset: %d %q", code, body)
	}
}

func TestSpaFallbackForUnknownRoutes(t *testing.T) {
	_, base := boot(t, makeDist(t))
	code, body, _ := get(t, base+"/some/spa/route")
	if code != 200 || !strings.Contains(body, "shell") {
		t.Fatalf("spa fallback: %d %q", code, body)
	}
}

func TestUnknownPluginResource404(t *testing.T) {
	_, base := boot(t, makeDist(t))
	// 未知 /plugins/* 资源 → 404（dsh serveBundle 语义），而非 SPA 兜底。
	if code, _, _ := get(t, base+"/plugins/nope/client.js"); code != http.StatusNotFound {
		t.Fatalf("unknown plugin bundle: %d, want 404", code)
	}
	// hmr 的确切探测路径（EventSource GET /plugins/events）同样 404，
	// HEAD 也走同一条分支。
	resp, err := http.Head(base + "/plugins/events")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("HEAD /plugins/events: %d, want 404", resp.StatusCode)
	}
}

func TestTraversalBlocked(t *testing.T) {
	_, base := boot(t, makeDist(t))
	code, _, _ := get(t, base+"/../secret.txt")
	if code != http.StatusForbidden {
		t.Fatalf("traversal: %d, want 403", code)
	}
}

func TestNonGetRejected(t *testing.T) {
	_, base := boot(t, makeDist(t))
	resp, err := http.Post(base+"/", "text/plain", strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d, want 405", resp.StatusCode)
	}
}

// TestComboBundleServed exercises the dsh combo URL convention: every entry in
// the boot manifest is emitted as `/plugins/??<id>/client.js\u0026rev=<rev>` (not
// the direct `/plugins/<id>/client.js` form). The browser's client-modules
// chunkUrl (system.ts:47-59) only knows how to derive lazy-chunk URLs from
// combo-form entries, so direct-form URLs throw "client-modules: cannot
// resolve chunk" on first lazy import (e.g. ui-sidebar-terminal's
// client.terminal.js → "新建终端" tab crash).
//
// serveComboBundle unpacks the first resource after `/??` and serves the
// underlying file. This test pins both halves: manifest emits combo form,
// and GET on the combo URL returns 200 with the bundle bytes.
func TestComboBundleServed(t *testing.T) {
	_, base := boot(t, makeDist(t))
	// 1. manifest shape: every entry must use combo form. encoding/json
	// HTML-escapes the `&` separator inside the injected <script> payload
	// (it would otherwise break naive HTML parsers), so the body literally
	// contains `\u0026rev=`. Pin both the `/??` opener and the escaped
	// separator.
	code, body, _ := get(t, base+"/")
	if code != 200 {
		t.Fatalf("index: %d", code)
	}
	if !strings.Contains(body, `/plugins/??@deepseek-ai/dsh-client-ui-conversation/client.js\u0026rev=`) {
		t.Fatalf("entry url not in combo form: %q", body)
	}
	// 2. combo GET must return the bundle bytes (200), not 404. The request
	// uses a literal `&` because the browser constructs URLs unescaped.
	code, cbody, _ := get(t, base+"/plugins/??@deepseek-ai/dsh-client-ui-conversation/client.js&rev=abc")
	if code != 200 || !strings.Contains(cbody, "ModuleLoader") {
		t.Fatalf("combo bundle: %d %q", code, cbody)
	}
	// 3. combo pointing at an unregistered id is 404
	code, _, _ = get(t, base+"/plugins/??nope/client.js&rev=x")
	if code != http.StatusNotFound {
		t.Fatalf("combo with unknown id: %d, want 404", code)
	}
	// 4. multi-resource combo (id1/file,id2/file) is rejected — go-harness
	// only ever emits single-resource combos; rejecting silently-served
	// partial bundles keeps the contract honest.
	code, _, _ = get(t, base+"/plugins/??@deepseek-ai/dsh-client-ui-conversation/client.js,ui-sidebar/client.js&rev=x")
	if code != http.StatusNotFound {
		t.Fatalf("multi-resource combo should 404: %d", code)
	}
	// 5. lazy-import chunk URL: /plugins/<id>/<chunk>?rev=<rev> is what
	// the browser's chunkUrl emits when a bundle does `await import()`. The
	// server must resolve the npm-name path back to the directory and serve
	// the chunk file. Without this branch, every lazy import 404s on the
	// chunk and the slot entry crashes (this was the user-reported
	// "\u65b0\u5efa\u7ec8\u7aef" bug).
	code, _, _ = get(t, base+"/plugins/@deepseek-ai/dsh-client-ui-conversation/client.js?rev=abc")
	if code != 200 {
		t.Fatalf("chunk url (npm name) should 200, got %d", code)
	}
	// 6. chunk with directory name still works (legacy / direct form, useful
	// for in-process tests that bypass the npm-name protocol).
	code, _, _ = get(t, base+"/plugins/ui-conversation/client.js?rev=abc")
	if code != 200 {
		t.Fatalf("chunk url (dir name) should 200, got %d", code)
	}
}

// TestComboBundleTraversalBlocked: the combo URL parser routes the resource
// through s.resolve(), which rejects paths that escape dist/. A request with
// enough `..` segments to climb above dist must 403 (forbidden).
// `/plugins/??../index.html` resolves to `dist/index.html` which is inside
// dist — that's a 200, not a 403. Two levels of `..` actually escape:
// `/plugins/??../../etc/passwd` resolves to `<dist-parent>/etc/passwd`,
// which s.resolve() rejects.
func TestComboBundleTraversalBlocked(t *testing.T) {
	_, base := boot(t, makeDist(t))
	code, _, _ := get(t, base+"/plugins/??../../etc/passwd&rev=x")
	if code != http.StatusForbidden {
		t.Fatalf("combo traversal: %d, want 403", code)
	}
}

// dsh 0.1.7 client/shortcuts exports its plugin as a Service class
// (`module.exports = ShortcutsService`), not `exports.apply`. The boot
// manifest must follow the package's `dsh.client` declaration when
// package.json sits next to the bundle; missing it left the `shortcuts`
// service unprovided and 25 UI entries (layout, workspace, chat, ...) never
// activated.
func TestBootManifestFollowsDshClientDeclaration(t *testing.T) {
	dist := makeDist(t)
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(dist, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("plugins/shortcuts/client.js", `window.__ModuleLoader__.load({ id: "@deepseek-ai/dsh-client-shortcuts" }); module.exports = ShortcutsService;`)
	write("plugins/shortcuts/package.json", `{"name":"@deepseek-ai/dsh-client-shortcuts","dsh":{"client":{"platform":"web"}}}`)
	// A library bundle that happens to contain `exports.apply = ` is still
	// excluded when its package.json declares no dsh.client.
	write("plugins/ui-primitives/client.js", `window.__ModuleLoader__.load({ id: "@deepseek-ai/dsh-client-ui-primitives" }); exports.apply = helper;`)
	write("plugins/ui-primitives/package.json", `{"name":"@deepseek-ai/dsh-client-ui-primitives"}`)

	s := New(dist, httpserver.New("127.0.0.1", 0))
	ids := map[string]bool{}
	for _, e := range s.BuildBootManifest().Entries {
		ids[e.ID] = true
	}
	if !ids["@deepseek-ai/dsh-client-shortcuts"] {
		t.Fatalf("Service-class plugin with dsh.client must be a boot entry: %v", ids)
	}
	if ids["@deepseek-ai/dsh-client-ui-primitives"] {
		t.Fatalf("package without dsh.client must not be a boot entry: %v", ids)
	}
	// Bundles without a package.json keep the exports.apply heuristic.
	if !ids["@deepseek-ai/dsh-client-ui-conversation"] {
		t.Fatalf("fallback heuristic lost a plugin: %v", ids)
	}
}
