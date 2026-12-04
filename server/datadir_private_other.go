//go:build !unix

package server

import (
	"os"
	"path/filepath"
)

func LockDownPrivateDataDirs(dataDir string) error {
	if dataDir == "" {
		return nil
	}
	for _, name := range privateDataDirs {
		if err := os.MkdirAll(filepath.Join(dataDir, name), 0o700); err != nil {
			return err
		}
	}
	return nil
}
