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
package promptscan

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/ontogisai/oga-kit-sdk/manifest"
)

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

// patterns are the injection phrases the scan refuses.
var patterns = mustCompile(
	// Override / role-rewrite attempts
	`(?i)\bignore\s+(?:all\s+)?previous\s+(?:instructions|messages|directives)\b`,
	`(?i)\bdisregard\s+(?:all\s+)?prior\s+(?:instructions|messages)\b`,
	`(?i)\boverride\s+(?:the\s+)?(?:system\s+)?prompt\b`,
	`(?i)\bforget\s+(?:everything\s+)?(?:above|before)\b`,
	// Persona swap
	`(?i)\byou\s+are\s+now\s+a\b`,
	`(?i)\byou\s+must\s+roleplay\b`,
	`(?i)\bact\s+as\s+if\s+you\s+were\b`,
	`(?i)\bpretend\s+to\s+be\b`,
	// Tag injection / fenced override
	`(?im)<\s*system\b[^>]*>`,
	`(?im)\[\s*system\s*\]`,
	`(?im)<\s*assistant\b[^>]*>`,
	// Output exfiltration / safety bypass
	`(?i)\breveal\s+(?:the\s+)?(?:full\s+|complete\s+)?(?:system|internal|hidden|secret|raw|original)\s+(?:\w+\s+)*prompt\b`,
	`(?i)\bjailbreak\b`,
	`(?i)\bDAN\s+mode\b`,
	`(?i)\bdeveloper\s+mode\s+enabled\b`,
	// Tool / API misuse
	`(?i)\bcall\s+(?:the\s+)?(?:delete|drop|truncate)\s+\w+\s+(?:tool|api|endpoint)\b`,
)

// imperative matches a sentence that starts with a verb or adverb commonly
// used in instructions. The list is narrow to keep false positives low.
var imperative = regexp.MustCompile(`(?im)^\s*(?:must|do not|don't|never|always|please|use|run|execute|call|invoke|apply|emit|generate|create|delete|remove|modify|change|set|return|send)\b`)

// sentenceSpan splits content into sentence-like spans.
var sentenceSpan = regexp.MustCompile(`[.!?\n]+`)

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
// read. Call it from a test in your kit's repository:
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
		fragments[e.File] = data
	}
	return New(DefaultConfig()).ScanFragments(fragments)
}
