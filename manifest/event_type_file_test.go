package manifest

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const validEventTypeFile = `
api_version: ontogis.ai/v1
kind: EventTypeDefinition
metadata:
  name: example-event-types
spec:
  event_types:
    - name: "acs:access"
      display_name: { en-US: "Access" }
      subject_types: ["acs:Contact"]
      producer_types: ["brick:Access_Reader"]
      properties:
        - { name: direction, type: enum, values: [entry, exit], required: true }
        - { name: body_temperature, type: float, unit: degC, privacy: { classification: health } }
        - { name: mask_worn, type: boolean }
        - { name: source_ref, type: string }
      privacy: { classification: personal }
    - name: "lgx:scan"
      subject_types: [Parcel]
      retention_days: 90
      properties:
        - { name: step, type: enum, values: [received, sorted] }
        - { name: weight, type: number, unit: kg }
        - { name: scanned_at, type: datetime }
        - { name: note }
`

func TestValidateEventTypeFile_Valid(t *testing.T) {
	if err := ValidateEventTypeFile([]byte(validEventTypeFile)); err != nil {
		t.Fatalf("valid event-type file rejected: %v", err)
	}
	f, err := ParseEventTypeFile([]byte(validEventTypeFile))
	if err != nil {
		t.Fatal(err)
	}
	if got := f.Spec.EventTypes[1].RetentionDays; got == nil || *got != 90 {
		t.Errorf("retention_days = %v, want 90", got)
	}
	if f.Spec.EventTypes[0].RetentionDays != nil {
		t.Error("absent retention_days must stay nil (keep every event)")
	}
}

func TestParseEventTypeFile_UnknownFieldRefused(t *testing.T) {
	data := strings.Replace(validEventTypeFile, "subject_types: [Parcel]", "subject_types: [Parcel]\n      identity: natural", 1)
	if err := ValidateEventTypeFile([]byte(data)); err == nil || !strings.Contains(err.Error(), "identity") {
		t.Fatalf("an unknown field must be refused, got %v", err)
	}
}

