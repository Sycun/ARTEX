package agent

import (
	"context"
	"fmt"
	"strings"
	"time"
)

const (
	factProvenanceRecorded   = "recorded_activity"
	factProvenanceCaptured   = "captured_traffic"
	factProvenanceOperator   = "operator_input"
	factProvenanceUnverified = "unverified"
	factEvidenceMinRunes     = 12
	factEvidenceMaxLines     = 20
	factCaptureWindowBefore  = 10 * time.Minute
	factCaptureWindowAfter   = 2 * time.Minute
)

// FactTrafficLookup is the proxy capture store seen from the fact layer.
type FactTrafficLookup interface {
	ResponseContaining(lines []string, fromTS, toTS int64) (id string, ok bool, err error)
}

func (t *ToolSet) SetFactTraffic(l FactTrafficLookup) { t.factTraffic = l }

func (t *ToolSet) SetTrafficProofChecker(fn func(ctx context.Context, trafficID string) (bool, error)) {
	t.trafficProofChecker = fn
}

func (t *ToolSet) SetGateConstantStrict(strict bool) { t.strictGateConstant = &strict }

func normalizeFactSource(s string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(s))
	if norm == "" {
		return factSourceInference, nil
	}
	for _, v := range factSources {
		if norm == v {
			return v, nil
		}
	}
	return "", fmt.Errorf("source %q is not valid: use one of %s (omit it for inference)", s, strings.Join(factSources, ", "))
}

// factQuotedLines returns every non-blank evidence line, once each. ok is
// false when there are more than factEvidenceMaxLines of them.
func factQuotedLines(evidence string) (lines []string, ok bool) {
	seen := map[string]bool{}
	for _, raw := range strings.Split(evidence, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || seen[line] {
			continue
		}
		seen[line] = true
		lines = append(lines, line)
	}
	return lines, len(lines) <= factEvidenceMaxLines
}

func factEvidenceLines(evidence string) []string {
	out := make([]string, 0, 4)
	seen := map[string]bool{}
	for _, raw := range strings.Split(evidence, "\n") {
		line := strings.TrimSpace(raw)
		if len([]rune(line)) < factEvidenceMinRunes || seen[line] {
			continue
		}
		seen[line] = true
		out = append(out, line)
		if len(out) == factEvidenceMaxLines {
			break
		}
	}
	return out
}

func (t *ToolSet) factProvenance(source, evidence string, intent int64) (status string, activityID int64, trafficID, note string) {
	if source == factSourceOperatorInput {
		return factProvenanceOperator, 0, "", ""
	}
	if intent <= 0 || t == nil || t.ts == nil {
		return factProvenanceUnverified, 0, "", "no intent was recorded, so no activity could corroborate the evidence"
	}
	lines := factEvidenceLines(evidence)
	if len(lines) == 0 {
		return factProvenanceUnverified, 0, "", "evidence is missing or too short to quote a recorded activity; a fact proves a goal only when its evidence is tied to one"
	}
	if source == factSourceToolOutput {
		quoted, fits := factQuotedLines(evidence)
		if !fits {
			return factProvenanceUnverified, 0, "", fmt.Sprintf("evidence has more than %d lines; quote only the few output lines that prove the fact, each exactly as the tool printed it", factEvidenceMaxLines)
		}
		id, _, ok, echoed, incomplete, err := t.ts.ToolResultActivityContainingEvidence(intent, lines, quoted)
		if err != nil {
			return factProvenanceUnverified, 0, "", "the recorded tool activity could not be read, so the evidence is unverified"
		}
		if echoed {
			return factProvenanceUnverified, 0, "", "the quoted tool output also appears in the input of an earlier tool call of this task (a heredoc, echo, printf, or a file written and read back), and text written into a tool's input is not an observation; quote output the tool produced, not text it was given"
		}
		if incomplete {
			return factProvenanceUnverified, 0, "", "a line of the evidence is not in the recorded tool_result that holds the rest: every evidence line must quote that one tool output verbatim; put the command and any commentary in detail, not in evidence"
		}
		if !ok {
			return factProvenanceUnverified, 0, "", "evidence does not quote any line of this intent's recorded tool_result activity; quote the tool output verbatim instead of paraphrasing it"
		}
		return factProvenanceRecorded, id, "", ""
	}
	id, at, ok, err := t.ts.ActivityContainingEvidence(intent, lines)
	if err != nil {
		return factProvenanceUnverified, 0, "", "the recorded activity could not be read, so the evidence is unverified"
	}
	if !ok {
		return factProvenanceUnverified, 0, "", "evidence does not quote any line of this intent's recorded activity; quote the output verbatim instead of paraphrasing it"
	}
	if t.factTraffic != nil && !at.IsZero() {
		from, to := at.Add(-factCaptureWindowBefore).Unix(), at.Add(factCaptureWindowAfter).Unix()
		if tid, hit, _ := t.factTraffic.ResponseContaining(lines, from, to); hit && tid != "" {
			return factProvenanceCaptured, id, tid, ""
		}
	}
	return factProvenanceRecorded, id, "", ""
}
