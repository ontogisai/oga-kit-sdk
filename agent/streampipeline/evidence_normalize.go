package streampipeline

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// normText is a text in the form quotations are compared in, with each byte of
// the normalized form mapped back to the original text, so a match can be
// rendered with the source's own characters.
type normText struct {
	orig string // the original text, in Unicode NFC
	s    string // the normalized text
	// start[i] and end[i] are the byte range in orig of the rune that produced
	// byte i of s.
	start []int
	end   []int
}

// The normalization is a fixed set, and nothing else: Unicode NFC, runs of
// whitespace as one space, quote and dash variants as their ASCII form, the
// ellipsis character as three dots, and soft hyphens and zero-width characters
// removed. There is no case folding and no approximate matching.

// normalizeText normalizes s with the byte map back into it.
func normalizeText(s string) normText {
	orig := norm.NFC.String(s)
	n := normText{orig: orig}
	var b strings.Builder
	b.Grow(len(orig))
	n.start = make([]int, 0, len(orig))
	n.end = make([]int, 0, len(orig))
	inSpace := false
	for i := 0; i < len(orig); {
		r, size := utf8.DecodeRuneInString(orig[i:])
		j := i + size
		if isQuoteSpace(r) {
			if inSpace {
				// Extend the previous space to cover this rune too.
				n.end[len(n.end)-1] = j
			} else {
				b.WriteByte(' ')
				n.start = append(n.start, i)
				n.end = append(n.end, j)
				inSpace = true
			}
			i = j
			continue
		}
		inSpace = false
		repl, drop := normalizeRune(r)
		if drop {
			i = j
			continue
		}
		for k := 0; k < len(repl); k++ {
			b.WriteByte(repl[k])
			n.start = append(n.start, i)
			n.end = append(n.end, j)
		}
		i = j
	}
	n.s = b.String()
	return n
}

// normalizeQuote normalizes a quotation as the model wrote it, trimmed.
func normalizeQuote(s string) string {
	return strings.TrimSpace(normalizeText(s).s)
}

// render returns the original text of the normalized range [a, b), with its
// whitespace runs as single spaces and the dropped characters left out, so the
// rendered text equals the matched text under the normalization.
func (n normText) render(a, b int) string {
	if a >= b || a < 0 || b > len(n.s) {
		return ""
	}
	raw := n.orig[n.start[a]:n.end[b-1]]
	var out strings.Builder
	out.Grow(len(raw))
	inSpace := false
	for _, r := range raw {
		if isQuoteSpace(r) {
			if !inSpace {
				out.WriteByte(' ')
			}
			inSpace = true
			continue
		}
		inSpace = false
		if _, drop := normalizeRune(r); drop {
			continue
		}
		out.WriteRune(r)
	}
	return strings.TrimSpace(out.String())
}

// isQuoteSpace reports whether r counts as whitespace for matching.
func isQuoteSpace(r rune) bool {
	return unicode.IsSpace(r) || r == '\u00a0' || r == '\u2007' || r == '\u202f'
}

// normalizeRune maps one rune: its normalized form, or drop for a rune left
// out.
func normalizeRune(r rune) (repl string, drop bool) {
	switch r {
	case '\u00ad', '\u200b', '\u200c', '\u200d', '\u2060', '\ufeff':
		return "", true
	case '\u2018', '\u2019', '\u201a', '\u201b', '\u2032':
		return "'", false
	case '\u201c', '\u201d', '\u201e', '\u201f', '\u2033', '\u00ab', '\u00bb':
		return `"`, false
	case '\u2010', '\u2011', '\u2012', '\u2013', '\u2014', '\u2015', '\u2212':
		return "-", false
	case '\u2026':
		return "...", false
	}
	return string(r), false
}
