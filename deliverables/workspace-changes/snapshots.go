package workspacechanges

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
)

// The lease is created and locked before publishing its second name inside
// the instance. A marker copied into another directory is not a lease.
type snapshots struct {
	base, dir *os.Root
	id        string
	lease     *os.File
}

var (
	instanceName = regexp.MustCompile("^[0-9a-f]{32}$")
	sessionName  = regexp.MustCompile("^session-[0-9a-f]{32}$")
	indexName    = regexp.MustCompile("^index-[0-9]+$")
	bucketName   = regexp.MustCompile("^[0-9a-f]{2}$")
	objectName   = regexp.MustCompile("^([0-9a-f]{38}|[0-9a-f]{62}|tmp_obj_[a-zA-Z0-9]+)$")
	captureName  = regexp.MustCompile("^[0-9a-f]{40}$")
)

func randomID() string {
	var b [16]byte
	rand.Read(b[:])
	return fmt.Sprintf("%x", b)
}

func openDir(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || reparse(info) {
		return nil, fmt.Errorf("unsafe snapshot directory %q", name)
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	actual, err := child.Stat(".")
	if err != nil || !os.SameFile(info, actual) {
		_ = child.Close()
		return nil, fmt.Errorf("snapshot directory changed: %s", name)
	}
	return child, nil
}

func entries(dir *os.Root) ([]string, error) {
	f, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return f.Readdirnames(-1)
}

func openSnapshots(temp string, warn func(string)) (*snapshots, error) {
	parent, err := os.OpenRoot(temp)
	if err != nil {
		return nil, err
	}
	defer func() { _ = parent.Close() }()
	if err = createPrivate(filepath.Join(temp, privateName())); err != nil {
		return nil, err
	}
	base, err := openDir(parent, privateName())
	if err != nil {
		return nil, err
	}
	// Check the pinned directory itself, not a second lookup of the path.
	if err = checkPrivate(base); err != nil {
		_ = base.Close()
		return nil, err
	}
	s := &snapshots{base: base, id: randomID()}
	names, err := entries(base)
	if err != nil {
		_ = base.Close()
		return nil, err
	}
	for _, name := range names {
		if instanceName.MatchString(name) {
			old := &snapshots{base: base, id: name}
			if err := old.recover(); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, errBusy) {
				warn("workspace-changes: recover " + name + ": " + err.Error())
			}
		}
	}
	if err := s.create(); err != nil {
		if s.dir != nil {
			_ = s.dir.Close()
			err = errors.Join(err, base.Remove(s.id))
		}
		if s.lease != nil {
			_ = s.lease.Close()
			err = errors.Join(err, base.Remove(s.id+".lock"))
		}
		_ = base.Close()
		return nil, err
	}
	return s, nil
}

var errBusy = errors.New("snapshot instance active")

func (s *snapshots) marker() string { return "go-harness/workspace-changes/v1 " + s.id }

func (s *snapshots) create() error {
	var err error
	s.lease, err = s.base.OpenFile(s.id+".lock", os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	if err = lockSnapshot(s.lease); err != nil {
		return err
	}
	if _, err = s.lease.WriteString(s.marker()); err != nil {
		return err
	}
	if err = s.base.Mkdir(s.id, 0700); err != nil {
		return err
	}
	s.dir, err = openDir(s.base, s.id)
	if err != nil {
		return err
	}
	return s.base.Link(s.id+".lock", filepath.Join(s.id, "owner"))
}

func (s *snapshots) recover() error {
	var err error
	s.dir, err = openDir(s.base, s.id)
	if err != nil {
		return err
	}
	defer func() { _ = s.dir.Close() }()
	name := s.id + ".lock"
	info, err := s.base.Lstat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || reparse(info) || info.Size() != int64(len(s.marker())) {
		return errors.New("invalid lease")
	}
	s.lease, err = s.base.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() { _ = s.lease.Close() }()
	if err = lockSnapshot(s.lease); err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(s.lease, 128))
	if err != nil || string(data) != s.marker() {
		return errors.New("unknown snapshot format")
	}
	return s.clean()
}

