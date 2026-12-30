package boot

import (
	"crypto/sha256"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"go-harness/util/atomicfile"
	"gocordis/loader"
)

// Config separates the selected file from the writable loader profile.
type Config struct {
	Path    string
	bundled bool
}

// ResolveConfig never probes the workspace for implicit defaults.
func ResolveConfig(fs *flag.FlagSet, name string) (Config, error) {
	path := os.Getenv("GOHARNESS_CONFIG")
	explicit := path != ""
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "config" {
			path = f.Value.String()
			explicit = true
		}
	})
	if !explicit {
		exe, err := os.Executable()
		if err != nil {
			return Config{}, fmt.Errorf("无法定位程序，请指定 -config: %w", err)
		}
		path = filepath.Join(filepath.Dir(exe), name)
	}
	if path == "" {
		return Config{}, fmt.Errorf("-config 需要指定配置文件路径")
	}
	abs, err := filepath.Abs(path)
	return Config{Path: abs, bundled: !explicit}, err
}

// Prepare runs under OwnHome. gocordis logs missing includes and continues,
// and can write back to its input. Validate before mounting any plugins and
// give bundled profiles a private writable copy per installation and revision.
func (c Config) Prepare() (string, error) {
	files := map[string][]byte{}
	digest := sha256.New()
	_, _ = fmt.Fprintln(digest, c.Path)
	root := filepath.Dir(c.Path)
	var read func(string) error
	var visit func([]loader.Entry) error
	visit = func(entries []loader.Entry) error {
		for _, e := range entries {
			if e.Disabled {
				continue
			}
			if e.Include != "" {
				if c.bundled && !filepath.IsLocal(e.Include) {
					return fmt.Errorf("随包 include 必须位于配置目录内: %s", e.Include)
				}
				if err := read(filepath.Join(root, e.Include)); err != nil {
					return err
				}
			} else if e.Group {
				if err := visit(e.Entries); err != nil {
					return err
				}
			}
		}
		return nil
	}
	read = func(path string) error {
		if data, ok := files[path]; ok {
			if data == nil {
				return fmt.Errorf("配置循环引用: %s", path)
			}
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("无法读取配置，请检查路径、权限或重新解压完整目录: %w", err)
		}
		entries, err := loader.ParseEntries(data)
		if err != nil {
			return fmt.Errorf("配置 %s 的 YAML 格式错误，请修正或重新解压: %w", path, err)
		}
		if len(entries) == 0 {
			return fmt.Errorf("配置 %s 为空，请检查文件", path)
		}
		files[path] = nil
		if err := visit(entries); err != nil {
			return err
		}
		files[path] = data
		_, _ = fmt.Fprintf(digest, "%s %x\n", path, sha256.Sum256(data))
		return nil
	}
	if err := read(c.Path); err != nil {
		return "", err
	}
	if !c.bundled {
		return c.Path, nil
	}
	dir := filepath.Join(ResolveHome().Dir, "profiles", fmt.Sprintf("%x", digest.Sum(nil)[:12]))
	for path, data := range files {
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return "", err
		}
		dst := filepath.Join(dir, rel)
		if _, err := os.Stat(dst); err == nil {
			continue
		} else if !os.IsNotExist(err) {
			return "", err
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
			return "", err
		}
		if err := atomicfile.WriteFile(dst, data); err != nil {
			return "", fmt.Errorf("无法保存用户配置 %s: %w", dst, err)
		}
	}
	active := Config{Path: filepath.Join(dir, filepath.Base(c.Path))}
	return active.Prepare()
}
