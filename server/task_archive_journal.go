package server

import (
	"fmt"
	"path/filepath"
	"strings"
)

// pathWithin reports whether path is root or a path under it. Both are cleaned.
// A relative path with ".." that climbs out is not within.
func pathWithin(root, path string) bool {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	if path == root {
		return true
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func validateArchiveStageJournal(dataDir, stageRoot string, journal archiveStageJournal) error {
	if strings.TrimSpace(journal.TaskID) == "" || strings.ContainsAny(journal.TaskID, `/\`) {
		return fmt.Errorf("archive journal has an invalid task id")
	}
	payload := filepath.Join(stageRoot, "payload")
	for _, move := range journal.Moves {
		if !pathWithin(dataDir, move.Source) {
			return fmt.Errorf("archive journal source escapes the data directory")
		}
		if move.Relative == "" || filepath.IsAbs(move.Relative) || !pathWithin(payload, filepath.Join(payload, move.Relative)) {
			return fmt.Errorf("archive journal relative path escapes the payload")
		}
	}
	return nil
}

func validateArchiveRestoreJournal(dataDir, extracted string, journal archiveRestoreJournal) error {
	if journal.TaskID <= 0 {
		return fmt.Errorf("restore journal has an invalid task id")
	}
	for _, move := range journal.Moves {
		if !pathWithin(extracted, move.Source) {
			return fmt.Errorf("restore journal source escapes the extraction directory")
		}
		if !pathWithin(dataDir, move.Destination) {
			return fmt.Errorf("restore journal destination escapes the data directory")
		}
	}
	return nil
}
