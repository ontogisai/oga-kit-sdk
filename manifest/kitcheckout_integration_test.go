package manifest

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// kitCheckoutEnv names a directory holding a kit checkout (its manifest.yaml at
// the root). The tests in this file run against that kit and are skipped when
// the variable is unset, as on CI.
const kitCheckoutEnv = "KIT_SDK_TEST_KIT_DIR"

// kitCheckoutDir returns the kit checkout to test against, or skips the test.
func kitCheckoutDir(t *testing.T) string {
	t.Helper()
	dir := os.Getenv(kitCheckoutEnv)
	if dir == "" {
		t.Skipf("%s not set: no kit checkout to test against", kitCheckoutEnv)
	}
	return dir
}

// TestParse_KitCheckout_HasPolicies is a cross-repo regression guard. It
// loads the manifest of the kit checkout named by KIT_SDK_TEST_KIT_DIR and
// asserts the SDK's policies schema accepts the kit's policies block
// end-to-end. Skipped when the variable is unset (e.g., on CI).
//
// The SDK still has a few known schema gaps relative to the kit (license,
// keywords, target_verticals, loaders) that show up as KnownFields(true)
// rejections via Parse. We tolerate those exactly as the kit's own
// TestManifest_Parses does — what we MUST guarantee here is that
// `policies` does NOT appear in the list of unknown fields, i.e. the SDK
// recognizes the new block.
//
// When the SDK schema closes the rest of the gaps, this test should
// switch to plain ParseFile + Validate.
func TestParse_KitCheckout_HasPolicies(t *testing.T) {
	path := filepath.Join(kitCheckoutDir(t), "manifest.yaml")
	data, err := os.ReadFile(path) // nosemgrep: gosec.G304-1 -- a test-only path from the developer's environment
	if err != nil {
		t.Fatalf("read the kit manifest at %s: %v", path, err)
	}

	// Step 1 — strict parse: confirm the parser does not list `policies` as
	// an unknown field. Other known gaps are tolerated.
	if _, err := Parse(bytes.NewReader(data)); err != nil {
		msg := err.Error()
		if strings.Contains(msg, "field policies not found") {
			t.Fatalf("strict parse rejects the new policies field: %v", err)
		}
		// Filter the unknown-field set to confirm only the pre-existing
		// gaps remain. Any new unexpected rejection is a regression.
		var typeErr *yaml.TypeError
		if !errors.As(err, &typeErr) {
			t.Logf("non-TypeError parse failure tolerated: %v", err)
		} else {
			knownGaps := map[string]bool{
				"license":             true,
				"keywords":            true,
				"target_verticals":    true,
				"loaders":             true,
				"ingestion_templates": true, // transitional: replaced by source_connectors
			}
			for _, line := range typeErr.Errors {
				if strings.Contains(line, "field policies not found") {
					t.Fatalf("regression: policies still rejected as unknown: %s", line)
				}
				ok := false
				for gap := range knownGaps {
					if strings.Contains(line, "field "+gap+" not found") {
						ok = true
						break
					}
				}
				if !ok {
					t.Errorf("unexpected unknown-field rejection (new SDK gap?): %s", line)
				}
			}
		}
	}

	// Step 2 — non-strict parse to extract the actual policies and assert
	// they validate cleanly under the SDK's per-entry rules.
	var lenient KitManifest
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(false)
	if err := dec.Decode(&lenient); err != nil {
		t.Fatalf("lenient decode: %v", err)
	}
	if got := len(lenient.Spec.Policies); got < 1 {
		t.Fatalf("expected the kit to ship at least one policy, got %d", got)
	}
	if err := validateKitPolicies(lenient.Spec.Policies); err != nil {
		t.Fatalf("validateKitPolicies rejected the kit's policies block: %v", err)
	}
}

// TestValidate_KitCheckout_OntologyPropertyTypes is a cross-repo regression
// guard. It loads the kit checkout named by KIT_SDK_TEST_KIT_DIR and asserts
// every property type declared across its ontology + extension files is
// representable by the platform — i.e. the SDK's SupportedPropertyType set
// covers the kit's full vocabulary (float64, enum, string_array, decimal,
// geo_polygon, ...). Skipped when the variable is unset (e.g., on CI).
func TestValidate_KitCheckout_OntologyPropertyTypes(t *testing.T) {
	kitRoot := kitCheckoutDir(t)
	manifestPath := filepath.Join(kitRoot, "manifest.yaml")
	// A test-only path from the developer's environment. The suppression must
	// sit on the sink line and is rule-scoped on purpose.
	data, err := os.ReadFile(manifestPath) // nosemgrep: gosec.G304-1
	if err != nil {
		t.Fatalf("read the kit manifest at %s: %v", manifestPath, err)
	}

	// Lenient decode to reach spec.ontology_files + spec.extension_files
	// (the strict parser trips on the kit's known unmodeled fields).
	var m KitManifest
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(false)
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("lenient decode: %v", err)
	}

	refs := append([]string{}, m.Spec.OntologyFiles...)
	refs = append(refs, m.Spec.ExtensionFiles...)
	if len(refs) == 0 {
		t.Fatal("expected the kit to declare ontology_files/extension_files")
	}
	for _, ref := range refs {
		ref := ref
		t.Run(ref, func(t *testing.T) {
			if err := ValidateOntologyFilePath(filepath.Join(kitRoot, ref)); err != nil {
				t.Errorf("ontology file %s has an unrepresentable property type "+
					"(SDK supported-set gap vs the platform table?): %v", ref, err)
			}
		})
	}
}