func (s *snapshots) clean() error {
	lease, err := s.lease.Stat()
	if err != nil {
		return err
	}
	for _, file := range []struct {
		root *os.Root
		name string
	}{{s.base, s.id + ".lock"}, {s.dir, "owner"}} {
		info, err := file.root.Lstat(file.name)
		if err != nil || reparse(info) || !os.SameFile(lease, info) {
			return errors.New("snapshot ownership mismatch")
		}
	}
	names, err := entries(s.dir)
	if err != nil {
		return err
	}
	var failures []error
	for _, name := range names {
		if name != "owner" {
			if err := s.removeSession(name); err != nil {
				failures = append(failures, err)
			}
		}
	}
	if len(failures) > 0 {
		return errors.Join(failures...)
	}
	// Keep the lock through unlink so competing collectors cannot claim it.
	if err = s.dir.Remove("owner"); err != nil {
		return err
	}
	_ = s.dir.Close()
	if err = s.base.Remove(s.id); err != nil {
		return err
	}
	return s.base.Remove(s.id + ".lock")
}

func (s *snapshots) newSession() (string, error) {
	if s == nil {
		return "", errors.New("snapshot storage unavailable")
	}
	name := "session-" + randomID()
	if err := s.dir.Mkdir(name, 0700); err != nil {
		return "", err
	}
	if err := s.dir.Link("owner", filepath.Join(name, "owner")); err != nil {
		return "", errors.Join(err, s.dir.Remove(name))
	}
	return filepath.Join(s.dir.Name(), name), nil
}

func (s *snapshots) sessionRoot(name string) (*os.Root, error) {
	if !sessionName.MatchString(name) {
		return nil, fmt.Errorf("unknown snapshot entry %q", name)
	}
	dir, err := openDir(s.dir, name)
	if err != nil {
		return nil, err
	}
	lease, err := s.lease.Stat()
	owner, e := dir.Lstat("owner")
	if err != nil || e != nil || reparse(owner) || !os.SameFile(lease, owner) {
		_ = dir.Close()
		return nil, fmt.Errorf("unverified session %q", name)
	}
	return dir, nil
}

func (s *snapshots) removeSession(name string) error {
	dir, err := s.sessionRoot(name)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	if err = removeContents(dir, "session"); err != nil {
		return err
	}
	if err = dir.Remove("owner"); err != nil {
		return err
	}
	_ = dir.Close()
	return s.dir.Remove(name)
}

// Only unlink known leaves, relative to pinned directories. Never recurse
// into arbitrary content (including .git), or follow junctions and links.
func removeTree(parent *os.Root, name, kind string) error {
	dir, err := openDir(parent, name)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	if err = removeContents(dir, kind); err != nil {
		return err
	}
	_ = dir.Close()
	return parent.Remove(name)
}

func removeContents(dir *os.Root, kind string) error {
	names, err := entries(dir)
	if err != nil {
		return err
	}
	for _, n := range names {
		switch {
		case kind == "session" && n == "owner":
			continue
		case kind == "session" && (n == "objects" || n == "captures"):
			err = removeTree(dir, n, n)
		case kind == "session" && indexName.MatchString(n):
			err = removeTree(dir, n, "index")
		case kind == "objects" && bucketName.MatchString(n):
			err = removeTree(dir, n, "bucket")
		case kind == "bucket" && objectName.MatchString(n),
			kind == "captures" && captureName.MatchString(n),
			kind == "index" && (n == "index" || n == "index.lock"):
			var info os.FileInfo
			info, err = dir.Lstat(n)
			if err == nil {
				if !info.Mode().IsRegular() || reparse(info) {
					return fmt.Errorf("unsafe snapshot file %q", n)
				}
				err = dir.Remove(n)
			}
		default:
			return fmt.Errorf("unexpected %s entry %q", kind, n)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *snapshots) close() error {
	if s == nil {
		return nil
	}
	defer func() { _ = s.base.Close() }()
	defer func() { _ = s.dir.Close() }()
	defer func() { _ = s.lease.Close() }()
	return s.clean()
}
