package server

import (
	"path/filepath"
	"testing"
)

func TestArchiveJournalRejectsEscapingPaths(t *testing.T) {
	data := filepath.Join(string(filepath.Separator), "data")
	stage := filepath.Join(data, "archives", ".staging", "1")
	ok := archiveStageJournal{ArchiveID: 1, TaskID: "9", Moves: []archiveFileMove{{
		Source: filepath.Join(data, "tasks", "9"), Relative: filepath.Join("files", "tasks", "9"),
	}}}
	if err := validateArchiveStageJournal(data, stage, ok); err != nil {
		t.Fatal(err)
	}
	bad := ok
	bad.Moves = []archiveFileMove{{Source: filepath.Join(string(filepath.Separator), "etc", "cron.d", "x"), Relative: "files/x"}}
	if err := validateArchiveStageJournal(data, stage, bad); err == nil {
		t.Fatal("journal source outside the data directory was accepted")
	}
	climb := ok
	climb.Moves = []archiveFileMove{{Source: filepath.Join(data, "tasks", "9"), Relative: filepath.Join("..", "..", "outside")}}
	if err := validateArchiveStageJournal(data, stage, climb); err == nil {
		t.Fatal("journal relative path climbed out of the payload")
	}
}
