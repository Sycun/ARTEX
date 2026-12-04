//go:build unix

package server

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

func openRealSubroot(parent *os.Root, name string) (*os.Root, error) {
	want, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if want.Mode()&os.ModeSymlink != 0 || !want.IsDir() {
		return nil, fmt.Errorf("%s is not a real directory", name)
	}
	sub, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	d, err := sub.Open(".")
	if err != nil {
		sub.Close()
		return nil, err
	}
	got, statErr := d.Stat()
	_ = d.Close()
	if statErr != nil || !os.SameFile(want, got) {
		sub.Close()
		return nil, fmt.Errorf("%s changed while it was opened", name)
	}
	return sub, nil
}

// LockDownPrivateDataDirs keeps <dataDir>/transcripts and <dataDir>/noa
// owner-only (0700 directories, 0600 regular single-link files).
func LockDownPrivateDataDirs(dataDir string) error {
	if strings.TrimSpace(dataDir) == "" {
		return nil
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return fmt.Errorf("create data dir %s: %w", dataDir, err)
	}
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return fmt.Errorf("open data dir %s: %w", dataDir, err)
	}
	defer root.Close()
	var errs []error
	for _, name := range privateDataDirs {
		shown := filepath.Join(dataDir, name)
		if err := root.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			errs = append(errs, fmt.Errorf("create %s: %w", shown, err))
			continue
		}
		dir, err := openRealSubroot(root, name)
		if err != nil {
			errs = append(errs, fmt.Errorf("open %s: %w", shown, err))
			continue
		}
		errs = append(errs, lockDownPrivateTree(dir, shown))
		dir.Close()
	}
	return errors.Join(errs...)
}

func lockDownPrivateTree(dir *os.Root, shown string) error {
	d, err := dir.Open(".")
	if err != nil {
		return fmt.Errorf("open %s: %w", shown, err)
	}
	defer d.Close()
	fi, err := d.Stat()
	if err != nil {
		return fmt.Errorf("stat %s: %w", shown, err)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("%s is not owned by the server's uid %d: left as it is", shown, os.Geteuid())
	}
	var errs []error
	if err := narrowMode(d, 0o700); err != nil {
		errs = append(errs, fmt.Errorf("chmod %s: %w", shown, err))
	}
	entries, err := d.ReadDir(-1)
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("read %s: %w", shown, err))...)
	}
	for _, e := range entries {
		name, p := e.Name(), filepath.Join(shown, e.Name())
		fi, err := dir.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("lstat %s: %w", p, err))
		case fi.IsDir():
			sub, err := openRealSubroot(dir, name)
			if err != nil {
				errs = append(errs, fmt.Errorf("open %s: %w", p, err))
				continue
			}
			errs = append(errs, lockDownPrivateTree(sub, p))
			sub.Close()
		case fi.Mode().IsRegular():
			errs = append(errs, lockDownPrivateFile(dir, name, p, fi))
		default:
			errs = append(errs, fmt.Errorf("%s is not a regular file or a directory (%s): left as it is", p, fi.Mode().Type()))
		}
	}
	return errors.Join(errs...)
}

func lockDownPrivateFile(dir *os.Root, name, shown string, want os.FileInfo) error {
	if err := privateSingleLinkFile(shown, want); err != nil {
		return err
	}
	f, err := dir.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", shown, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat %s: %w", shown, err)
	}
	if !os.SameFile(want, fi) {
		return fmt.Errorf("%s changed while it was opened: left as it is", shown)
	}
	if err := privateSingleLinkFile(shown, fi); err != nil {
		return err
	}
	if err := narrowMode(f, 0o600); err != nil {
		return fmt.Errorf("chmod %s: %w", shown, err)
	}
	return nil
}

func privateSingleLinkFile(shown string, fi os.FileInfo) error {
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file (%s): left as it is", shown, fi.Mode().Type())
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Nlink != 1 {
		return fmt.Errorf("%s is hard-linked: it shares its mode with another file, left as it is", shown)
	}
	return nil
}

func narrowMode(f *os.File, allowed os.FileMode) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	perm := fi.Mode().Perm()
	if perm&allowed == perm {
		return nil
	}
	return f.Chmod(fi.Mode()&^os.ModePerm | perm&allowed)
}
