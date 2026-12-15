package issueworkflow

import (
	"regexp"
	"strings"
)

// red_proof (CHE-12995): an entry gate of the Bug workflow. It holds once the
// issue has a comment that records a failing proof: a RED: line whose value is
// an http(s) URL or is followed by a closed fenced block with content, and a
// separate "Base: <sha>" line (also "Base SHA:") naming the base commit the
// proof ran on, 7 to 40 hex characters, in the same comment. Hex inside the
// proof itself (a URL, test output) does not count as the base SHA. It
// reads the whole comment history, so a review return to the step passes once
// the proof exists. The comment is text an agent wrote, so every value that
// cannot be read fails closed.

const GuardRedProof = "red_proof"

var (
	redLineRe = regexp.MustCompile(`(?i)^[\s>*_\-]*RED[\s*_]*:[\s*_]*(.*?)[\s*_]*$`)
	// redBaseRe reads the "Base: <sha>" line; the SHA is the first token of the value.
	redBaseRe = regexp.MustCompile("(?i)^[\\s>*_\\-]*Base(?:[\\s_-]*SHA)?[\\s*_]*:[\\s*_`]*[0-9a-f]{7,40}\\b")
)

// REDFacts is what red_proof reads.
type REDFacts struct {
	// Err is a failed read; the gate fails closed.
	Err string
	// Bodies are every comment of the issue, oldest first.
	Bodies []string
}

// redProofParts reports what a comment holds of a red proof: a RED: line at
// all, such a line with proof (URL or fenced block), and a base SHA.
func redProofParts(body string) (line, proof, sha bool) {
	lines := strings.Split(body, "\n")
	inFence := false
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			// Output inside a fence is proof, not the base SHA.
			continue
		}
		if redBaseRe.MatchString(strings.TrimRight(l, "\r")) {
			sha = true
		}
		m := redLineRe.FindStringSubmatch(strings.TrimRight(l, "\r"))
		if m == nil {
			continue
		}
		line = true
		if httpURLRe.MatchString(m[1]) || fencedBlockFollows(lines[i+1:]) {
			proof = true
		}
	}
	return line, proof, sha
}

// HasRedProof reports whether one comment carries a RED: line with proof and a
// base SHA.
func HasRedProof(body string) bool {
	_, proof, sha := redProofParts(body)
	return proof && sha
}

// Refusal is empty when the gate holds, else the furthest fact that is missing.
func (f *REDFacts) Refusal() string {
	if f == nil {
		return "RED facts were not loaded"
	}
	if f.Err != "" {
		return f.Err
	}
	var anyLine, anyProof bool
	for _, b := range f.Bodies {
		line, proof, sha := redProofParts(b)
		if proof && sha {
			return ""
		}
		anyLine = anyLine || line
		anyProof = anyProof || proof
	}
	switch {
	case !anyLine:
		return "no comment on the issue has a RED: line"
	case !anyProof:
		return "no RED: line has an http(s) URL or a closed fenced block with content right after it"
	}
	return "no comment with a RED: proof has a Base: <sha> line (7 to 40 hex characters) outside the proof"
}

func redFix() string {
	return "comment a RED: line with an http(s) URL or a fenced block of the failing output, and a separate Base: <sha> line (7 to 40 hex characters) with the commit it failed on, in the same comment, then retry the move"
}
