package server

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/klauspost/compress/zstd"
	"io"
)

func backupDependencyFixture(t *testing.T) (string, string, *backupManifest) {
	t.Helper()
	t.Setenv("ARTEX_SECRET_KEY", strings.Repeat("21", 32))
	for _, name := range []string{"ARTEX_S3_ENDPOINT", "ARTEX_S3_BUCKET", "ARTEX_S3_REGION"} {
		t.Setenv(name, "")
	}
	fingerprint, err := db.ConfiguredSecretKeyFingerprint(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(t.TempDir(), "data")
	pending := filepath.Join(data, backupPendingDir)
	if err := os.MkdirAll(filepath.Join(pending, "restricted"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(pending, backupRestoreIDFile), "fixture-id")
	manifest := &backupManifest{Format: backupFormat, Dependencies: &backupDependencies{SecretKeyFingerprint: fingerprint, ObjectStore: "local", RestrictedFiles: []backupRestrictedFile{}}}
	return data, pending, manifest
}

func TestBackupDependencyPreflightRequiresMatchingKeyAndStore(t *testing.T) {
	data, pending, manifest := backupDependencyFixture(t)
	if err := validateBackupDependencies(pending, data, manifest, true); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARTEX_SECRET_KEY", strings.Repeat("22", 32))
	if err := validateBackupDependencies(pending, data, manifest, true); err == nil || !strings.Contains(err.Error(), "主密钥") {
		t.Fatalf("wrong key accepted: %v", err)
	}
	t.Setenv("ARTEX_SECRET_KEY", "")
	keys := t.TempDir()
	t.Setenv("ARTEX_JWT_KEY_DIR", keys)
	if err := validateBackupDependencies(pending, data, manifest, true); err == nil {
		t.Fatal("missing key accepted")
	}
	if _, err := os.Stat(filepath.Join(keys, "secret.key")); !os.IsNotExist(err) {
		t.Fatalf("preflight generated a key: %v", err)
	}
	t.Setenv("ARTEX_SECRET_KEY", strings.Repeat("21", 32))
	t.Setenv("ARTEX_S3_ENDPOINT", "https://objects.example.test/")
	t.Setenv("ARTEX_S3_BUCKET", "original-bucket")
	if err := validateBackupDependencies(pending, data, manifest, true); err == nil {
		t.Fatal("local backup accepted against S3")
	}
	manifest.Dependencies.ObjectStore = "shared_s3"
	manifest.Dependencies.S3 = &backupS3Identity{Endpoint: "https://objects.example.test", Bucket: "original-bucket", Region: "us-east-1"}
	if err := validateBackupDependencies(pending, data, manifest, true); err != nil {
		t.Fatal(err)
	}
	// Credentials are deliberately not part of bucket identity, so credential rotation works.
	t.Setenv("ARTEX_S3_ACCESS_KEY", "rotated-fixture-access")
	t.Setenv("ARTEX_S3_SECRET_KEY", "rotated-fixture-secret")
	if err := validateBackupDependencies(pending, data, manifest, true); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARTEX_S3_BUCKET", "different-bucket")
	if err := validateBackupDependencies(pending, data, manifest, true); err == nil {
		t.Fatal("different S3 bucket accepted")
	}
	manifest.Format = 1
	if err := validateBackupDependencyManifest(manifest); err == nil {
		t.Fatal("legacy package without verifiable dependencies accepted")
	}
}

func TestBackupRestrictedChecksumPermissionsAndResumableInstall(t *testing.T) {
	data, pending, manifest := backupDependencyFixture(t)
	body := "restricted-fixture-original"
	digest := sha256.Sum256([]byte(body))
	manifest.Dependencies.RestrictedFiles = []backupRestrictedFile{{Path: "originals/sample.bin", Size: int64(len(body)), SHA256: hex.EncodeToString(digest[:])}}
	writeTestFile(t, filepath.Join(pending, "restricted", "originals", "sample.bin"), body)
	dir, err := backupRestrictedDir(data)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, "stale", "old.bin"), "old")
	if err := validateBackupDependencies(pending, data, manifest, true); err != nil {
		t.Fatal(err)
	}
	if err := installBackupRestricted(pending, data, manifest); err != nil {
		t.Fatal(err)
	}
	if err := installBackupRestricted(pending, data, manifest); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	path := filepath.Join(dir, "originals", "sample.bin")
	if got, err := os.ReadFile(path); err != nil || string(got) != body {
		t.Fatalf("restored bytes=%q err=%v", got, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("restricted file permissions: %v %v", info, err)
	}
	if info, err := os.Stat(filepath.Dir(path)); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("restricted directory permissions: %v %v", info, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "stale")); !os.IsNotExist(err) {
		t.Fatalf("stale restricted objects survived: %v", err)
	}
	writeTestFile(t, filepath.Join(pending, "restricted", "originals", "sample.bin"), "tampered")
	if err := verifyBackupRestricted(pending, manifest.Dependencies.RestrictedFiles); err == nil {
		t.Fatal("corrupted restricted file accepted")
	}
}

