package fs

import "strings"

// languageExtensions is dsh util/code-language LANGUAGE_EXTENSIONS: the
// file-extension table behind the read card's persisted `lang` hint.
var languageExtensions = map[string][]string{
	"typescript":     {"ts", "tsx", "mts", "cts"},
	"javascript":     {"js", "jsx", "mjs", "cjs"},
	"shellscript":    {"sh", "bash", "zsh"},
	"fish":           {"fish"},
	"json":           {"json", "jsonc", "jsonl", "ndjson", "ipynb"},
	"csv":            {"csv"},
	"python":         {"py", "pyw", "pyi"},
	"ruby":           {"rb", "rake", "gemspec"},
	"go":             {"go"},
	"rust":           {"rs"},
	"java":           {"java"},
	"c":              {"c", "h"},
	"cpp":            {"cc", "cpp", "cxx", "hh", "hpp", "hxx"},
	"csharp":         {"cs"},
	"kotlin":         {"kt", "kts"},
	"swift":          {"swift"},
	"php":            {"php"},
	"yaml":           {"yaml", "yml"},
	"toml":           {"toml"},
	"ini":            {"ini", "conf", "cfg", "properties"},
	"dotenv":         {"env"},
	"log":            {"log"},
	"diff":           {"diff", "patch"},
	"http":           {"http"},
	"markdown":       {"md", "markdown"},
	"mdx":            {"mdx"},
	"rst":            {"rst"},
	"latex":          {"tex", "sty", "cls"},
	"bibtex":         {"bib"},
	"asciidoc":       {"adoc"},
	"html":           {"html", "htm", "xhtml"},
	"css":            {"css"},
	"scss":           {"scss"},
	"less":           {"less"},
	"sql":            {"sql"},
	"xml":            {"xml", "xsd", "xsl", "xslt", "plist", "svg"},
	"lua":            {"lua"},
	"bat":            {"bat", "cmd"},
	"powershell":     {"ps1", "psm1", "psd1"},
	"r":              {"r"},
	"julia":          {"jl"},
	"dart":           {"dart"},
	"scala":          {"scala"},
	"clojure":        {"clj", "cljs", "edn"},
	"erlang":         {"erl", "hrl"},
	"elixir":         {"ex", "exs"},
	"haskell":        {"hs"},
	"fsharp":         {"fs", "fsi", "fsx"},
	"vb":             {"vb"},
	"perl":           {"pl", "pm"},
	"verilog":        {"v"},
	"system-verilog": {"sv", "svh"},
	"graphql":        {"graphql", "gql"},
	"proto":          {"proto"},
	"hcl":            {"tf", "tfvars", "hcl"},
	"nix":            {"nix"},
	"vue":            {"vue"},
	"svelte":         {"svelte"},
	"make":           {"makefile", "mk"},
	"cmake":          {"cmake"},
	"groovy":         {"gradle", "groovy"},
}

// readLangByExtension: suffixes that name themselves better than their
// language's short name (dsh READ_LANG_BY_EXTENSION).
var readLangByExtension = map[string]string{
	"tsx": "tsx", "jsx": "jsx", "tf": "tf", "tfvars": "tfvars", "gradle": "gradle",
}

// shortByLanguage is dsh SHORT_BY_LANGUAGE for the languages whose short
// name differs from the language id; any other language is its own.
var shortByLanguage = map[string]string{
	"typescript": "ts", "javascript": "js", "shellscript": "sh", "python": "py",
	"ruby": "rb", "rust": "rs", "csharp": "cs", "dotenv": "env", "markdown": "md",
	"latex": "tex", "bibtex": "bib", "asciidoc": "adoc", "powershell": "ps1",
	"julia": "jl", "clojure": "clj", "erlang": "erl", "elixir": "ex",
	"haskell": "hs", "fsharp": "fs", "perl": "pl", "verilog": "v",
	"system-verilog": "sv",
}

var languageByExtension = func() map[string]string {
	out := map[string]string{}
	for lang, exts := range languageExtensions {
		for _, ext := range exts {
			out[ext] = lang
		}
	}
	return out
}()

// readLangHintForPath is dsh readLangHintForPath: the read card's short
// language id for a path's extension, or "" when unrecognized.
func readLangHintForPath(path string) string {
	base := path[strings.LastIndexAny(path, `/\`)+1:]
	dot := strings.LastIndexByte(base, '.')
	if dot < 0 {
		return ""
	}
	ext := strings.ToLower(base[dot+1:])
	lang, ok := languageByExtension[ext]
	if !ok {
		return ""
	}
	if v, ok := readLangByExtension[ext]; ok {
		return v
	}
	if v, ok := shortByLanguage[lang]; ok {
		return v
	}
	return lang
}
