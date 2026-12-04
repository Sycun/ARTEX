package server

import "os"

// privateDataDirs are the data subdirectories only the server process reads:
// Norma's transcripts and the noa compression archives.
var privateDataDirs = []string{"transcripts", "noa"}

// disableNormaRipgrepInstall stops Norma's Grep from running an unpinned
// `npm install -g @vscode/ripgrep` when rg is absent on PATH.
func disableNormaRipgrepInstall() {
	_ = os.Setenv("NORMA_RIPGREP_NO_INSTALL", "1")
}
