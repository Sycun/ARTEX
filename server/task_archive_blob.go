package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	pgdb "github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/storage"
)

const archiveBlobPrefix = "cold-archives/"

func taskArchiveBlobKey(job *pgdb.TaskArchive) string {
	return fmt.Sprintf("%stask-%d-%d.tar.zst", archiveBlobPrefix, job.TaskID, job.ID)
}

func (s *Server) archiveStoreFor(job *pgdb.TaskArchive) (storage.StreamBlobStore, error) {
	if !strings.HasPrefix(job.ArchivePath, archiveBlobPrefix) {
		return nil, validateArchivePath(s.m.dir, job.ArchivePath)
	}
	if s.ent == nil || job.ArchivePath != taskArchiveBlobKey(job) {
		return nil, errors.New("归档包对象键不属于当前任务的受限库")
	}
	return s.ent.BlobStore(), nil
}

func (s *taskArchiveExecutor) putTaskArchiveBlob(job *pgdb.TaskArchive, path string, size int64, checksum string) error {
	if err := s.check(); err != nil {
		return err
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	store, key := s.ent.BlobStore(), taskArchiveBlobKey(job)
	if err := errors.Join(store.PutReader(s.ctx, key, file), file.Close()); err != nil {
		return err
	}
	// Verify the persisted bytes before the caller commits deletion of hot data.
	verifyErr := func() error {
		body, err := store.Open(s.ctx, key)
		if err != nil {
			return err
		}
		digest := sha256.New()
		n, err := io.Copy(digest, io.LimitReader(body, size+1))
		if err := errors.Join(err, body.Close()); err != nil {
			return err
		}
		if n != size || hex.EncodeToString(digest.Sum(nil)) != checksum {
			return fmt.Errorf("归档对象 %s 写入后校验失败", key)
		}
		return nil
	}()
	if verifyErr != nil {
		s.cleanupTaskArchiveBlob(key)
		return verifyErr
	}
	return nil
}

func (s *taskArchiveExecutor) cleanupTaskArchiveBlob(key string) {
	if s == nil || s.ent == nil || key == "" {
		return
	}
	// Never delete a blob after losing ownership: a new worker may be using it.
	if s.check() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), 30*time.Second)
	defer cancel()
	_ = s.ent.BlobStore().Delete(ctx, key)
}

func (s *taskArchiveExecutor) extractTaskArchive(job *pgdb.TaskArchive, store storage.StreamBlobStore, dir string) (err error) {
	if store == nil {
		return extractTaskArchivePackage(job.ArchivePath, job.SHA256, dir)
	}
	body, err := store.Open(s.ctx, job.ArchivePath)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".package-")
	if err != nil {
		return errors.Join(err, body.Close())
	}
	defer func() {
		err = errors.Join(err, file.Close(), os.Remove(file.Name()))
	}()
	size, copyErr := io.Copy(file, body)
	if err := errors.Join(copyErr, body.Close()); err != nil {
		return err
	}
	if size != job.CompressedSize {
		return errors.New("归档包大小与记录不一致")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return extractTaskArchiveReader(file, job.SHA256, dir)
}

func (s *taskArchiveExecutor) consumeTaskArchive(job *pgdb.TaskArchive) error {
	if err := s.check(); err != nil {
		return err
	}
	store, err := s.archiveStoreFor(job)
	if err != nil {
		return err
	}
	if store != nil {
		return store.Delete(s.ctx, job.ArchivePath)
	}
	if err := os.Remove(job.ArchivePath); !os.IsNotExist(err) {
		return err
	}
	return nil
}
