package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestTranslationCoverage(t *testing.T) {
	verbs := regexp.MustCompile("%[a-zA-Z%]")
	for src, dst := range englishMessages {
		if dst == "" || !slices.Equal(verbs.FindAllString(src, -1), verbs.FindAllString(dst, -1)) {
			t.Errorf("invalid translation %q -> %q", src, dst)
		}
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		fs := token.NewFileSet()
		f, err := parser.ParseFile(fs, file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != 1 {
				return true
			}
			name, ok := call.Fun.(*ast.Ident)
			if !ok || name.Name != "tr" {
				return true
			}
			if lit, ok := call.Args[0].(*ast.BasicLit); ok {
				key, _ := strconv.Unquote(lit.Value)
				if _, found := englishMessages[key]; !found {
					t.Errorf("%s: missing translation %q", fs.Position(lit.Pos()), key)
				}
			}
			return true
		})
	}
}

func TestDesktopLanguageChange(t *testing.T) {
	before := useEnglish.Load()
	defer useEnglish.Store(before)
	useLanguage("en")
	if tr("退出 GoHarness") != "Quit GoHarness" || tr(string(inspectorFiles)) != "File" || tr(settingsCredentials) != "Credentials" {
		t.Fatal("English labels unavailable")
	}
	if got := fmt.Sprintf(tr("在 %s 中新建会话"), "项目 文件"); got != "New session in 项目 文件" {
		t.Fatalf("translated user input %q", got)
	}
	if got := connectionText("当前使用启动环境 API_KEY，请修改或移除该变量并重启", "API_KEY"); !strings.Contains(got, "environment variable API_KEY") {
		t.Fatal(got)
	}
	if got := connectionText("连接测试: HTTP 429 [rate_limit] 请求过于频繁，请稍后重试", ""); got != "Connection test: HTTP 429 [rate_limit] Rate limit reached. Try again later." {
		t.Fatal(got)
	}
	useLanguage("zh-Hans")
	if tr("退出 GoHarness") != "退出 GoHarness" || tr("未收录") != "未收录" {
		t.Fatal("source labels unavailable")
	}
}
