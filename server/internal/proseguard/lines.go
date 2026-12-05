package proseguard

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// NormalizeRanges validates, sorts and merges 1-based inclusive LF line ranges
// [Start, End] and returns the normalized slice and its SHA-256 hex digest.
func NormalizeRanges(ranges []LineRange) ([]LineRange, string, error) {
	if ranges == nil {
		return nil, "", nil
	}
	cleaned := make([]LineRange, 0, len(ranges))
	for _, r := range ranges {
		if r[0] < 1 || r[1] < r[0] {
			return nil, "", fmt.Errorf("invalid line range [%d, %d]; expected 1 <= start <= end", r[0], r[1])
		}
		cleaned = append(cleaned, r)
	}
	sort.Slice(cleaned, func(i, j int) bool {
		if cleaned[i][0] != cleaned[j][0] {
			return cleaned[i][0] < cleaned[j][0]
		}
		return cleaned[i][1] < cleaned[j][1]
	})
	merged := make([]LineRange, 0, len(cleaned))
	for _, r := range cleaned {
		if len(merged) > 0 && r[0] <= merged[len(merged)-1][1]+1 {
			if r[1] > merged[len(merged)-1][1] {
				merged[len(merged)-1][1] = r[1]
			}
		} else {
			merged = append(merged, r)
		}
	}
	encoded, err := json.Marshal(merged)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(encoded)
	return merged, hex.EncodeToString(sum[:]), nil
}

// splitLFLines splits text on "\n", matching Git hunk line counting (`git diff -U0`).
// A trailing "\n" does not add a phantom empty line at the end.
func splitLFLines(text string) []string {
	if text == "" {
		return nil
	}
	trimmed := strings.TrimSuffix(text, "\n")
	if trimmed == "" {
		return []string{""}
	}
	return strings.Split(trimmed, "\n")
}

// ChangedLineRanges returns 1-based inclusive LF ("\n") line ranges in newText
// that were added or modified compared with oldText (Myers O(ND) diff).
// Unchanged lines never appear in the returned slice. When newText only deletes
// lines or equals oldText, an empty non-nil slice []LineRange{} is returned.
func ChangedLineRanges(oldText, newText string) []LineRange {
	if oldText == newText {
		return []LineRange{}
	}
	a := splitLFLines(oldText)
	b := splitLFLines(newText)
	if len(b) == 0 {
		return []LineRange{}
	}
	if len(a) == 0 {
		return []LineRange{{1, len(b)}}
	}

	// Trim matching prefix and suffix first for fast common edits.
	prefix := 0
	for prefix < len(a) && prefix < len(b) && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(a)-prefix && suffix < len(b)-prefix && a[len(a)-1-suffix] == b[len(b)-1-suffix] {
		suffix++
	}
	aMid := a[prefix : len(a)-suffix]
	bMid := b[prefix : len(b)-suffix]
	if len(bMid) == 0 {
		return []LineRange{}
	}
	if len(aMid) == 0 {
		return []LineRange{{prefix + 1, prefix + len(bMid)}}
	}

	changedMid := myersChangedB(aMid, bMid)
	ranges := make([]LineRange, 0, len(changedMid))
	for _, idx := range changedMid {
		lineNo := prefix + idx + 1
		if len(ranges) > 0 && lineNo == ranges[len(ranges)-1][1]+1 {
			ranges[len(ranges)-1][1] = lineNo
		} else {
			ranges = append(ranges, LineRange{lineNo, lineNo})
		}
	}
	return ranges
}

// myersChangedB returns the 0-based indexes in b that are NOT part of an LCS with a.
func myersChangedB(a, b []string) []int {
	n, m := len(a), len(b)
	maxD := n + m
	offset := maxD
	v := make([]int, 2*maxD+1)
	trace := make([][]int, 0, 64)

	foundD := maxD
	for d := 0; d <= maxD; d++ {
		snapshot := make([]int, len(v))
		copy(snapshot, v)
		trace = append(trace, snapshot)
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
				x = v[offset+k+1]
			} else {
				x = v[offset+k-1] + 1
			}
			y := x - k
			for x < n && y < m && a[x] == b[y] {
				x++
				y++
			}
			v[offset+k] = x
			if x >= n && y >= m {
				foundD = d
				goto backtrack
			}
		}
	}

