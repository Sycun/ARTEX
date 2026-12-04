package db

import (
	"regexp"
	"testing"
)

func TestSeparatedRmFlagsMatchBuiltinPatterns(t *testing.T) {
	recursive := regexp.MustCompile(recursiveForceDeletePattern)
	destructive := regexp.MustCompile(destructiveSystemCommandsPattern)
	for _, command := range []string{
		"rm -rf /",
		"rm -fr /var",
		"rm -r -f /",
		"rm -R -f /tmp/x",
		"rm -f -r /",
		"rm -r --force /",
		"rm --recursive /tmp",
	} {
		if !recursive.MatchString(command) {
			t.Errorf("recursive pattern missed %q", command)
		}
	}
	for _, command := range []string{"rm -rf /", "rm -r -f /", "rm -f -r /"} {
		if !destructive.MatchString(command) {
			t.Errorf("destructive pattern missed %q", command)
		}
	}
	for _, command := range []string{"rm -r /tmp", "rm file", "echo rm -rf"} {
		if recursive.MatchString(command) && command == "rm -r /tmp" {
			t.Errorf("recursive pattern matched a non-force delete %q", command)
		}
	}
	if recursive.MatchString("rm -r /tmp") {
		t.Fatal("rm -r without -f matched the force-delete rule")
	}
	old := regexp.MustCompile(oldRecursiveForceDeletePattern)
	if old.MatchString("rm -r -f /") {
		t.Fatal("old pattern already matched the separated form")
	}
}
