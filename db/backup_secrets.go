package db

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
)

// BackupSecretVerifier validates the actual COPY ciphertext before a restore
// changes the live database. A fingerprint alone is untrusted package metadata.
// The master key never leaves this verifier or gets exported with a backup.
type BackupSecretVerifier struct{ box *secretBox }

func NewBackupSecretVerifier(keyDir string, allowActive bool) (*BackupSecretVerifier, error) {
	key, err := configuredSecretKey(keyDir)
	if err != nil {
		if allowActive && errors.Is(err, fs.ErrNotExist) {
			if box := activeSecretBox.Load(); box != nil {
				return &BackupSecretVerifier{box}, nil
			}
		}
		return nil, err
	}
	box, err := newSecretBox(key)
	if err != nil {
		return nil, err
	}
	return &BackupSecretVerifier{box}, nil
}

func (v *BackupSecretVerifier) NeedsTable(table string) bool {
	for _, column := range secretColumns {
		if column.table == table {
			return true
		}
	}
	return false
}

func (v *BackupSecretVerifier) Verify(table string, columns []string, input io.Reader) error {
	checked := map[int]secretColumn{}
	for _, column := range secretColumns {
		if column.table != table {
			continue
		}
		for index, name := range columns {
			if name == column.col {
				checked[index] = column
			}
		}
	}
	if len(checked) == 0 {
		return nil
	}
	reader := bufio.NewReader(input)
	for row := 1; ; row++ {
		line, readErr := reader.ReadString('\n')
		if len(line) > 0 {
			fields := strings.Split(strings.TrimSuffix(line, "\n"), "\t")
			if len(fields) != len(columns) {
				return fmt.Errorf("%s COPY row %d has invalid column count", table, row)
			}
			for index, column := range checked {
				if fields[index] == `\N` {
					continue
				}
				raw, err := decodeBackupCopyText(fields[index])
				if err != nil {
					return fmt.Errorf("%s COPY row %d: %w", table, row, err)
				}
				if !isSealed(column, raw) {
					if column.json {
						var object map[string]json.RawMessage
						if json.Unmarshal([]byte(raw), &object) == nil {
							if _, reserved := object[sealedJSONKey]; reserved {
								return fmt.Errorf("%s COPY row %d contains malformed sealed JSON", table, row)
							}
						}
					}
					continue // empty or legacy plaintext; normal startup backfills it
				}
				if _, err := v.box.open(column, raw); err != nil {
					return fmt.Errorf("%s COPY row %d cannot be decrypted with the configured master key", table, row)
				}
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

// COPY text format escapes backslashes and control bytes, not quotes.
func decodeBackupCopyText(value string) (string, error) {
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] != '\\' {
			out.WriteByte(value[i])
			continue
		}
		i++
		if i == len(value) {
			return "", errors.New("incomplete COPY escape")
		}
		switch value[i] {
		case 'b':
			out.WriteByte('\b')
		case 'f':
			out.WriteByte('\f')
		case 'n':
			out.WriteByte('\n')
		case 'r':
			out.WriteByte('\r')
		case 't':
			out.WriteByte('\t')
		case 'v':
			out.WriteByte('\v')
		case 'x':
			var decoded byte
			digits := 0
			for digits < 2 && i+1 < len(value) {
				next, ok := backupCopyHex(value[i+1])
				if !ok {
					break
				}
				i++
				digits++
				decoded = decoded*16 + next
			}
			if digits == 0 {
				return "", errors.New("incomplete COPY hexadecimal escape")
			}
			out.WriteByte(decoded)
		default:
			if value[i] >= '0' && value[i] <= '7' {
				decoded := value[i] - '0'
				for n := 1; n < 3 && i+1 < len(value) && value[i+1] >= '0' && value[i+1] <= '7'; n++ {
					i++
					decoded = decoded*8 + value[i] - '0'
				}
				out.WriteByte(decoded)
			} else {
				out.WriteByte(value[i])
			}
		}
	}
	return out.String(), nil
}

func backupCopyHex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}
