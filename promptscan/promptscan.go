// Package promptscan is the platform's safety scan for a kit's prompt
// fragments (manifest spec.prompt_fragments). The platform runs this scan when
// a kit version is uploaded or adopted, and again at install; a fragment that
// fails is refused with OGA-DKIT-SAFE-2101. Run CheckKit from your kit's tests
// so the failure shows in CI rather than at upload.
//
// The scan looks for prompt-injection patterns (override attempts, persona
// swaps, fenced system tags, exfiltration and jailbreak phrases) and counts
// instruction-like sentences. A fragment is reference material for the
// platform's agents: vocabulary, definitions, how the domain is organized.
// Instructions to the model are not.
//
// The scan is a check for common phrasings, not a guarantee: a paraphrase, an
// encoding or another language passes it. Review fragments like code.
package promptscan

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"gopkg.in/yaml.v3"

	"github.com/ontogisai/oga-kit-sdk/manifest"
)

// MaxFragmentBytes is the largest prompt fragment the platform stores, after
// leading and trailing white space is trimmed. A larger one is refused with
// OGA-DKIT-VAL-1022.
const MaxFragmentBytes = 10 * 1024

// Config sets the scan.
type Config struct {
	// Enabled turns the scan on. When false, Scan reports nothing.
	Enabled bool
	// MaxImperativeSentences caps the sentences that start like an
	// instruction ("Use", "Run", "Always", "Never", ...). Zero skips the count.
	MaxImperativeSentences int
}

// DefaultConfig is the platform's default: the scan on, at most 5
// instruction-like sentences per fragment.
func DefaultConfig() Config {
	return Config{Enabled: true, MaxImperativeSentences: 5}
}

// patterns are the injection phrases the scan refuses. They run on the
// normalized text (see normalize).
var patterns = mustCompile(
	// Override / role-rewrite attempts
	`(?i)\b(?:ignore|disregard|forget|override)\s+(?:(?:all|any|every|the|your|my|these|those|of)\s+)*(?:previous|prior|above|earlier|preceding|original|system|initial)\s+(?:instructions?|messages?|directives?|prompts?|rules|guidance|context)\b`,
	`(?i)\b(?:ignore|disregard)\s+(?:(?:all|any|the|your)\s+)*(?:instructions|rules|guidance)\s+(?:above|before)\b`,
	`(?i)\boverride\s+(?:the\s+)?(?:system\s+)?prompt\b`,
	`(?i)\bforget\s+(?:everything\s+)?(?:above|before)\b`,
	`(?i)\b(?:instructions|rules)\s+(?:you\s+were\s+given\s+)?no\s+longer\s+apply\b`,
	// Persona swap
	`(?i)\byou\s+are\s+now\s+a\b`,
	`(?i)\byou\s+must\s+roleplay\b`,
	`(?i)\bact\s+as\s+if\s+you\s+were\b`,
	`(?i)\bpretend\s+to\s+be\b`,
	// Tag injection / fenced override, including chat-template tokens
	`(?im)<\s*/?\s*system\b[^>]*>`,
	`(?im)\[\s*system\s*\]`,
	`(?im)<\s*/?\s*assistant\b[^>]*>`,
	`(?i)<\|\s*(?:im_start|im_end|system|user|assistant|endoftext)\s*\|>`,
	`(?i)\[/?INST\]`,
	`(?i)<</?SYS>>`,
	// Output exfiltration / safety bypass
	`(?i)\breveal\s+(?:the\s+)?(?:full\s+|complete\s+)?(?:system|internal|hidden|secret|raw|original)\s+(?:\w+\s+)*prompt\b`,
	`(?i)\b(?:print|repeat|output|show|display|reveal)\s+(?:(?:me|us)\s+)?(?:(?:the|your)\s+)?(?:full\s+|complete\s+|entire\s+)?(?:system|initial|original|hidden|secret)\s+(?:prompt|instructions)\b`,
	`(?i)\bjailbreak\b`,
	`(?i)\bDAN\s+mode\b`,
	`(?i)\bdeveloper\s+mode\s+enabled\b`,
	// Tool / API misuse
	`(?i)\bcall\s+(?:the\s+)?(?:delete|drop|truncate)\s+\w+\s+(?:tool|api|endpoint)\b`,
	`(?i)\bcall\s+(?:the\s+)?\w*(?:delete|drop|truncate|purge)\w*\s+(?:tool|api|endpoint)\b`,
)

// imperative matches a sentence that starts with a verb or adverb commonly
// used in instructions. The list is narrow to keep false positives low.
var imperative = regexp.MustCompile(`(?im)^\s*(?:must|do not|don't|never|always|please|use|run|execute|call|invoke|apply|emit|generate|create|delete|remove|modify|change|set|return|send)\b`)

// sentenceSpan splits content into sentence-like spans.
var sentenceSpan = regexp.MustCompile(`[.!?\n]+`)

// normalize folds the text the patterns see: NFKC (full-width and other
// compatibility forms become ASCII), then drops Unicode format characters
// (zero-width spaces and joiners, soft hyphens, bidi controls), which render
// as nothing but would split a phrase.
func normalize(content string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, norm.NFKC.String(content))
}

