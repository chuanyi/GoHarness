// Package static is the Go port of @deepseek-ai/dsh-host-frontend-static
// (144 LOC): the SPA dist server that claims the webserver fallback seat —
// path traversal → 403, miss → index.html with 200, unknown extension →
// octet-stream, non-GET/HEAD → 405 — plus the __DSH_BOOT__ manifest
// injection tap (dsh client-modules host half).
//
// The dist layout mirrors the dsh build output:
//
//	<dist>/
//	  index.html, assets/*          (vite shell)
//	  plugins/<id>/client.js        (tsdown plugin bundles)
//
// The boot manifest is derived from the plugin bundles found under
// plugins/: __DSH_BOOT__ = { rev, modules: [], plugins: [{id, url, rev}] }.
package static

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"gocordis/cordis"
	"gocordis/loader"

	"go-harness/infra/httpserver"
)

// BootGraph is the __DSH_BOOT__ wire shape (client/modules/src/client/
// manifest.ts WebBootGraph): { rev, entries: [...], batches: [...] }.
// Entries must marshal as an array — never null (the browser validates
// Array.isArray). Batches are the initial-load groups: every entry id must
// appear in exactly one batch (the dsh parser throws otherwise); each batch
// carries { phase, url, rev, entries }.
type BootGraph struct {
	Rev     string      `json:"rev"`
	Entries []BootEntry `json:"entries"`
	Batches []BootBatch `json:"batches"`
}

// BootBatch is one initial-load group (WebBootBatch). The vite shell reads
// `phase` to decide parser-blocking vs advisory preload (bootstrap → blocking
// <script src> before the module shell; application → modulepreload hints);
// `entries` are the entry ids that batch URL bundles together.
type BootBatch struct {
	Phase   string   `json:"phase"` // "bootstrap" | "application"
	URL     string   `json:"url"`
	Rev     string   `json:"rev"`
	Entries []string `json:"entries"`
}

// BootEntry is one graph row (WebBootEntry): id == package name, url =
// '/plugins/??<id>/client.js&rev=<rev>' (dsh single-resource combo URL),
// rev = content hash. Immediately marks stage-one prefetch: the bundle
// script loads (registering its factory) before any plugin materializes —
// required because a factory's synchronous require can only resolve
// already-registered bundles.
//
// The URL MUST be combo-form, not the direct `/plugins/<id>/client.js` form:
// the browser-side chunkUrl in client-modules/system.ts only knows how to
// derive lazy-chunk URLs by stripping the `/??` resource + `&rev=` suffix
// from the entry URL. Direct URLs would throw
// "client-modules: cannot resolve chunk ..." on the first lazy import (e.g.
// ui-sidebar-terminal's client.terminal.js → "新建终端" tab crash).
// We never serve multi-resource combos (one URL per batch), but the
// `/??` form is the only one the browser parser understands; the
// single-resource case is served by serveComboBundle below.
type BootEntry struct {
	ID          string `json:"id"`
	URL         string `json:"url"`
	Rev         string `json:"rev"`
	Immediately bool   `json:"immediately,omitempty"`
}

// Server serves one dist directory.
type Server struct {
	dist string
	ws   *httpserver.Server
	// idToDir maps npm package names (e.g. "@deepseek-ai/dsh-client-ui-
	// sidebar-terminal") to dist directory names (e.g. "ui-sidebar-terminal").
	// Populated lazily by `ensureIDMap` from a one-time scan of
	// dist/plugins/*/client.js (reading each bundle's `__ModuleLoader__.load
	// ({id: ...})` line). dsh URLs are keyed by the npm name; go-harness
	// stores bundles under directory names that don't necessarily match
	// (tsdown emits `@deepseek-ai/dsh-client-ui-sidebar-terminal` as id but
	// the package directory is `ui-sidebar-terminal`). Both combo URLs
	// (`/plugins/??<id>/client.js&rev=...`) and chunk URLs (`/plugins/<id>/
	// <chunk>?rev=...`) must be translated back to the directory name when
	// serving from disk.
	idToDir     map[string]string
	idToDirOnce sync.Once
	idToDirErr  error
}

