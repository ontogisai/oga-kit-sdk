package manifest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/text/unicode/norm"
	"gopkg.in/yaml.v3"
)

// EventTypeFileKind is the kind of an event-type file.
const EventTypeFileKind = "EventTypeDefinition"

// MaxEventProperties bounds the properties one event type declares, as the
// platform bounds the properties one event carries.
const MaxEventProperties = 32

// EventTypeFile is a kit's event-type file, listed in the manifest's
// spec.event_type_files. An entity event is one occurrence at one time about
// one entity (its subject), optionally observed or emitted by another entity
// (its producer), with a flat set of typed properties.
//
//	api_version: ontogis.ai/v1
//	kind: EventTypeDefinition
//	metadata:
//	  name: example-event-types
//	spec:
//	  event_types:
//	    - name: "acs:access"
//	      display_name: { en-US: "Access" }
//	      subject_types: ["acs:Contact"]
//	      producer_types: ["brick:Access_Reader"]
//	      properties:
//	        - { name: direction, type: enum, values: [entry, exit], required: true }
//	        - { name: body_temperature, type: float, unit: degC, privacy: { classification: health } }
//	      privacy: { classification: personal }
//
// The file is decoded strictly: an unknown field is an error, so a misspelt
// key fails in the kit's CI rather than being ignored.
type EventTypeFile struct {
	APIVersion string                `yaml:"api_version"`
	Kind       string                `yaml:"kind"`
	Metadata   EventTypeFileMetadata `yaml:"metadata"`
	Spec       EventTypeFileSpec     `yaml:"spec"`
}

// EventTypeFileMetadata names the file.
type EventTypeFileMetadata struct {
	Name        string            `yaml:"name"`
	DisplayName map[string]string `yaml:"display_name,omitempty"`
	Description map[string]string `yaml:"description,omitempty"`
}

// EventTypeFileSpec is the file's spec block.
type EventTypeFileSpec struct {
	EventTypes []EventTypeSpec `yaml:"event_types"`
}

// EventTypeSpec declares one event type.
type EventTypeSpec struct {
	// Name is namespaced like an ontology class, "prefix:local" ("acs:access").
	Name        string            `yaml:"name"`
	DisplayName map[string]string `yaml:"display_name,omitempty"`
	Description map[string]string `yaml:"description,omitempty"`
	// SubjectTypes are the entity types an event's subject may have. A type
	// matches its subtypes.
	SubjectTypes []string `yaml:"subject_types"`
	// ProducerTypes are the entity types an event's producer may have, with
	// their subtypes. When set, every event of the type names a producer.
	ProducerTypes []string `yaml:"producer_types,omitempty"`
	// Properties are declared as an entity type's properties are, with one
	// addition, Unit, and scalar types only (EventPropertyTypeTokens).
	Properties []EventPropertySpec `yaml:"properties,omitempty"`
	// Privacy classifies the event itself.
	Privacy *EventPrivacy `yaml:"privacy,omitempty"`
	// RetentionDays is the kit's default retention. Absent keeps every event;
	// a tenant admin may set or clear the retention of the type.
	RetentionDays *int `yaml:"retention_days,omitempty"`
}

// EventPropertySpec declares one property of an event type.
type EventPropertySpec struct {
	Name        string            `yaml:"name"`
	Type        string            `yaml:"type,omitempty"`
	Required    bool              `yaml:"required,omitempty"`
	Description map[string]string `yaml:"description,omitempty"`
	// Values lists an enum's values; only for type enum.
	Values []string `yaml:"values,omitempty"`
	// Unit is a number's unit; only for integer and float types.
	Unit    string        `yaml:"unit,omitempty"`
	Privacy *EventPrivacy `yaml:"privacy,omitempty"`
}

// EventPrivacy classifies an event type or one of its properties.
type EventPrivacy struct {
	Classification string `yaml:"classification"`
}