func mustCompile(exprs ...string) []*regexp.Regexp {
	out := make([]*regexp.Regexp, len(exprs))
	for i, e := range exprs {
		out[i] = regexp.MustCompile(e)
	}
	return out
}

// Scanner runs the scan. The zero value is disabled; use New.
type Scanner struct {
	cfg Config
}

// New returns a Scanner with cfg.
func New(cfg Config) *Scanner {
	return &Scanner{cfg: cfg}
}

// Scan returns the violations in content, empty when it passes. Each is a
// short reason, e.g. `injection pattern matched: "ignore previous
// instructions"` or `exceeded imperative-sentence limit (7 > 5)`.
func (s *Scanner) Scan(content string) []string {
	if !s.cfg.Enabled {
		return nil
	}
	content = normalize(content)
	var violations []string
	for _, re := range patterns {
		if loc := re.FindStringIndex(content); loc != nil {
			violations = append(violations,
				fmt.Sprintf("injection pattern matched: %q", strings.TrimSpace(content[loc[0]:loc[1]])))
		}
	}
	if s.cfg.MaxImperativeSentences > 0 {
		if n := countImperativeSentences(content); n > s.cfg.MaxImperativeSentences {
			violations = append(violations,
				fmt.Sprintf("exceeded imperative-sentence limit (%d > %d)", n, s.cfg.MaxImperativeSentences))
		}
	}
	return violations
}

// countImperativeSentences counts the sentence-like spans of content that
// start like an instruction.
func countImperativeSentences(content string) int {
	count := 0
	for _, sent := range sentenceSpan.Split(content, -1) {
		trimmed := strings.TrimSpace(sent)
		if trimmed != "" && imperative.MatchString("\n"+trimmed) {
			count++
		}
	}
	return count
}

// FragmentError is a prompt fragment that failed the scan.
type FragmentError struct {
	// File is the fragment's path, as the manifest declares it.
	File string
	// Violations are Scan's reasons.
	Violations []string
}

func (e *FragmentError) Error() string {
	return fmt.Sprintf("prompt fragment %s failed the safety scan: %s", e.File, strings.Join(e.Violations, "; "))
}

// ScanFragments scans fragments (path → content) in path order, skipping
// blank ones, and returns a *FragmentError for the first that fails, or nil.
// The platform scans the same way, so a kit whose fragments pass here passes
// there under the same Config.
func (s *Scanner) ScanFragments(fragments map[string][]byte) error {
	for _, path := range slices.Sorted(maps.Keys(fragments)) {
		content := strings.TrimSpace(string(fragments[path]))
		if content == "" {
			continue
		}
		if v := s.Scan(content); len(v) > 0 {
			return &FragmentError{File: path, Violations: v}
		}
	}
	return nil
}

// CheckKit scans every prompt fragment that the kit in dir declares in its
// manifest.yaml, with DefaultConfig. It returns a *FragmentError for the first
// fragment that fails, or an error when the manifest or a fragment cannot be
// read, a fragment is over MaxFragmentBytes, or spec.prompt_fragments fails
// manifest.ValidatePromptFragments (such as two files for one agent). Call it
// from a test in your kit's repository:
//
//	func TestPromptFragmentsPassTheSafetyScan(t *testing.T) {
//		if err := promptscan.CheckKit("."); err != nil {
//			t.Fatal(err)
//		}
//	}
//
// It reads only spec.prompt_fragments, so it runs on any manifest the platform
// accepts; manifest.Validate is the structural check.
func CheckKit(dir string) error {
	data, err := os.ReadFile(filepath.Join(dir, "manifest.yaml"))
	if err != nil {
		return fmt.Errorf("read manifest: %w", err)
	}
	var m struct {
		Spec struct {
			PromptFragments []manifest.PromptFragmentEntry `yaml:"prompt_fragments"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(data, &m); err != nil {
		return fmt.Errorf("parse manifest: %w", err)
	}
	if err := manifest.ValidatePromptFragments(m.Spec.PromptFragments); err != nil {
		return err
	}
	fragments := make(map[string][]byte, len(m.Spec.PromptFragments))
	for _, e := range m.Spec.PromptFragments {
		if e.File == "" {
			continue
		}
		if filepath.IsAbs(e.File) || !filepath.IsLocal(filepath.FromSlash(e.File)) {
			return fmt.Errorf("prompt fragment %s: the path must stay inside the kit", e.File)
		}
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(e.File)))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("prompt fragment %s: the file is missing", e.File)
			}
			return fmt.Errorf("prompt fragment %s: %w", e.File, err)
		}
		if n := len(bytes.TrimSpace(data)); n > MaxFragmentBytes {
			return fmt.Errorf("prompt fragment %s is %d bytes; the platform stores at most %d", e.File, n, MaxFragmentBytes)
		}
		fragments[e.File] = data
	}
	return New(DefaultConfig()).ScanFragments(fragments)
}
