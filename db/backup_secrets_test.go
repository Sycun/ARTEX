package db

import (
	"bytes"
	"strings"
	"testing"
)

func TestBackupSecretVerifierChecksActualCiphertext(t *testing.T) {
	key := bytes.Repeat([]byte{0x41}, 32)
	t.Setenv("ARTEX_SECRET_KEY", strings.Repeat("41", 32))
	verifier, err := NewBackupSecretVerifier(t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	matching, err := newSecretBox(key)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := newSecretBox(bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		box       *secretBox
		wantError bool
	}{{"matching", matching, false}, {"foreign", foreign, true}} {
		t.Run(tc.name, func(t *testing.T) {
			ciphertext, err := tc.box.seal(colCredPass, "fixture-secret")
			if err != nil {
				t.Fatal(err)
			}
			err = verifier.Verify("task_credentials", []string{"id", "password"}, strings.NewReader("1\t"+ciphertext+"\n"))
			if (err != nil) != tc.wantError {
				t.Fatalf("ciphertext validation err=%v wantError=%v", err, tc.wantError)
			}
			// PostgreSQL decodes hex escapes before COPY casts the text to a column.
			hexCipher := `\x65` + ciphertext[1:]
			err = verifier.Verify("task_credentials", []string{"id", "password"}, strings.NewReader("1\t"+hexCipher+"\n"))
			if (err != nil) != tc.wantError {
				t.Fatalf("hex ciphertext validation err=%v wantError=%v", err, tc.wantError)
			}
			jsonCipher, err := tc.box.seal(colChatBridgeConfig, `{"token":"fixture"}`)
			if err != nil {
				t.Fatal(err)
			}
			copyJSON := strings.ReplaceAll(jsonCipher, `\`, `\\`)
			err = verifier.Verify("chat_bridges", []string{"id", "config"}, strings.NewReader("1\t"+copyJSON+"\n"))
			if (err != nil) != tc.wantError {
				t.Fatalf("JSON ciphertext validation err=%v wantError=%v", err, tc.wantError)
			}
		})
	}
	if err := verifier.Verify("chat_bridges", []string{"id", "config"}, strings.NewReader("1\t{}\n")); err != nil {
		t.Fatalf("empty JSON config rejected: %v", err)
	}
	if err := verifier.Verify("task_credentials", []string{"id", "password"}, strings.NewReader("1\t\\N\n")); err != nil {
		t.Fatalf("NULL rejected: %v", err)
	}
}

func TestConfiguredSecretKeyFingerprintDoesNotGenerateMissingKey(t *testing.T) {
	t.Setenv("ARTEX_SECRET_KEY", "")
	if _, err := ConfiguredSecretKeyFingerprint(t.TempDir()); err == nil {
		t.Fatal("missing key accepted")
	}
}

func TestBackupCopyTextEscapesMatchPostgres(t *testing.T) {
	for _, tc := range []struct{ input, want string }{{`\x65nc:v1:`, "enc:v1:"}, {`\xA\x0a`, "\n\n"}, {`\145nc:v1:`, "enc:v1:"}, {`\\x65`, `\x65`}, {`a\tb\nc`, "a\tb\nc"}} {
		got, err := decodeBackupCopyText(tc.input)
		if err != nil || got != tc.want {
			t.Fatalf("decode %q=%q err=%v want=%q", tc.input, got, err, tc.want)
		}
	}
	for _, input := range []string{`\x`, `\xQ`, `\`} {
		if _, err := decodeBackupCopyText(input); err == nil {
			t.Fatalf("incomplete escape accepted: %q", input)
		}
	}
}
