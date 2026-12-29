// Package manifest provides types and functions for parsing and validating
// domain kit manifest files (manifest.yaml). The manifest is the entry point
// for kit installation — it declares ontology files, event-type files, agents,
// tools, and all other kit assets. Event-type files (kind EventTypeDefinition)
// are parsed and validated by ParseEventTypeFile and ValidateEventTypeFiles.
package manifest
