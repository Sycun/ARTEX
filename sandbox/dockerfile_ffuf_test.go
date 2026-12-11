package sandbox

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestWorkerDockerfilePinsFfuf(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "Dockerfile.worker"))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	args := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "ARG ") {
			continue
		}
		k, v, ok := strings.Cut(strings.TrimSpace(strings.TrimPrefix(trimmed, "ARG ")), "=")
		if ok {
			args[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	sha256Re := regexp.MustCompile(`^[0-9a-f]{64}$`)
	for _, key := range []string{"FFUF_VERSION", "FFUF_SHA256_AMD64", "FFUF_SHA256_ARM64"} {
		got := args[key]
		if got == "" {
			t.Fatalf("Dockerfile.worker missing ARG %s", key)
		}
		if strings.Contains(key, "SHA256") && !sha256Re.MatchString(got) {
			t.Errorf("Dockerfile.worker %s = %q is not a 64-hex SHA-256", key, got)
		}
	}
	if args["FFUF_VERSION"] != "v2.3.0" {
		t.Fatalf("FFUF_VERSION = %q, want v2.3.0", args["FFUF_VERSION"])
	}
	for _, needle := range []string{"sha256sum", "/usr/local/bin/ffuf", "checksum mismatch"} {
		if !strings.Contains(text, needle) {
			t.Errorf("Dockerfile.worker missing %q", needle)
		}
	}
}
