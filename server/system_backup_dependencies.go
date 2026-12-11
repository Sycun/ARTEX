package server

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/Autumn-27/artex/config"
	"github.com/Autumn-27/artex/db"
)

// A backup intentionally carries no master key. The matching key must be
// provisioned separately; fingerprints prevent committing an unusable database.
// S3 objects remain in the shared bucket, while local restricted files travel
// with the package (including a possible local fallback alongside S3).
type backupDependencies struct {
	SecretKeyFingerprint string                 `json:"secret_key_fingerprint"`
	ObjectStore          string                 `json:"object_store"`
	S3                   *backupS3Identity      `json:"shared_s3,omitempty"`
	RestrictedFiles      []backupRestrictedFile `json:"restricted_files"`
}

type backupS3Identity struct {
	Endpoint string `json:"endpoint"`
	Bucket   string `json:"bucket"`
	Region   string `json:"region"`
}

type backupRestrictedFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

func currentBackupDependencies() (*backupDependencies, error) {
	fingerprint, err := db.ActiveSecretKeyFingerprint()
	if err != nil {
		return nil, fmt.Errorf("备份无法核验静态加密主密钥: %w", err)
	}
	store, err := configuredBackupObjectStore()
	if err != nil {
		return nil, err
	}
	deps := &backupDependencies{SecretKeyFingerprint: fingerprint, ObjectStore: "local", RestrictedFiles: []backupRestrictedFile{}}
	if store != nil {
		deps.ObjectStore, deps.S3 = "shared_s3", store
	}
	return deps, nil
}

func configuredBackupObjectStore() (*backupS3Identity, error) {
	endpoint, bucket, region := strings.TrimSpace(os.Getenv("ARTEX_S3_ENDPOINT")), strings.TrimSpace(os.Getenv("ARTEX_S3_BUCKET")), strings.TrimSpace(os.Getenv("ARTEX_S3_REGION"))
	if endpoint == "" && bucket == "" && region == "" {
		return nil, nil
	}
	u, err := url.Parse(endpoint)
	if err != nil || u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || bucket == "" || strings.ContainsAny(bucket, `/\\`) {
		return nil, errors.New("备份需要完整且不含凭据的 S3 endpoint/bucket 配置")
	}
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	if region == "" {
		region = "us-east-1"
	}
	return &backupS3Identity{Endpoint: u.String(), Bucket: bucket, Region: region}, nil
}

func validBackupHash(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size && value == strings.ToLower(value)
}