// New builds the static server for a dist directory.
func New(dist string, ws *httpserver.Server) *Server {
	abs, err := filepath.Abs(dist)
	if err != nil {
		abs = dist
	}
	return &Server{dist: abs, ws: ws}
}

// resolve guards against path traversal and maps to an absolute file path.
func (s *Server) resolve(urlPath string) (string, error) {
	rel := strings.TrimPrefix(urlPath, "/")
	p := filepath.Join(s.dist, filepath.FromSlash(rel))
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	root := s.dist + string(filepath.Separator)
	if !strings.HasPrefix(abs, root) && abs != s.dist {
		return "", fmt.Errorf("traversal")
	}
	return abs, nil
}

// ensureIDMap lazily scans dist/plugins/*/ and builds the npm-name →
// directory-name map. Called from every combo/chunk request handler; the
// sync.Once makes the scan exactly-once for the lifetime of the server.
// On scan error the map stays nil and resolvePackageName returns ""
// (every combo request 404s — better than serving wrong bytes).
func (s *Server) ensureIDMap() (map[string]string, error) {
	s.idToDirOnce.Do(func() {
		s.idToDir = make(map[string]string)
		dir := filepath.Join(s.dist, "plugins")
		entries, err := os.ReadDir(dir)
		if err != nil {
			s.idToDirErr = err
			return
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			name := e.Name()
			bundlePath := filepath.Join(dir, name, "client.js")
			id := bundleID(bundlePath)
			if id == "" {
				id = name // bundleID parse failed — fall back to dir name
			}
			// Last writer wins on collisions, but dsh never ships two
			// bundles registering the same npm id.
			s.idToDir[id] = name
		}
	})
	return s.idToDir, s.idToDirErr
}

// resolvePackageName returns the dist directory name for an npm package id
// (e.g. "@deepseek-ai/dsh-client-ui-sidebar-terminal" → "ui-sidebar-terminal").
// Returns "" if no bundle registers this id. The combo/chunk URL handlers
// use this to translate dsh's npm-keyed URLs into go-harness's
// directory-keyed on-disk layout.
func (s *Server) resolvePackageName(id string) string {
	m, err := s.ensureIDMap()
	if err != nil {
		return ""
	}
	return m[id]
}