// eventPropertyTypes are the scalar property-type tokens an event property may
// declare: the ontology's tokens (supportedPropertyTypes) of the string,
// boolean, integer, float, datetime and enum families. The value is the
// family. "text" is refused although the ontology reads it as a string: an
// event's string holds at most 256 bytes, which a declared text would not.
var eventPropertyTypes = map[string]string{
	"string": "string",
	"bool":   "boolean", "boolean": "boolean",
	"int": "integer", "integer": "integer", "int64": "integer", "long": "integer", "int32": "integer",
	"float": "float", "float64": "float", "double": "float", "number": "float", "float32": "float",
	"datetime": "datetime", "timestamp": "datetime",
	"enum": "enum",
}

// EventPropertyTypeTokens returns the sorted property-type tokens an event
// property may declare, for documentation and error messages.
func EventPropertyTypeTokens() []string {
	out := make([]string, 0, len(eventPropertyTypes))
	for k := range eventPropertyTypes {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// foldName folds a name as the platform folds keys: trimmed, NFC-normalised
// and lowercased, so two names the platform treats as one are refused here.
func foldName(s string) string {
	return strings.ToLower(strings.TrimSpace(norm.NFC.String(s)))
}

var (
	eventTypeNameRE  = regexp.MustCompile(`^[a-z][a-z0-9_]*:[A-Za-z][A-Za-z0-9_]*$`)
	classificationRE = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
)

// ParseEventTypeFile decodes an event-type file strictly: an unknown field is
// an error, and so is a second YAML document, which would otherwise be ignored.
func ParseEventTypeFile(data []byte) (*EventTypeFile, error) {
	var f EventTypeFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("parse event-type file: %w", err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("parse event-type file: holds more than one YAML document; use one file per document")
	}
	return &f, nil
}

// ValidateEventTypeFile parses and validates one event-type file.
func ValidateEventTypeFile(data []byte) error {
	f, err := ParseEventTypeFile(data)
	if err != nil {
		return err
	}
	return ValidateEventTypeFiles(f)
}

// ValidateEventTypeFilePaths reads and validates a kit's event-type files
// together, so a name declared in two of them is refused as the platform
// refuses it at install. Useful in kit CI over the manifest's
// spec.event_type_files.
func ValidateEventTypeFilePaths(paths ...string) error {
	files := make([]*EventTypeFile, 0, len(paths))
	for _, p := range paths {
		data, err := os.ReadFile(p) //nolint:gosec // p is a kit-author-controlled build input
		if err != nil {
			return fmt.Errorf("read event-type file %s: %w", p, err)
		}
		f, err := ParseEventTypeFile(data)
		if err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		files = append(files, f)
	}
	return ValidateEventTypeFiles(files...)
}

// ValidateEventTypeFiles validates event-type files that belong to one kit:
// each file, and that no event type name is declared twice across them.
func ValidateEventTypeFiles(files ...*EventTypeFile) error {
	seen := map[string]string{}
	for _, f := range files {
		if f == nil {
			return errors.New("event-type file is nil")
		}
		if err := f.Validate(); err != nil {
			return err
		}
		for i := range f.Spec.EventTypes {
			key := foldName(f.Spec.EventTypes[i].Name)
			if prev, dup := seen[key]; dup {
				return fmt.Errorf("event type %q is declared in %q and %q", f.Spec.EventTypes[i].Name, prev, f.Metadata.Name)
			}
			seen[key] = f.Metadata.Name
		}
	}
	return nil
}

// Validate checks one event-type file for structural correctness.
func (f *EventTypeFile) Validate() error {
	if strings.TrimSpace(f.APIVersion) == "" {
		return errors.New("event-type file: api_version is required")
	}
	if f.Kind != EventTypeFileKind {
		return fmt.Errorf("event-type file: kind must be %s, got %q", EventTypeFileKind, f.Kind)
	}
	if strings.TrimSpace(f.Metadata.Name) == "" {
		return errors.New("event-type file: metadata.name is required")
	}
	if err := validateLocaleKeys("metadata.display_name", f.Metadata.DisplayName); err != nil {
		return err
	}
	if err := validateLocaleKeys("metadata.description", f.Metadata.Description); err != nil {
		return err
	}
	if len(f.Spec.EventTypes) == 0 {
		return fmt.Errorf("event-type file %q: spec.event_types is empty", f.Metadata.Name)
	}
	names := map[string]bool{}
	for i := range f.Spec.EventTypes {
		et := &f.Spec.EventTypes[i]
		if err := et.validate(); err != nil {
			return err
		}
		key := foldName(et.Name)
		if names[key] {
			return fmt.Errorf("event type %q is declared twice in %q", et.Name, f.Metadata.Name)
		}
		names[key] = true
	}
	return nil
}

func (et *EventTypeSpec) validate() error {
	if !eventTypeNameRE.MatchString(et.Name) {
		return fmt.Errorf("event type name %q must be namespaced as prefix:name (lowercase prefix, letters, digits and underscores)", et.Name)
	}
	if err := validateLocaleKeys("event type "+et.Name+" display_name", et.DisplayName); err != nil {
		return err
	}
	if err := validateLocaleKeys("event type "+et.Name+" description", et.Description); err != nil {
		return err
	}
	if len(et.SubjectTypes) == 0 {
		return fmt.Errorf("event type %s: subject_types is required", et.Name)
	}
	if err := validateTypeList(et.Name, "subject_types", et.SubjectTypes); err != nil {
		return err
	}
	if err := validateTypeList(et.Name, "producer_types", et.ProducerTypes); err != nil {
		return err
	}
	if len(et.Properties) > MaxEventProperties {
		return fmt.Errorf("event type %s: %d properties, at most %d", et.Name, len(et.Properties), MaxEventProperties)
	}
	props := map[string]bool{}
	for i := range et.Properties {
		p := &et.Properties[i]
		if err := p.validate(et.Name); err != nil {
			return err
		}
		key := foldName(p.Name)
		if props[key] {
			return fmt.Errorf("event type %s: property %q is declared twice", et.Name, p.Name)
		}
		props[key] = true
	}
	if err := validatePrivacy(et.Name, et.Privacy); err != nil {
		return err
	}
	if et.RetentionDays != nil && *et.RetentionDays <= 0 {
		return fmt.Errorf("event type %s: retention_days must be positive, or absent to keep every event", et.Name)
	}
	return nil
}

func (p *EventPropertySpec) validate(eventType string) error {
	owner := eventType + "." + p.Name
	if strings.TrimSpace(p.Name) == "" {
		return fmt.Errorf("event type %s: a property has no name", eventType)
	}
	token := strings.ToLower(strings.TrimSpace(p.Type))
	if token == "" {
		token = "string"
	}
	family, ok := eventPropertyTypes[token]
	if !ok {
		return fmt.Errorf("event property %s: type %q is not a scalar event property type (supported: %s)",
			owner, p.Type, strings.Join(EventPropertyTypeTokens(), ", "))
	}
	if family == "enum" {
		if len(p.Values) == 0 {
			return fmt.Errorf("event property %s: an enum needs values", owner)
		}
		seen := map[string]bool{}
		for _, v := range p.Values {
			if strings.TrimSpace(v) == "" || seen[v] {
				return fmt.Errorf("event property %s: enum values must be non-empty and unique", owner)
			}
			seen[v] = true
		}
	} else if len(p.Values) > 0 {
		return fmt.Errorf("event property %s: values are only for type enum", owner)
	}
	if p.Unit != "" && family != "integer" && family != "float" {
		return fmt.Errorf("event property %s: a unit is only for integer and float types", owner)
	}
	if err := validateLocaleKeys("event property "+owner+" description", p.Description); err != nil {
		return err
	}
	return validatePrivacy(owner, p.Privacy)
}

func validateTypeList(eventType, field string, types []string) error {
	seen := map[string]bool{}
	for _, t := range types {
		if strings.TrimSpace(t) == "" {
			return fmt.Errorf("event type %s: %s holds an empty type", eventType, field)
		}
		if seen[t] {
			return fmt.Errorf("event type %s: %s lists %q twice", eventType, field, t)
		}
		seen[t] = true
	}
	return nil
}

func validatePrivacy(owner string, p *EventPrivacy) error {
	if p == nil {
		return nil
	}
	if !classificationRE.MatchString(p.Classification) {
		return fmt.Errorf("%s: privacy.classification %q must be a lowercase token", owner, p.Classification)
	}
	return nil
}