backtrack:
	matchedB := make([]bool, m)
	x, y := n, m
	for d := foundD; d > 0; d-- {
		prevV := trace[d]
		k := x - y
		var prevK int
		if k == -d || (k != d && prevV[offset+k-1] < prevV[offset+k+1]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := prevV[offset+prevK]
		prevY := prevX - prevK
		for x > prevX && y > prevY {
			x--
			y--
			matchedB[y] = true
		}
		x, y = prevX, prevY
	}
	for x > 0 && y > 0 {
		x--
		y--
		matchedB[y] = true
	}

	var changed []int
	for j := 0; j < m; j++ {
		if !matchedB[j] {
			changed = append(changed, j)
		}
	}
	return changed
}

// isPythonNonLFSplitRune reports whether r is split by Python str.splitlines()
// despite not being "\n". Note "\r" in "\r\n" is handled separately by caller.
func isPythonNonLFSplitRune(r rune) bool {
	switch r {
	case '\v', '\f', '\x1c', '\x1d', '\x1e', '\u0085', '\u2028', '\u2029':
		return true
	default:
		return false
	}
}

// NormalizeForLFCoordinates inspects valid UTF-8 text for non-LF Python
// splitlines separators (lone "\r", "\v", "\f", U+001C..U+001E, U+0085, U+2028,
// U+2029). When none exist, it returns (text, false). Otherwise it replaces
// each such separator rune with a single space ' ', preserving exact 1-based
// LF ("\n") line numbers and 1-based rune columns while keeping "\r\n" intact.
func NormalizeForLFCoordinates(text string) (string, bool) {
	changed := false
	for i := 0; i < len(text); {
		r, width := utf8.DecodeRuneInString(text[i:])
		if r == '\r' {
			if i+1 >= len(text) || text[i+1] != '\n' {
				changed = true
				break
			}
		} else if isPythonNonLFSplitRune(r) {
			changed = true
			break
		}
		i += width
	}
	if !changed {
		return text, false
	}

	var sb strings.Builder
	sb.Grow(len(text))
	for i := 0; i < len(text); {
		r, width := utf8.DecodeRuneInString(text[i:])
		if r == '\r' && (i+1 >= len(text) || text[i+1] != '\n') {
			sb.WriteByte(' ')
			i += width
			continue
		}
		if isPythonNonLFSplitRune(r) {
			sb.WriteByte(' ')
			i += width
			continue
		}
		sb.WriteString(text[i : i+width])
		i += width
	}
	return sb.String(), true
}

// lfLineTable indexes 0-based LF ("\n") lines and their UTF-8 byte offsets in raw text.
type lfLineTable struct {
	lines      []string // each line without trailing "\n" or "\r\n"
	byteStarts []int    // byte offset in original text where each LF line begins
}

func buildLFLineTable(text string) lfLineTable {
	parts := strings.Split(text, "\n")
	lines := make([]string, len(parts))
	starts := make([]int, len(parts))
	offset := 0
	for i, p := range parts {
		starts[i] = offset
		offset += len(p) + 1 // +1 for "\n"
		if strings.HasSuffix(p, "\r") {
			lines[i] = p[:len(p)-1]
		} else {
			lines[i] = p
		}
	}
	return lfLineTable{lines: lines, byteStarts: starts}
}

func runeColToByteOffset(line string, col1Based int) int {
	if col1Based <= 1 {
		return 0
	}
	targetRunes := col1Based - 1
	count := 0
	for byteIdx := range line {
		if count == targetRunes {
			return byteIdx
		}
		count++
	}
	return len(line)
}

// RecomputeViolationBytes updates v's ByteOffset, ByteLength and FindingSpan
// against the original untouched text using 1-based LF (Line, Col, EndLine, EndCol).
func (tbl lfLineTable) RecomputeViolationBytes(v *Violation) {
	if len(tbl.lines) == 0 {
		return
	}
	sIdx := clampIndex(v.Line-1, len(tbl.lines))
	eIdx := clampIndex(v.EndLine-1, len(tbl.lines))
	bStart := tbl.byteStarts[sIdx] + runeColToByteOffset(tbl.lines[sIdx], v.Col)
	bEnd := tbl.byteStarts[eIdx] + runeColToByteOffset(tbl.lines[eIdx], v.EndCol)
	if bEnd < bStart {
		bEnd = bStart
	}
	v.ByteOffset = bStart
	v.ByteLength = bEnd - bStart
	v.FindingSpan = FindingSpan{
		Line:       v.Line,
		Col:        v.Col,
		EndLine:    v.EndLine,
		EndCol:     v.EndCol,
		ByteOffset: v.ByteOffset,
		ByteLength: v.ByteLength,
	}
}

func clampIndex(idx, n int) int {
	if idx < 0 {
		return 0
	}
	if idx >= n {
		return n - 1
	}
	return idx
}
