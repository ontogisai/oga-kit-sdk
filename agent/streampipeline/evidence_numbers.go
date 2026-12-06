package streampipeline

import (
	"math/big"
	"strings"
	"unicode/utf8"
)

// numberToken is a number as written in text, with what is written around it
// that decides whether it is a figure: a currency symbol before it, a percent
// sign, a scale suffix or scale word after it.
type numberToken struct {
	start, end int      // byte range of the token, currency and scale word included
	shown      *big.Rat // the number as written, without sign or scale
	decimals   int      // digits after the decimal point
	separators bool     // written with thousands separators
	currency   bool
	percent    bool
	scaleWord  bool     // a scale suffix ("bn", "$3M") or word ("billion")
	scale      *big.Rat // 1 without a scale
	glued      bool     // letters glued to the digits ("10th", "3M" without a currency): not a figure
	dotted     bool     // a second decimal point ("1.18.1"): not a figure
}

type scanStatus int

const (
	scanNone     scanStatus = iota // no number starts here
	scanOK                         // a number token, decided
	scanNeedMore                   // the text ends inside the token: wait for more
)

var (
	ratOne      = big.NewRat(1, 1)
	ratThousand = big.NewRat(1_000, 1)
	ratMillion  = big.NewRat(1_000_000, 1)
	ratBillion  = big.NewRat(1_000_000_000, 1)
	ratTrillion = big.NewRat(1_000_000_000_000, 1)
)

// scaleWords are the words after a number that give its scale or make it a
// percentage. Matched case-insensitively, as whole words.
var scaleWords = map[string]*big.Rat{
	"thousand": ratThousand,
	"million":  ratMillion,
	"billion":  ratBillion,
	"trillion": ratTrillion,
}

// scaleSuffixes are glued to the digits. The single letters count only after
// a currency symbol or on a decimal ("$3M", "4.5B"); bare, they are names
// ("3M") and the token is not a figure.
var scaleSuffixes = map[string]*big.Rat{
	"k": ratThousand, "K": ratThousand,
	"m": ratMillion, "M": ratMillion, "mn": ratMillion, "MN": ratMillion,
	"b": ratBillion, "B": ratBillion, "bn": ratBillion, "BN": ratBillion,
	"t": ratTrillion, "T": ratTrillion, "tn": ratTrillion, "TN": ratTrillion,
}