func TestValidateEventTypeFile_Refusals(t *testing.T) {
	cases := []struct {
		name, from, to, want string
	}{
		{"wrong kind", "kind: EventTypeDefinition", "kind: OntologyDefinition", "kind must be EventTypeDefinition"},
		{"no api_version", "api_version: ontogis.ai/v1", "api_version: \"\"", "api_version is required"},
		{"no metadata name", "name: example-event-types", "name: \"\"", "metadata.name is required"},
		{"unnamespaced type", `name: "acs:access"`, `name: "access"`, "must be namespaced"},
		{"uppercase prefix", `name: "acs:access"`, `name: "ACS:access"`, "must be namespaced"},
		{"no subject types", `subject_types: ["acs:Contact"]`, `subject_types: []`, "subject_types is required"},
		{"duplicate subject type", `subject_types: ["acs:Contact"]`, `subject_types: ["acs:Contact", "acs:Contact"]`, "twice"},
		{"empty producer type", `producer_types: ["brick:Access_Reader"]`, `producer_types: [""]`, "empty type"},
		{"enum without values", "values: [entry, exit]", "values: []", "an enum needs values"},
		{"duplicate enum value", "values: [entry, exit]", "values: [entry, entry]", "unique"},
		{"values on a string", "{ name: source_ref, type: string }", "{ name: source_ref, type: string, values: [a] }", "only for type enum"},
		{"unit on a boolean", "{ name: mask_worn, type: boolean }", "{ name: mask_worn, type: boolean, unit: x }", "only for integer and float"},
		{"non-scalar type", "{ name: source_ref, type: string }", "{ name: source_ref, type: json }", "not a scalar event property type"},
		{"text is unbounded", "{ name: source_ref, type: string }", "{ name: source_ref, type: text }", "not a scalar event property type"},
		{"duplicate property", "{ name: mask_worn, type: boolean }", "{ name: Direction, type: boolean }", "declared twice"},
		{"bad classification", "{ classification: health }", "{ classification: Health Data }", "lowercase token"},
		{"non-positive retention", "retention_days: 90", "retention_days: 0", "retention_days must be positive"},
		{"bad locale key", `display_name: { en-US: "Access" }`, `display_name: { english: "Access" }`, "display_name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := strings.Replace(validEventTypeFile, tc.from, tc.to, 1)
			if data == validEventTypeFile {
				t.Fatalf("fixture replacement %q did not apply", tc.from)
			}
			err := ValidateEventTypeFile([]byte(data))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

func TestParseEventTypeFile_SecondDocumentRefused(t *testing.T) {
	data := validEventTypeFile + "---\nkind: EventTypeDefinition\n"
	if err := ValidateEventTypeFile([]byte(data)); err == nil || !strings.Contains(err.Error(), "more than one YAML document") {
		t.Fatalf("a second document must be refused, not ignored, got %v", err)
	}
}

// TestEventPropertyTypes_SubsetOfOntologyTypes pins that every event token is
// an ontology property-type token, so the two lists cannot drift apart.
func TestEventPropertyTypes_SubsetOfOntologyTypes(t *testing.T) {
	for _, tok := range EventPropertyTypeTokens() {
		if _, ok := supportedPropertyTypes[tok]; !ok {
			t.Errorf("event property type %q is not an ontology property type", tok)
		}
	}
	for _, tok := range []string{"int32", "float32"} {
		if _, ok := eventPropertyTypes[tok]; !ok {
			t.Errorf("scalar token %q must be accepted", tok)
		}
	}
}

func TestValidateEventTypeFile_DuplicatePropertyAfterNFC(t *testing.T) {
	// "café" precomposed and decomposed fold to one name, as on the platform.
	data := strings.Replace(validEventTypeFile, "{ name: mask_worn, type: boolean }",
		"{ name: \"caf\u00e9\", type: boolean }\n        - { name: \"cafe\u0301\", type: boolean }", 1)
	if err := ValidateEventTypeFile([]byte(data)); err == nil || !strings.Contains(err.Error(), "declared twice") {
		t.Fatalf("names equal after NFC must be refused as duplicates, got %v", err)
	}
}

func TestValidateEventTypeFile_DuplicateTypeInOneFile(t *testing.T) {
	data := strings.Replace(validEventTypeFile, `name: "lgx:scan"`, `name: "acs:Access"`, 1)
	if err := ValidateEventTypeFile([]byte(data)); err == nil || !strings.Contains(err.Error(), "declared twice") {
		t.Fatalf("a type declared twice must be refused, got %v", err)
	}
}

func TestValidateEventTypeFile_PropertyBound(t *testing.T) {
	var b strings.Builder
	b.WriteString("api_version: ontogis.ai/v1\nkind: EventTypeDefinition\nmetadata: {name: many}\nspec:\n  event_types:\n")
	b.WriteString("    - name: \"x:many\"\n      subject_types: [A]\n      properties:\n")
	for i := range MaxEventProperties + 1 {
		fmt.Fprintf(&b, "        - {name: p%d}\n", i)
	}
	if err := ValidateEventTypeFile([]byte(b.String())); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatalf("more than %d properties must be refused, got %v", MaxEventProperties, err)
	}
}

func TestValidateEventTypeFilePaths_DuplicateAcrossFiles(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.yaml")
	b := filepath.Join(dir, "b.yaml")
	if err := os.WriteFile(a, []byte(validEventTypeFile), 0o600); err != nil {
		t.Fatal(err)
	}
	other := strings.Replace(validEventTypeFile, "name: example-event-types", "name: other-event-types", 1)
	if err := os.WriteFile(b, []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateEventTypeFilePaths(a); err != nil {
		t.Fatalf("one file alone is valid: %v", err)
	}
	err := ValidateEventTypeFilePaths(a, b)
	if err == nil || !strings.Contains(err.Error(), `"acs:access" is declared in "example-event-types" and "other-event-types"`) {
		t.Fatalf("a type declared in two files must be refused, got %v", err)
	}
}

func TestParse_ManifestEventTypeFiles(t *testing.T) {
	m, err := Parse(strings.NewReader(`
api_version: ontogis.ai/v1
kind: DomainKitManifest
metadata: {name: example, version: "1.0.0"}
spec:
  platform_version: ">=1.0.0"
  event_type_files: [ontology/event-types.yaml]
`))
	if err != nil {
		t.Fatalf("event_type_files must parse: %v", err)
	}
	if len(m.Spec.EventTypeFiles) != 1 || m.Spec.EventTypeFiles[0] != "ontology/event-types.yaml" {
		t.Errorf("EventTypeFiles = %v", m.Spec.EventTypeFiles)
	}
}
