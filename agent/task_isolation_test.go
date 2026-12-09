package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	actool "github.com/Autumn-27/norma/tool"
)

func TestLocalFileToolsIsolateTaskAFromTaskBAndHostTmp(t *testing.T) {
	base := t.TempDir()
	taskARun := ensureRunDir(base, 1, 11)
	taskATmp := ensureTaskTmpDir(base, 1)
	taskBRun := ensureRunDir(base, 2, 11)
	taskBTmp := ensureTaskTmpDir(base, 2)

	if taskATmp == taskBTmp || !strings.HasSuffix(taskATmp, filepath.Join("tasks", "1", ".tmp")) {
		t.Fatalf("per-task temp dirs = %s and %s", taskATmp, taskBTmp)
	}
	if strings.HasPrefix(taskATmp, taskARun+string(os.PathSeparator)) || strings.HasPrefix(taskBTmp, taskBRun+string(os.PathSeparator)) {
		t.Fatalf("temp dir must sit beside the run directory, not inside it: %s %s", taskATmp, taskBTmp)
	}

	if err := os.WriteFile(filepath.Join(taskARun, "a.txt"), []byte("task-A-ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	taskBSecret := filepath.Join(taskBRun, "b_secret.txt")
	if err := os.WriteFile(taskBSecret, []byte("task-B-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskBTmp, "b_secret.txt"), []byte("task-B-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideTmp := filepath.Join(t.TempDir(), "global-tmp.txt")
	if err := os.WriteFile(outsideTmp, []byte("global-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(taskARun, "escape.txt")
	if err := os.Symlink(taskBSecret, escapeLink); err != nil {
		t.Fatal(err)
	}

	// Enterprise file tools are already confined to the run directory (os.Root).
	// That is stricter than upstream's task-root wrapper, so this test drives
	// those tools directly instead of wrapLocalFileTools.
	byName := map[string]actool.CoreTool{}
	for _, tl := range guardedDefaultTools(base) {
		byName[tl.Name()] = tl
	}
	readTool := byName["Read"]
	lsTool := byName["LS"]
	if readTool == nil || lsTool == nil {
		t.Fatal("expected Read and LS tools")
	}

	tc := &actool.ToolContext{WorkingDir: taskARun}

	inOwn, _ := json.Marshal(map[string]any{"file_path": "a.txt"})
	res, err := readTool.Call(context.Background(), inOwn, tc)
	if err != nil || res.IsError || !strings.Contains(res.Flatten(), "task-A-ok") {
		t.Fatalf("task A failed reading own file: %s %v", res.Flatten(), err)
	}

	for _, blocked := range []string{
		taskBSecret,
		filepath.Join(taskBTmp, "b_secret.txt"),
		outsideTmp,
		"../../2/i11/b_secret.txt",
		escapeLink,
	} {
		inBlocked, _ := json.Marshal(map[string]any{"file_path": blocked})
		res, err = readTool.Call(context.Background(), inBlocked, tc)
		if err != nil {
			t.Fatalf("unexpected error for %q: %v", blocked, err)
		}
		if !res.IsError || strings.Contains(res.Flatten(), "task-B-secret") || strings.Contains(res.Flatten(), "global-secret") {
			t.Fatalf("task A unexpectedly accessed %q: %s", blocked, res.Flatten())
		}
	}

	inLSB, _ := json.Marshal(map[string]any{"path": taskBRun})
	res, err = lsTool.Call(context.Background(), inLSB, tc)
	if err != nil || !res.IsError {
		t.Fatalf("task A unexpectedly listed task B dir: %s %v", res.Flatten(), err)
	}
}