func isASCIIDigit(b byte) bool  { return b >= '0' && b <= '9' }
func isASCIILetter(b byte) bool { return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') }

// isCurrencySymbol reports whether r is a currency symbol that may precede a
// figure.
func isCurrencySymbol(r rune) bool {
	switch r {
	case '$', '€', '£', '¥', '₹', '₩', '₫', '₱', '฿', '₣':
		return true
	}
	return false
}

// isFigure reports whether a token is a figure the check applies to: a number
// with a currency, a percent sign or a scale, a decimal, or an integer written
// with thousands separators. Years, ordinals, list numbers and small counts
// are not.
func (t numberToken) isFigure() bool {
	if t.glued || t.dotted || t.shown == nil {
		return false
	}
	return t.currency || t.percent || t.scaleWord || t.decimals > 0 || t.separators
}

// value is the number with its scale applied.
func (t numberToken) value() *big.Rat {
	if t.scale == nil {
		return new(big.Rat).Set(t.shown)
	}
	return new(big.Rat).Mul(t.shown, t.scale)
}

// scanNumber reads the number token starting at s[i], which is a currency
// symbol or a digit. final is true when no more text will follow s.
//
//nolint:gocyclo,gocognit,funlen // One linear left-to-right scan of a token grammar; splitting it scatters the grammar.
func scanNumber(s string, i int, final bool) (numberToken, scanStatus) {
	tok := numberToken{start: i, scale: ratOne}
	j := i
	if j < len(s) {
		if r, sz := utf8.DecodeRuneInString(s[j:]); isCurrencySymbol(r) {
			tok.currency = true
			j += sz
			if j < len(s) && s[j] == ' ' {
				j++
			}
		}
	}
	if j >= len(s) {
		if tok.currency && !final {
			return tok, scanNeedMore
		}
		return tok, scanNone
	}
	if !isASCIIDigit(s[j]) {
		return tok, scanNone
	}

	// Integer part, with thousands separators when the first group has at most
	// three digits and every later group exactly three.
	digitsStart := j
	k := j
	for k < len(s) && isASCIIDigit(s[k]) {
		k++
	}
	if k == len(s) && !final {
		return tok, scanNeedMore
	}
	var intDigits strings.Builder
	intDigits.WriteString(s[digitsStart:k])
	if k-digitsStart <= 3 {
		for k < len(s) && s[k] == ',' {
			if k+4 > len(s) {
				if !final && allDigits(s[k+1:]) {
					return tok, scanNeedMore
				}
				break
			}
			if !allDigits(s[k+1 : k+4]) {
				break
			}
			if k+4 == len(s) && !final {
				return tok, scanNeedMore
			}
			if k+4 < len(s) && isASCIIDigit(s[k+4]) {
				break
			}
			intDigits.WriteString(s[k+1 : k+4])
			tok.separators = true
			k += 4
		}
	}

	// Fraction.
	frac := ""
	if k < len(s) && s[k] == '.' {
		if k+1 == len(s) {
			if !final {
				return tok, scanNeedMore
			}
		} else if isASCIIDigit(s[k+1]) {
			m := k + 1
			for m < len(s) && isASCIIDigit(s[m]) {
				m++
			}
			if m == len(s) && !final {
				return tok, scanNeedMore
			}
			frac = s[k+1 : m]
			k = m
			// A second decimal point makes it a version or an address.
			if k < len(s) && s[k] == '.' {
				if k+1 == len(s) && !final {
					return tok, scanNeedMore
				}
				if k+1 < len(s) && isASCIIDigit(s[k+1]) {
					for k < len(s) && (isASCIIDigit(s[k]) || s[k] == '.') {
						k++
					}
					tok.dotted = true
					tok.end = k
					return tok, scanOK
				}
			}
		}
	}
	tok.decimals = len(frac)
	num := intDigits.String()
	if frac != "" {
		num += "." + frac
	}
	shown, ok := new(big.Rat).SetString(num)
	if !ok {
		return tok, scanNone
	}
	tok.shown = shown

	// What is glued after the digits.
	if k < len(s) {
		switch {
		case s[k] == '%':
			tok.percent = true
			k++
		case isASCIILetter(s[k]):
			m := k
			for m < len(s) && isASCIILetter(s[m]) {
				m++
			}
			if m == len(s) && !final {
				return tok, scanNeedMore
			}
			suffix := s[k:m]
			switch {
			case strings.EqualFold(suffix, "bps") || strings.EqualFold(suffix, "bp"):
				tok.scaleWord = true
			case scaleSuffixes[suffix] != nil && (len(suffix) > 1 || tok.currency || tok.decimals > 0):
				tok.scale = scaleSuffixes[suffix]
				tok.scaleWord = true
			case suffix == "x" || suffix == "X":
				// A multiple ("1.5x"): the number stays as written.
			default:
				tok.glued = true
			}
			k = m
		}
	}

	// A scale word after one space.
	if !tok.glued && !tok.percent && k < len(s) && s[k] == ' ' {
		m := k + 1
		for m < len(s) && isASCIILetter(s[m]) {
			m++
		}
		word := strings.ToLower(s[k+1 : m])
		if m == len(s) && !final && (word == "" || isScaleWordPrefix(word)) {
			return tok, scanNeedMore
		}
		switch {
		case scaleWords[word] != nil:
			tok.scale = scaleWords[word]
			tok.scaleWord = true
			k = m
		case word == "percent":
			tok.percent = true
			k = m
		case word == "bps":
			tok.scaleWord = true
			k = m
		case word == "per" || word == "basis":
			rest := " cent"
			if word == "basis" {
				rest = " points"
			}
			if strings.HasPrefix(strings.ToLower(s[m:]), rest) {
				end := m + len(rest)
				if end == len(s) || !isASCIILetter(s[end]) {
					if word == "per" {
						tok.percent = true
					} else {
						tok.scaleWord = true
					}
					k = end
				}
			} else if !final && strings.HasPrefix(rest, strings.ToLower(s[m:])) {
				return tok, scanNeedMore
			}
		}
	}
	tok.end = k
	return tok, scanOK
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if !isASCIIDigit(s[i]) {
			return false
		}
	}
	return true
}

// isScaleWordPrefix reports whether w may still grow into a scale word.
func isScaleWordPrefix(w string) bool {
	for _, c := range []string{"thousand", "million", "billion", "trillion", "percent", "per", "bps", "basis"} {
		if strings.HasPrefix(c, w) {
			return true
		}
	}
	return false
}

// scanNumbers returns every number written in s (evidence text). A number
// starts at a currency symbol or at a digit that does not continue a word or
// another number.
func scanNumbers(s string) []numberToken {
	var out []numberToken
	for i := 0; i < len(s); {
		r, sz := utf8.DecodeRuneInString(s[i:])
		start := isCurrencySymbol(r) || (isASCIIDigit(s[i]) && (i == 0 || !continuesNumberOrWord(s[i-1])))
		if !start {
			i += sz
			continue
		}
		tok, st := scanNumber(s, i, true)
		if st != scanOK {
			i += sz
			continue
		}
		if tok.shown != nil && !tok.glued && !tok.dotted {
			out = append(out, tok)
		}
		if tok.end <= i {
			i += sz
		} else {
			i = tok.end
		}
	}
	return out
}

func continuesNumberOrWord(b byte) bool {
	return isASCIIDigit(b) || isASCIILetter(b) || b == '.' || b == ','
}

// roundEqual reports whether x, shown at decimals places, reads as shown:
// rounded half-up or truncated. Both are compared as absolute values.
func roundEqual(x, shown *big.Rat, decimals int) bool {
	ax := new(big.Rat).Abs(x)
	as := new(big.Rat).Abs(shown)
	pow := new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil))
	target := new(big.Rat).Mul(as, pow)
	if !target.IsInt() {
		return false
	}
	scaled := new(big.Rat).Mul(ax, pow)
	trunc := new(big.Int).Quo(scaled.Num(), scaled.Denom())
	if trunc.Cmp(target.Num()) == 0 {
		return true
	}
	half := new(big.Rat).Add(scaled, big.NewRat(1, 2))
	rounded := new(big.Int).Quo(half.Num(), half.Denom())
	return rounded.Cmp(target.Num()) == 0
}