func TestBackupRestrictedExportRejectsLinksAndUploadJournals(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	dir, err := backupRestrictedDir(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	writeTestFile(t, outside, "fixture")
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Skip(err)
	}
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	if _, err := writeBackupRestricted(tw, data); err == nil {
		t.Fatal("restricted symlink silently omitted/followed")
	}
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, backupDBDoneMarker), "fake")
	if err := validateBackupUploadLayout(root); err == nil {
		t.Fatal("uploaded boot journal accepted")
	}
}

func TestBackupSecretAndRestrictedRoundTrip(t *testing.T) {
	base, _, err := db.DSN()
	if err != nil {
		t.Skip(err)
	}
	suffix := time.Now().Format("150405") + "_" + strings.ReplaceAll(t.Name(), "Test", "")
	sourceDSN := scratchDSN(t, base, "backup_secure_src_"+suffix)
	targetDSN := scratchDSN(t, base, "backup_secure_dst_"+suffix)
	t.Setenv("ARTEX_SECRET_KEY", strings.Repeat("31", 32))
	for _, name := range []string{"ARTEX_S3_ENDPOINT", "ARTEX_S3_BUCKET", "ARTEX_S3_REGION"} {
		t.Setenv(name, "")
	}
	sourceData := filepath.Join(t.TempDir(), "data")
	t.Setenv("ARTEX_PG_DSN", sourceDSN)
	source, err := NewManager(sourceData, "")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	task, err := source.pg.CreateTask("secure backup", "preserve fixtures", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.pg.Exec(`UPDATE tasks SET paused=true WHERE id=$1`, task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := source.pg.UpsertTaskCredential(task.ID, db.TaskCredentialInput{Domain: "fixture.example.test", Username: "fixture", Password: "ciphertext-roundtrip-fixture"}); err != nil {
		t.Fatal(err)
	}
	dir, _ := backupRestrictedDir(sourceData)
	writeTestFile(t, filepath.Join(dir, "cold-archives", "sample.bin"), "archive-fixture")
	// Even a legacy deployment that put keys below data must not export them.
	t.Setenv("ARTEX_JWT_KEY_DIR", filepath.Join(sourceData, "private-keys"))
	writeTestFile(t, filepath.Join(sourceData, "private-keys", "secret.key"), strings.Repeat("31", 32))
	writeTestFile(t, filepath.Join(sourceData, "secret.key"), "legacy-master-key-fixture")
	var archive bytes.Buffer
	if err := (&Server{m: source}).writeBackup(context.Background(), &archive); err != nil {
		t.Fatal(err)
	}
	decoder, err := zstd.NewReader(bytes.NewReader(archive.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	reader := tar.NewReader(decoder)
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Name == "files/secret.key" || strings.HasPrefix(header.Name, "files/private-keys") {
			t.Fatalf("backup exported master-key files: %s", header.Name)
		}
	}
	decoder.Close()
	targetData := filepath.Join(t.TempDir(), "data")
	t.Setenv("ARTEX_PG_DSN", targetDSN)
	t.Setenv("ARTEX_SECRET_KEY", strings.Repeat("32", 32))
	target, err := NewManager(targetData, "")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	if err := target.pg.SetSetting("secure.target.marker", "untouched"); err != nil {
		t.Fatal(err)
	}
	restorer := &Server{m: target}
	if _, _, err := restorer.stageBackupUpload(context.Background(), bytes.NewReader(archive.Bytes())); err == nil {
		t.Fatal("wrong key stage accepted")
	}
	if got, ok, err := target.pg.GetSetting("secure.target.marker"); err != nil || !ok || got != "untouched" {
		t.Fatalf("wrong-key stage changed database: %q %v", got, err)
	}
	t.Setenv("ARTEX_SECRET_KEY", strings.Repeat("31", 32))
	manifest, _, err := restorer.stageBackupUpload(context.Background(), bytes.NewReader(archive.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Dependencies.SecretKeyFingerprint == "" || len(manifest.Dependencies.RestrictedFiles) != 1 {
		t.Fatalf("missing backup dependencies: %+v", manifest.Dependencies)
	}
	// A key changed between upload and boot must still fail before replacing DB.
	t.Setenv("ARTEX_SECRET_KEY", strings.Repeat("32", 32))
	result, err := ApplyPendingRestore(targetData, "")
	if err != nil || result == nil || result.Applied || !strings.Contains(result.Error, "主密钥") {
		t.Fatalf("wrong-key boot result=%+v err=%v", result, err)
	}
	if got, ok, err := target.pg.GetSetting("secure.target.marker"); err != nil || !ok || got != "untouched" {
		t.Fatalf("wrong-key boot changed database: %q %v", got, err)
	}
	t.Setenv("ARTEX_SECRET_KEY", strings.Repeat("31", 32))
	if _, _, err := restorer.stageBackupUpload(context.Background(), bytes.NewReader(archive.Bytes())); err != nil {
		t.Fatal(err)
	}
	target.Close()
	result, err = ApplyPendingRestore(targetData, "")
	if err != nil || result == nil || !result.Applied {
		t.Fatalf("matched-key restore result=%+v err=%v", result, err)
	}
	restarted, err := NewManager(targetData, "")
	if err != nil {
		t.Fatalf("restored instance cannot start: %v", err)
	}
	defer restarted.Close()
	creds, err := restarted.pg.TaskCredentials(task.ID)
	if err != nil || len(creds) != 1 || creds[0].Password != "ciphertext-roundtrip-fixture" {
		t.Fatalf("restored credential=%+v err=%v", creds, err)
	}
	targetRestricted, _ := backupRestrictedDir(targetData)
	if got, err := os.ReadFile(filepath.Join(targetRestricted, "cold-archives", "sample.bin")); err != nil || string(got) != "archive-fixture" {
		t.Fatalf("restored restricted=%q err=%v", got, err)
	}
}

func TestBackupCommittedRestoreDependencyFailureKeepsPending(t *testing.T) {
	data, pending, manifest := backupDependencyFixture(t)
	manifest.Tables = []backupTableEntry{{BackupTable: db.BackupTable{Name: "settings", Columns: []string{"key", "value"}}}}
	writeTestFile(t, filepath.Join(pending, "db", "settings.copy"), "")
	writeTestFile(t, filepath.Join(pending, backupDBDoneMarker), `{"at":"2026-12-11T00:00:00Z"}`)
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(pending, backupManifestName), string(raw))
	t.Setenv("ARTEX_SECRET_KEY", strings.Repeat("22", 32))
	result, err := ApplyPendingRestore(data, "")
	if err == nil || result == nil || result.Applied {
		t.Fatalf("committed dependency failure allowed boot: result=%+v err=%v", result, err)
	}
	if _, err := os.Stat(pending); err != nil {
		t.Fatalf("committed package lost retry entry: %v", err)
	}
	if _, err := os.Stat(filepath.Join(data, backupFailedDir)); !os.IsNotExist(err) {
		t.Fatalf("committed package parked as uncommitted: %v", err)
	}
	t.Setenv("ARTEX_SECRET_KEY", strings.Repeat("21", 32))
	result, err = ApplyPendingRestore(data, "")
	if err != nil || result == nil || !result.Applied {
		t.Fatalf("dependency repair did not resume: result=%+v err=%v", result, err)
	}
}

func TestBackupDatabaseFailureKeepsPendingForRetry(t *testing.T) {
	data, pending, manifest := backupDependencyFixture(t)
	manifest.Tables = []backupTableEntry{{BackupTable: db.BackupTable{Name: "settings", Columns: []string{"key", "value"}}}}
	writeTestFile(t, filepath.Join(pending, "db", "settings.copy"), "")
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(pending, backupManifestName), string(raw))
	t.Setenv("ARTEX_PG_DSN", "")
	t.Setenv("ARTEX_CONFIG", filepath.Join(t.TempDir(), "absent.json"))
	result, err := ApplyPendingRestore(data, "")
	if err == nil || result == nil || result.Applied {
		t.Fatalf("database failure allowed boot: result=%+v err=%v", result, err)
	}
	if _, err := os.Stat(pending); err != nil {
		t.Fatalf("database failure lost retry entry: %v", err)
	}
	t.Setenv("ARTEX_SECRET_KEY", strings.Repeat("22", 32))
	result, err = ApplyPendingRestore(data, "")
	if err == nil || result == nil || result.Applied {
		t.Fatalf("in-flight restore preflight failure allowed boot: result=%+v err=%v", result, err)
	}
	if _, err := os.Stat(pending); err != nil {
		t.Fatalf("in-flight restore preflight failure lost retry entry: %v", err)
	}
}

func TestBackupRestoreUnreadableJournalKeepsPending(t *testing.T) {
	data, pending, manifest := backupDependencyFixture(t)
	manifest.Tables = []backupTableEntry{{BackupTable: db.BackupTable{Name: "settings", Columns: []string{"key", "value"}}}}
	writeTestFile(t, filepath.Join(pending, "db", "settings.copy"), "")
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(pending, backupManifestName), string(raw))
	// A link loop models an unreadable journal without requiring root-sensitive chmod tests.
	if err := os.Symlink(backupDBDoneMarker, filepath.Join(pending, backupDBDoneMarker)); err != nil {
		t.Skip(err)
	}
	result, err := ApplyPendingRestore(data, "")
	if err == nil || result == nil || result.Applied {
		t.Fatalf("unknown journal state allowed boot: result=%+v err=%v", result, err)
	}
	if _, err := os.Stat(pending); err != nil {
		t.Fatalf("unknown journal state lost retry entry: %v", err)
	}
}
