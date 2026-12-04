package server

import (
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"os"
	"path/filepath"
	"strings"
)

const maxUploadNameTries = 10000

// ensureRootRealDir creates each missing component of relDir inside root and
// verifies that every component is a real directory, never a symlink.
func ensureRootRealDir(root *os.Root, relDir string, perm os.FileMode) error {
	clean := filepath.Clean(relDir)
	if clean == "." {
		return nil
	}
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || filepath.IsAbs(clean) {
		return fmt.Errorf("invalid relative directory %q", relDir)
	}
	parts := strings.Split(filepath.ToSlash(clean), "/")
	cur := ""
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if cur == "" {
			cur = part
		} else {
			cur = filepath.Join(cur, part)
		}
		if err := root.Mkdir(cur, perm); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		fi, err := root.Lstat(cur)
		if err != nil {
			return err
		}
		if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("path %q is not a real directory", cur)
		}
	}
	return nil
}

func saveRootChatUpload(root *os.Root, relDir, name string, hdr *multipart.FileHeader) (string, error) {
	relPath, finalName, err := uniqueRootUploadPath(root, relDir, name)
	if err != nil {
		return "", err
	}
	src, err := hdr.Open()
	if err != nil {
		return "", err
	}
	defer src.Close()
	out, err := root.OpenFile(relPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(out, src); err != nil {
		_ = out.Close()
		_ = root.Remove(relPath)
		return "", err
	}
	if err := out.Close(); err != nil {
		_ = root.Remove(relPath)
		return "", err
	}
	return finalName, nil
}

func uniqueRootUploadPath(root *os.Root, relDir, name string) (relPath, finalName string, err error) {
	if ok, err := rootUploadPathFree(root, filepath.Join(relDir, name)); err != nil {
		return "", "", err
	} else if ok {
		return filepath.Join(relDir, name), name, nil
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 1; i <= maxUploadNameTries; i++ {
		candName := fmt.Sprintf("%s-%d%s", stem, i, ext)
		candRel := filepath.Join(relDir, candName)
		ok, err := rootUploadPathFree(root, candRel)
		if err != nil {
			return "", "", err
		}
		if ok {
			return candRel, candName, nil
		}
	}
	return "", "", fmt.Errorf("no free name for upload %q", name)
}

func rootUploadPathFree(root *os.Root, relPath string) (bool, error) {
	_, err := root.Lstat(relPath)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, nil
}

// verifyRootRealDir checks that every existing component of relDir inside root
// is a real directory, never a symlink.
func verifyRootRealDir(root *os.Root, relDir string) error {
	clean := filepath.Clean(relDir)
	if clean == "" || clean == "." {
		return nil
	}
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || filepath.IsAbs(clean) {
		return fmt.Errorf("invalid relative directory %q", relDir)
	}
	parts := strings.Split(filepath.ToSlash(clean), "/")
	cur := ""
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if cur == "" {
			cur = part
		} else {
			cur = filepath.Join(cur, part)
		}
		fi, err := root.Lstat(cur)
		if err != nil {
			return err
		}
		if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("path %q is not a real directory", cur)
		}
	}
	return nil
}

func (s *Server) openWorkRoot(abs string) (*os.Root, string, error) {
	root, err := os.OpenRoot(s.m.dir)
	if err != nil {
		return nil, "", err
	}
	rel := s.wsRel(abs)
	if rel == "" {
		rel = "."
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		root.Close()
		return nil, "", fmt.Errorf("非法路径")
	}
	if rel != "." {
		if parent := filepath.Dir(rel); parent != "." {
			if err := verifyRootRealDir(root, parent); err != nil {
				root.Close()
				return nil, "", err
			}
		}
	}
	return root, rel, nil
}

func saveRootUploadOverwrite(root *os.Root, rel string, hdr *multipart.FileHeader) (int64, error) {
	if fi, err := root.Lstat(rel); err == nil {
		if fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return 0, fmt.Errorf("refusing to write through a symlink")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	src, err := hdr.Open()
	if err != nil {
		return 0, err
	}
	defer src.Close()
	out, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, err
	}
	n, copyErr := io.Copy(out, src)
	if err := out.Close(); err != nil {
		return n, err
	}
	return n, copyErr
}

func writeRootFile(root *os.Root, rel string, content []byte) error {
	parent := filepath.Dir(rel)
	if err := ensureRootRealDir(root, parent, 0o755); err != nil {
		return err
	}
	if fi, err := root.Lstat(rel); err == nil {
		if fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to write through a symlink or directory")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	out, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := out.Write(content); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