// Handler routes: /plugins/* and /assets/* as files; unknown /plugins/*
// resources 404 (dsh serveBundle semantics); everything else falls through
// to the SPA index (the dsh frontend-static contract).
func (s *Server) Handler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// dsh combo URL: `/plugins/??<id>/client.js&rev=<rev>` (single-resource;
	// see BuildBootManifest). Detected via the raw request URI because Go's
	// url.Parse strips the second `?` (it treats it as the query
	// separator): `r.URL.Path` becomes just `/plugins/` and the resource
	// lands in `r.URL.RawQuery`. We accept both literal `??` and the
	// `%3F%3F`-encoded form (Chrome encodes `?` in script src paths).
	if comboResource := comboResourceFromRequest(r); comboResource != "" {
		s.serveComboResource(w, r, comboResource)
		return
	}
	// dsh chunk URL: `/plugins/<id>/<file>?rev=<rev>` (lazy import). The
	// browser's chunkUrl (system.ts:47-59) emits this from combo-form entry
	// URLs, so every lazy import lands here. `<id>` is the npm package
	// name; if a bundle with that id exists in our id-to-dir map, we
	// translate the URL to the directory-keyed on-disk path. Without this
	// branch, `/plugins/@deepseek-ai/...` paths fall through to the direct
	// resolve below which 404s (the directory is named `ui-sidebar-terminal`,
	// not `@deepseek-ai/dsh-client-ui-sidebar-terminal`).
	if pkgDir, ok := s.matchChunkURL(r.URL.Path); ok {
		s.serveChunkFromDir(w, r, pkgDir, r.URL.Path)
		return
	}
	p, err := s.resolve(r.URL.Path)
	if err != nil {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	info, err := os.Stat(p)
	if err == nil && !info.IsDir() {
		s.serveFile(w, r, p)
		return
	}
	// 未知 /plugins/* 资源 → 404（dsh serveBundle 语义，含 /plugins/ 目录
	// 本身）；只有非 /plugins 路径才吃 SPA index.html 兜底。
	if strings.HasPrefix(r.URL.Path, "/plugins/") {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	// SPA fallback: index.html with the injected boot manifest.
	idx := filepath.Join(s.dist, "index.html")
	data, err := os.ReadFile(idx)
	if err != nil {
		http.Error(w, "index.html not built", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(s.ws.ApplyIndexTaps(data))
}

// comboResourceFromRequest unpacks the resource portion of one combo URL
// (`/plugins/??<resource>&rev=<rev>`). Returns "" if the request is not a
// combo URL. The combo marker can appear as:
//   - literal `??` in `r.RequestURI` (Go HTTP client, some browsers)
//   - percent-encoded `%3F%3F` in `r.RequestURI` (Chrome script-src path)
//   - decoded `??` in `r.URL.Path` (when the client percent-encoded)
//
// Once detected, we extract `<resource>` by stripping everything up to the
// second `?` (or `%3F`) and stopping at the next `&`. dsh's combo URL
// contract uses `&` (not `?`) as the rev separator because the resource
// list itself doesn't introduce query parameters.
func comboResourceFromRequest(r *http.Request) string {
	uri := r.RequestURI
	// Locate the combo opener. Try literal first, then encoded.
	marker := ""
	if i := strings.Index(uri, "/plugins/??"); i >= 0 {
		marker = "/plugins/??" + uri[i+len("/plugins/??"):]
	} else if i := strings.Index(uri, "/plugins/%3F%3F"); i >= 0 {
		// Decode back to literal form so the resource extraction is uniform.
		marker = "/plugins/??" + uri[i+len("/plugins/%3F%3F"):]
	} else {
		return ""
	}
	// Drop everything up to and including the `??` marker opener.
	resource := strings.TrimPrefix(marker, "/plugins/??")
	// Strip the rev query (`&rev=<hash>`) and beyond.
	if amp := strings.Index(resource, "&"); amp >= 0 {
		resource = resource[:amp]
	}
	// Drop trailing `#fragment` if any (combo URLs shouldn't have one, but
	// be defensive).
	if hash := strings.Index(resource, "#"); hash >= 0 {
		resource = resource[:hash]
	}
	return resource
}

// serveComboResource handles one resolved combo URL resource
// (`<id>/<filename>`). dsh's combo URL convention is `<resource>` =
// comma-joined `<id>/<filename>` items; go-harness only ever emits
// single-resource combos (one URL per BootBatch), so we reject
// multi-resource requests rather than silently serving a partial bundle.
//
// `<id>` is the npm package name (e.g. `@deepseek-ai/dsh-client-ui-
// sidebar-terminal`) — note scoped names contain a literal `/`. The
// resource layout is `<id>/<file>`, e.g.
// `@deepseek-ai/dsh-client-ui-sidebar-terminal/client.js`. To split
// correctly we look for the **last** `/` (the one immediately before
// the filename), then look up the entire preceding segment as the npm
// id. The file lives at `dist/plugins/<dir-name>/<file>` where
// `<dir-name>` is the package's directory name in web-dist (which
// dsh might or might not equal `<id>` — go-harness's build emits the
// short directory form). We translate via the id-to-dir map before the
// resolve() step so traversal rejection still applies.
func (s *Server) serveComboResource(w http.ResponseWriter, r *http.Request, resource string) {
	if resource == "" || strings.Contains(resource, ",") {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	// Reject traversal segments before the id lookup. The combo URL parser
	// strips the `??` opener and `&rev=` suffix from raw RequestURI; `..`
	// in the resource is a clear sign of an attempted escape (legitimate
	// npm package names never contain `..`). 403 (not 404) so the failure
	// mode is consistent with direct URLs that route through resolve().
	if strings.Contains(resource, "..") {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	slash := strings.LastIndex(resource, "/")
	if slash < 0 {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	id := resource[:slash]
	fileName := resource[slash+1:]
	dirName := s.resolvePackageName(id)
	if dirName == "" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	p, err := s.resolve("/plugins/" + dirName + "/" + fileName)
	if err != nil {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	info, err := os.Stat(p)
	if err != nil || info.IsDir() {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	s.serveFile(w, r, p)
}

// matchChunkURL returns true if path is a chunk URL whose first path segment
// after `/plugins/` matches a registered npm package id. The matched
// directory name is the second return value (for serveChunkFromDir).
//
// Match strategy: walk the path one `/` at a time. We try the **longest**
// possible npm id first because npm scoped names look like
// `@scope/pkg-name` and have multiple `/`; we want the entire
// `@scope/pkg-name` to match one registered id, not the leading `@scope`
// alone.
//
// If no registered id matches any prefix, returns ("", false) and the
// caller falls back to the direct resolve path (which serves URLs that
// happen to use directory names directly).
func (s *Server) matchChunkURL(path string) (dirName string, ok bool) {
	const pluginsPrefix = "/plugins/"
	if !strings.HasPrefix(path, pluginsPrefix) {
		return "", false
	}
	rest := strings.TrimPrefix(path, pluginsPrefix)
	// Walk `/`-separated segments from the longest possible npm-id prefix
	// (the entire rest) down to the first segment. Each candidate id is
	// looked up in the map.
	for {
		slash := strings.LastIndex(rest, "/")
		if slash < 0 {
			break
		}
		candidate := rest[:slash]
		if dir := s.resolvePackageName(candidate); dir != "" {
			return dir, true
		}
		rest = rest[:slash]
	}
	return "", false
}

// serveChunkFromDir rewrites a chunk URL whose first segment after
// `/plugins/` is a known npm id to the directory-keyed on-disk path and
// serves it. The path argument is the original `r.URL.Path`; the dirName
// argument is the matched directory from matchChunkURL. The file part is
// everything after the matched npm-id prefix (including all `/`s — npm
// scoped names are the longest match, so the remainder is the chunk file
// path).
func (s *Server) serveChunkFromDir(w http.ResponseWriter, r *http.Request, dirName, path string) {
	const pluginsPrefix = "/plugins/"
	if !strings.HasPrefix(path, pluginsPrefix) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	rest := strings.TrimPrefix(path, pluginsPrefix)
	slash := strings.LastIndex(rest, "/")
	if slash < 0 {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	fileName := rest[slash+1:]
	p, err := s.resolve(pluginsPrefix + dirName + "/" + fileName)
	if err != nil {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	info, err := os.Stat(p)
	if err != nil || info.IsDir() {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	s.serveFile(w, r, p)
}

func (s *Server) serveFile(w http.ResponseWriter, r *http.Request, p string) {
	ext := filepath.Ext(p)
	switch ext {
	case ".js", ".css", ".json", ".map", ".svg", ".png", ".jpg", ".ico", ".woff", ".woff2", ".ttf", ".html":
	default:
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	http.ServeFile(w, r, p)
}

// bootManifestExcludes 是 boot 清单的排除名单：
//   - hmr：dsh 开发期热更新插件（/plugins/events dev SSE 通道），go-harness
//     无此通道——加载它只会让浏览器报 EventSource MIME 错（请求落到 SPA
//     fallback 返回 HTML）。dsh 生产构建同样不含 HMR 行。
//   - webworker-runtime：dsh 部署态的 vite ESM 模块，不是 cordis 插件
//     （plugin 描述符确认无 `dsh.client` 声明）。原 bundle 以 ESM 写出，
//     强塞进经典 `<script src>` 会触发 Unexpected token 'export'。
//   - agent-team：客户端包构建时 require("@deepseek-ai/dsh-experimental-
//     agent-team/remote")，但 dsh 仓库的 agent-team/lib 没有 typert 远程
//     产物——包 package.json 声明了 `./remote` 导出但 build 没产物。go-harness
//     没接入 agent-team，先从 graph 剔除直到上游补齐。
//   - inspector：chrome devtools inspector，需要 dsh 的 host 端 inspector
//     服务（cordis plugin `host-inspector`）做 CDP 转发；go-harness 没接入，
//     浏览器加载报 "Host bootstrap is missing"。
//   - directory-picker：DSH 用 host 的 directory-picker seam（auto/browse/
//     native 三选一），go-harness 暂时只装 browse 后端（host/directory-picker-
//     browse），native 后端未实现。两个 UI 插件同时注册同一 slot 时同优先级互
//     踩报 "single slot ... already has a registration"，所以只剔 native 客户端
//     bundle；browse 客户端保留以占据 directory-flow slot。
//
// 匹配按目录名前缀（package id 通常是 @deepseek-ai/<dir> 或 @deepseek-ai/
// dsh-<dir> 之一，substring 足够消歧）。
var bootManifestExcludes = []string{
	"hmr",
	"webworker-runtime",
	"agent-team",
	"inspector",
	"ui-directory-picker-native",
}

// BuildBootManifest scans plugins/*/client.js and derives the wire graph
// (dsh client-modules host half): every entry carries id/url/rev, and the
// entries array never marshals as null. The entry id MUST be the id the
// bundle registers via __ModuleLoader__.load (the npm package name, e.g.
// @deepseek-ai/dsh-client-ui-conversation) — the browser loader matches
// registrations by id.
//
// URL form: each entry emits a single-resource combo URL
// `/plugins/??<id>/client.js&rev=<rev>` (see BootEntry doc). The browser's
// client-modules chunkUrl (system.ts:47-59) can only derive lazy-chunk
// URLs from combo-form entries; direct-form URLs throw on first lazy
// import (e.g. ui-sidebar-terminal's client.terminal.js).
//
// Batches: the new dsh parser requires every entry id to appear in exactly one
// initial-load batch (else throw). dsh partitions entries into combo URLs of
// bounded length; we don't ship multi-resource combos (one URL per entry), so
// each entry gets its own one-element batch. Phase is "bootstrap" for
// @deepseek-ai/dsh-client-modules (the module-system bundle the shell calls
// __ModuleLoader__.create() against), "application" for everything else.
func (s *Server) BuildBootManifest() BootGraph {
	m := BootGraph{Rev: "go-harness", Entries: []BootEntry{}, Batches: []BootBatch{}}
	dir := filepath.Join(s.dist, "plugins")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return m
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	for _, name := range names {
		if isExcluded(name) {
			continue
		}
		path := filepath.Join(dir, name, "client.js")
		// Skip bundles that are not cordis plugins (e.g. ui-primitives, ui-slots,
		// store, webworker-runtime — pure libraries). The cordis loader throws
		// "invalid plugin, expect function or object with an apply method" for these.
		if !isBootEntry(filepath.Join(dir, name), path) {
			continue
		}
		rev := fileRev(path)
		id := bundleID(path)
		if id == "" {
			id = name // 解析失败回退目录名（dsh 哲学：宁可响亮失败，不静默跳过）
		}
		// Combo URL form (dsh convention): `/plugins/??<id>/client.js&rev=<rev>`.
		// The `<id>` MUST be the npm package name (e.g.
		// `@deepseek-ai/dsh-client-ui-sidebar-terminal`), NOT the directory
		// name. The browser's chunkUrl (system.ts:47-59) checks
		// `resource !== `${row.id}/client.js`` — `row.id` is the package
		// name the bundle registered via `__ModuleLoader__.load({id: ...})`,
		// and the URL resource path must match byte-for-byte. Emitting the
		// directory name (e.g. `ui-sidebar-terminal`) makes the check fail
		// with "cannot resolve chunk" on the first lazy import (e.g.
		// `client.terminal.js` for the "新建终端" tab → "slot entry crashed
		// in sidebar.right.pane.tab"). The npm-scoped id contains `@` and
		// `/` which are valid in URL paths but require raw-RequestURI
		// parsing on the server (Go's url.Parse strips everything after
		// the first `?`, so the resource ends up in RawQuery).
		url := "/plugins/??" + id + "/client.js&rev=" + rev
		// 全部预取（dsh 按包声明分阶；我们保守起见全量注册，避免工厂内
		// require 撞上未加载的依赖）。
		m.Entries = append(m.Entries, BootEntry{ID: id, URL: url, Rev: rev, Immediately: true})
		phase := "application"
		if id == "@deepseek-ai/dsh-client-modules" {
			phase = "bootstrap"
		}
		m.Batches = append(m.Batches, BootBatch{
			Phase:   phase,
			URL:     url,
			Rev:     rev,
			Entries: []string{id},
		})
	}
	return m
}

// isBootEntry reports whether the bundle in pluginDir is a cordis plugin the
// browser boots. The authority is the package's `dsh.client` declaration
// (dsh client-modules manifest.ts), which build-web-dist.sh copies next to
// the bundle as package.json: a plugin may export `apply` or be a Service
// class (`module.exports = ShortcutsService`, dsh 0.1.7 client/shortcuts),
// so byte-sniffing the bundle misses the latter. Without a package.json (a
// web-dist built before the copy step) fall back to the `exports.apply = `
// heuristic.
func isBootEntry(pluginDir, bundlePath string) bool {
	data, err := os.ReadFile(filepath.Join(pluginDir, "package.json"))
	if err != nil {
		return hasApplyExport(bundlePath)
	}
	var pkg struct {
		Dsh struct {
			Client json.RawMessage `json:"client"`
		} `json:"dsh"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return hasApplyExport(bundlePath)
	}
	c := bytes.TrimSpace(pkg.Dsh.Client)
	return len(c) > 0 && !bytes.Equal(c, []byte("null"))
}

// hasApplyExport reports whether the bundle exports a cordis plugin apply
// function (the cordis loader rejects any bundle missing this with a loud
// "invalid plugin" error, so we filter at the manifest level rather than
// letting the cordis loader throw at runtime).
//
// We test for the literal `exports.apply = ` assignment that the dsh tsdown
// client config emits on every plugin bundle; library bundles (ui-primitives,
// ui-slots, store, webworker-runtime) lack this assignment and must be skipped.
func hasApplyExport(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return bytes.Contains(data, []byte("exports.apply = "))
}

// bundleID extracts the __ModuleLoader__.load registration id from a
// bundle (the id is the npm package name, not the directory name).
func bundleID(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	m := bundleIDRe.FindSubmatch(data)
	if m == nil {
		return ""
	}
	return string(m[1])
}

var bundleIDRe = regexp.MustCompile(`id:\s*"([^"]+)"`)

func fileRev(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:4])
}

// InjectManifest is the legacy single-row tap (just __DSH_BOOT__) — kept for
// the historical record. Replaced by InjectBootScripts after the 2026-09
// web-frontend re-sync: the new vite shell reads `window.__ModuleLoader__`
// synchronously, so the queue facade must be installed alongside the graph.
func (s *Server) InjectManifest() func([]byte) []byte {
	return func(b []byte) []byte {
		m := s.BuildBootManifest()
		raw, err := json.Marshal(m)
		if err != nil {
			return b
		}
		script := fmt.Sprintf("<script>window.__DSH_BOOT__ = %s;</script>", raw)
		return []byte(strings.Replace(string(b), "</head>", script+"</head>", 1))
	}
}

// queueFacadeIIFE is the exact dsh `__ModuleLoader__` queue script. The vite shell
// `Bp.run` reads `globalThis.__ModuleLoader__` synchronously at the top of its
// `run()` method and throws `window.__ModuleLoader__ bootstrap facade is missing`
// if absent. The facade captures plugin `load()` calls into a pending queue
// until the bootstrap bundle's `create()` materializes the module system; from
// that point onward the facade is replaced by the module system's own `load`.
//
// Mirrors `@deepseek-ai/dsh-client-modules/src/index.ts#bootInjections` so the
// browser-side wire contract matches dsh exactly — every change here must be
// paired with an upstream dsh review.
const queueFacadeIIFE = `(()=>{
const pendingQueue=[];
window.__ModuleLoader__={
  mode:"queue",
  pendingQueue,
  load(registration){pendingQueue.push(registration)},
  create(options){
    if(this.mode!=="queue")throw new Error("client-modules: window.__ModuleLoader__.create called after module-system boot");
    const index=pendingQueue.findIndex(registration=>registration.id==="@deepseek-ai/dsh-client-modules");
    const registration=pendingQueue[index];
    if(registration===undefined)throw new Error("client-modules: HTML did not preload @deepseek-ai/dsh-client-modules/client.js");
    pendingQueue.splice(index,1);
    const exports=registration.factory(specifier=>{
      throw new Error("client-modules: @deepseek-ai/dsh-client-modules/client.js requested external \""+specifier+"\" before the module system existed");
    });
    if(typeof exports!=="object"||exports===null||typeof exports.createClientModuleSystem!=="function"||typeof exports.apply!=="function"){
      throw new Error("client-modules: @deepseek-ai/dsh-client-modules/client.js did not export the bootstrap module face");
    }
    return exports.createClientModuleSystem(this,{id:registration.id,exports},options);
  }
};
})()`

// InjectBootScripts builds the index tap that installs the dsh boot protocol
// the new web-dist expects:
//
//  1. `__ModuleLoader__` queue facade (inline) — the vite shell `Bp.run` first
//     reads this global synchronously; missing → `bootstrap facade is missing`.
//  2. `<script src="/plugins/modules/client.js">` for @deepseek-ai/dsh-client-modules
//     — the only "bootstrap" batch dsh ships; the shell calls `create()` BEFORE
//     `prefetchImmediateTier()`, so the bundle must already be queued.
//  3. `__DSH_BOOT__` (delegated to InjectManifest) — graph rows the shell
//     reads after create() to know which `<id>` is the immediately tier.
//
// All three are inserted before `</head>` so they execute before the vite
// shell's `<script type="module">` (which is parser-deferred). The plugin
// rev comes from the live bundle hash so cache-busting stays correct.
func (s *Server) InjectBootScripts() func([]byte) []byte {
	return func(b []byte) []byte {
		m := s.BuildBootManifest()
		var bootstrapSrc string
		for _, e := range m.Entries {
			if e.ID == "@deepseek-ai/dsh-client-modules" {
				bootstrapSrc = e.URL
				break
			}
		}
		var sb strings.Builder
		sb.WriteString("<script>")
		sb.WriteString(queueFacadeIIFE)
		sb.WriteString("</script>")
		if bootstrapSrc != "" {
			sb.WriteString(`<script src="`)
			sb.WriteString(bootstrapSrc)
			sb.WriteString(`"></script>`)
		}
		raw, err := json.Marshal(m)
		if err == nil {
			fmt.Fprintf(&sb, "<script>window.__DSH_BOOT__ = %s;</script>", raw)
		}
		script := sb.String()
		return []byte(strings.Replace(string(b), "</head>", script+"</head>", 1))
	}
}

// isExcluded returns true if the plugin directory name matches any prefix
// in bootManifestExcludes (substring match; dsh package ids are
// `@deepseek-ai/<dir>` for client packages, and the directory basename
// uniquely identifies the plugin).
func isExcluded(dirName string) bool {
	for _, prefix := range bootManifestExcludes {
		if strings.Contains(dirName, prefix) {
			return true
		}
	}
	return false
}

func init() { loader.Register("frontend-static", Plugin()) }

// Plugin mounts the SPA server: claims the fallback seat, serves
// /plugins/*, and installs the manifest injection tap.
func Plugin() *cordis.Plugin {
	return &cordis.Plugin{
		Name:   "frontend-static",
		Inject: []string{"webServer"},
		Apply: func(ctx *cordis.Context, config any) error {
			dist := "./web-dist"
			if m, ok := config.(map[string]any); ok {
				if d, ok := m["dist"].(string); ok && d != "" {
					dist = d
				}
			}
			if dir, ok := cordis.GetAs[string](ctx, "configDir"); ok && !filepath.IsAbs(dist) {
				dist = filepath.Join(dir, dist)
			}
			ws, ok := cordis.GetAs[*httpserver.Server](ctx, "webServer")
			if !ok {
				return fmt.Errorf("frontend-static: webServer service missing")
			}
			s := New(dist, ws)
			ws.RegisterPrefix("/plugins/", s.Handler)
			if err := ws.RegisterFallback(s.Handler); err != nil {
				return err
			}
			_, err := ws.TapIndex(s.InjectBootScripts())
			return err
		},
	}
}