func validateBackupDependencyManifest(manifest *backupManifest) error {
	if manifest.Format < 2 {
		return errors.New("旧版备份缺少主密钥指纹与受限对象清单，不能安全自动恢复；请从源实例重新导出新版备份，并单独迁移原 secret.key")
	}
	deps := manifest.Dependencies
	if deps == nil || !validBackupHash(deps.SecretKeyFingerprint) {
		return errors.New("备份缺少有效主密钥指纹；请同时准备源实例的 secret.key")
	}
	if (deps.ObjectStore != "local" && deps.ObjectStore != "shared_s3") || (deps.ObjectStore == "local" && deps.S3 != nil) || (deps.ObjectStore == "shared_s3" && (deps.S3 == nil || deps.S3.Endpoint == "" || deps.S3.Bucket == "" || deps.S3.Region == "")) {
		return errors.New("备份对象存储依赖无效")
	}
	seen := make(map[string]bool, len(deps.RestrictedFiles))
	for _, file := range deps.RestrictedFiles {
		if !fs.ValidPath(file.Path) || file.Path == "." || strings.Contains(file.Path, `\`) || reservedBackupRestricted(file.Path) || file.Size < 0 || !validBackupHash(file.SHA256) || seen[file.Path] {
			return errors.New("备份受限对象清单无效")
		}
		seen[file.Path] = true
	}
	return nil
}

func backupRestrictedDir(dataDir string) (string, error) {
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(filepath.Dir(abs), "restricted")
	if dir == abs {
		return "", errors.New("受限对象目录不能与数据目录重合")
	}
	if info, err := os.Lstat(dir); err == nil {
		if !info.IsDir() {
			return "", errors.New("受限对象目录必须为实际目录，不能是符号链接")
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return dir, nil
}

func reservedBackupRestricted(path string) bool {
	first, _, _ := strings.Cut(path, "/")
	return strings.HasPrefix(first, ".artex-restore-") || strings.HasPrefix(first, ".artex-previous-")
}

func writeBackupRestricted(tw *tar.Writer, dataDir string) ([]backupRestrictedFile, error) {
	dir, err := backupRestrictedDir(dataDir)
	if err != nil {
		return nil, err
	}
	if _, within := backupKeyDirectoryWithin(dir); within {
		return nil, errors.New("主密钥目录位于受限对象库内；请先将 keys 与受限对象分开存放")
	}
	if err := tw.WriteHeader(&tar.Header{Name: "restricted/", Mode: 0o700, Typeflag: tar.TypeDir}); err != nil {
		return nil, err
	}
	files := []backupRestrictedFile{}
	root, err := os.OpenRoot(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return files, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || path == "." {
			return walkErr
		}
		if reservedBackupRestricted(path) {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.IsDir() {
			return tw.WriteHeader(&tar.Header{Name: "restricted/" + path + "/", Mode: 0o700, Typeflag: tar.TypeDir})
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("受限对象 %q 不是普通文件，无法创建完整备份", path)
		}
		input, err := root.Open(path)
		if err != nil {
			return err
		}
		defer input.Close()
		opened, err := input.Stat()
		if err != nil || !os.SameFile(info, opened) {
			return errors.New("备份时受限对象发生变化")
		}
		if err := tw.WriteHeader(&tar.Header{Name: "restricted/" + path, Mode: 0o600, Size: info.Size(), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		digest := sha256.New()
		if _, err := io.CopyN(io.MultiWriter(tw, digest), input, info.Size()); err != nil {
			return err
		}
		var extra [1]byte
		if n, err := input.Read(extra[:]); n != 0 || !errors.Is(err, io.EOF) {
			return errors.New("备份时受限对象大小发生变化")
		}
		files = append(files, backupRestrictedFile{Path: path, Size: info.Size(), SHA256: hex.EncodeToString(digest.Sum(nil))})
		return nil
	})
	return files, err
}

func validateBackupDependencies(pending, dataDir string, manifest *backupManifest, boot bool) error {
	if err := validateBackupDependencyManifest(manifest); err != nil {
		return err
	}
	fingerprint, err := db.ConfiguredSecretKeyFingerprint(config.KeyDir())
	if err != nil && !boot && errors.Is(err, fs.ErrNotExist) {
		fingerprint, err = db.ActiveSecretKeyFingerprint() // scrubbed environment-only key; boot rechecks its configuration
	}
	if err != nil {
		return err
	}
	if fingerprint != manifest.Dependencies.SecretKeyFingerprint {
		return errors.New("备份主密钥与目标实例不匹配：请先通过独立安全渠道配置源实例的 secret.key 或 ARTEX_SECRET_KEY；当前数据未替换")
	}
	store, err := configuredBackupObjectStore()
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(store, manifest.Dependencies.S3) {
		return errors.New("备份依赖的共享 S3 endpoint/bucket/region 与目标不一致；S3 对象不在下载包中，请先连接并核验原共享对象库")
	}
	if _, err := backupRestrictedDir(dataDir); err != nil {
		return err
	}
	if err := verifyBackupSecretTables(pending, manifest, !boot); err != nil {
		return err
	}
	return verifyBackupRestricted(pending, manifest.Dependencies.RestrictedFiles)
}

func verifyBackupRestricted(pending string, files []backupRestrictedFile) error {
	root, err := os.OpenRoot(filepath.Join(pending, "restricted"))
	if err != nil {
		return fmt.Errorf("备份缺少受限对象目录: %w", err)
	}
	defer root.Close()
	wanted := make(map[string]backupRestrictedFile, len(files))
	for _, file := range files {
		wanted[file.Path] = file
	}
	seen := 0
	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || path == "." {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		file, ok := wanted[path]
		if !ok || !entry.Type().IsRegular() {
			return errors.New("受限对象内容与备份清单不一致")
		}
		input, err := root.Open(path)
		if err != nil {
			return err
		}
		digest := sha256.New()
		size, copyErr := io.Copy(digest, io.LimitReader(input, file.Size+1))
		if err := errors.Join(copyErr, input.Close()); err != nil {
			return err
		}
		if size != file.Size || hex.EncodeToString(digest.Sum(nil)) != file.SHA256 {
			return fmt.Errorf("受限对象 %q 的完整性校验失败", path)
		}
		seen++
		return nil
	})
	if err != nil {
		return err
	}
	if seen != len(files) {
		return errors.New("备份缺少清单中的受限对象")
	}
	return nil
}

// Install within the restricted filesystem so each top-level rename is atomic
// even when /app/restricted is a separate PVC. The package stays intact until
// success, and an interrupted install reuses its staging tree on the next boot.
func installBackupRestricted(pending, dataDir string, manifest *backupManifest) error {
	marker := filepath.Join(pending, ".restricted-restored")
	if _, err := os.Stat(marker); err == nil {
		return nil
	}
	dir, err := backupRestrictedDir(dataDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	id, err := os.ReadFile(filepath.Join(pending, backupRestoreIDFile))
	if err != nil {
		return err
	}
	digest := sha256.Sum256(id)
	suffix := hex.EncodeToString(digest[:8])
	work, previous := filepath.Join(dir, ".artex-restore-"+suffix), filepath.Join(dir, ".artex-previous-"+suffix)
	built := filepath.Join(pending, ".restricted-staged")
	if _, err := os.Stat(built); errors.Is(err, fs.ErrNotExist) {
		if err := os.RemoveAll(work); err != nil {
			return err
		}
		if err := copyRestrictedBackupTree(filepath.Join(pending, "restricted"), work); err != nil {
			return err
		}
		if err := writeArchiveJournal(built, map[string]any{"ready": true}); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if err := os.MkdirAll(previous, 0o700); err != nil {
		return err
	}
	keep := map[string]bool{}
	for _, file := range manifest.Dependencies.RestrictedFiles {
		first, _, _ := strings.Cut(file.Path, "/")
		keep[first] = true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if reservedBackupRestricted(entry.Name()) || keep[entry.Name()] {
			continue
		}
		if err := moveAside(filepath.Join(dir, entry.Name()), filepath.Join(previous, entry.Name())); err != nil {
			return err
		}
	}
	for name := range keep {
		source := filepath.Join(work, name)
		if _, err := os.Lstat(source); errors.Is(err, fs.ErrNotExist) {
			continue // this entry was already installed before a crash
		} else if err != nil {
			return err
		}
		destination := filepath.Join(dir, name)
		if _, err := os.Lstat(destination); err == nil {
			if err := moveAside(destination, filepath.Join(previous, name)); err != nil {
				return err
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := os.Rename(source, destination); err != nil {
			return err
		}
	}
	if err := writeArchiveJournal(marker, map[string]any{"done": true}); err != nil {
		return err
	}
	return errors.Join(os.RemoveAll(work), os.RemoveAll(previous))
}

func copyRestrictedBackupTree(source, destination string) error {
	root, err := os.OpenRoot(source)
	if err != nil {
		return err
	}
	defer root.Close()
	return fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		target := filepath.Join(destination, filepath.FromSlash(path))
		if entry.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		if !entry.Type().IsRegular() {
			return errors.New("受限对象包含非普通文件")
		}
		input, err := root.Open(path)
		if err != nil {
			return err
		}
		output, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			input.Close()
			return err
		}
		_, copyErr := io.Copy(output, input)
		return errors.Join(copyErr, input.Close(), output.Close())
	})
}

// Boot journals are generated by this instance, never supplied by an upload.
func validateBackupUploadLayout(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		switch entry.Name() {
		case "db", "files", "skills", "restricted":
			if !entry.IsDir() {
				return errors.New("备份目录结构无效")
			}
		case backupManifestName:
			if !entry.Type().IsRegular() {
				return errors.New("备份清单不是普通文件")
			}
		default:
			return errors.New("备份含有不受支持的顶层条目或恢复日志")
		}
	}
	return nil
}

func verifyBackupSecretTables(pending string, manifest *backupManifest, allowActive bool) error {
	verifier, err := db.NewBackupSecretVerifier(config.KeyDir(), allowActive)
	if err != nil {
		return err
	}
	for _, table := range manifest.Tables {
		if !verifier.NeedsTable(table.Name) {
			continue
		}
		input, err := openBackupTableParts(pending, table.Name, max(table.Parts, 1))
		if err != nil {
			return err
		}
		verifyErr := verifier.Verify(table.Name, table.Columns, input)
		if err := errors.Join(verifyErr, input.Close()); err != nil {
			return fmt.Errorf("备份密文与主密钥校验失败: %w", err)
		}
	}
	return nil
}

func backupKeyDirectoryWithin(root string) (string, bool) {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", false
	}
	realKeys, err := filepath.EvalSymlinks(config.KeyDir())
	if err != nil {
		return "", false
	}
	relative, err := filepath.Rel(realRoot, realKeys)
	return relative, err == nil && (relative == "." || filepath.IsLocal(relative))
}
