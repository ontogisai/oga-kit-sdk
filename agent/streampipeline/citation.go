package streampipeline

import (
	"encoding/json"
	"fmt"

	"github.com/ontogisai/oga-kit-sdk/agent"
)

// MaxCitationsPerStep caps the number of entity citations extracted from a
// single tool result. Lifted from the platform's Knowledge Agent constant.
const MaxCitationsPerStep = 10

// ExtractCitations builds citation sources from a tool-step result + its
// arguments. This is the unified extractor used by both Knowledge Agent and
// kit-supplied domain agents — same JSON shape, same rules.
//
// Citation rules (in order):
//  1. Entity citations parsed from {"results": [{id, entity_id, name,
//     entity_type}, ...]} or singleton {entity_id, name, entity_type}.
//     Capped at MaxCitationsPerStep.
//  2. Document citations parsed from kg_doc_content's {"passages": [...]}
//     and from the documents kg_doc_search matched ({"documents": [...]}
//     with matched_on). Deduplicated per document, capped at
//     MaxCitationsPerStep.
//  3. Spatial citation when args carry "h3_cells" (the tool was scoped to
//     specific H3 cells).
//  4. Temporal citation when args carry "valid_from" or "valid_to" (the
//     tool was scoped to a bi-temporal range).
//  5. Generic fallback citation when nothing specific was extracted —
//     records that the response was grounded in a tool query.
//
// Returns nil if the result is not successful or has empty content.
func ExtractCitations(result *ToolStepResult, toolName string, args map[string]any) []agent.CitationSource {
	if result == nil || !result.Success || result.Content == "" {
		return nil
	}

	var citations []agent.CitationSource

	// 1. Entity citations from result content.
	entityCitations := ExtractEntityCitations(result.Content)
	citations = append(citations, entityCitations...)

	// 2. Document citations from result content (kg_doc_content's passages,
	// kg_doc_search's matched documents); the parser is content-shape-driven
	// rather than tool-name-driven.
	documentCitations := ExtractDocumentCitations(result.Content)
	citations = append(citations, documentCitations...)

	// 3. Spatial citations from args.
	if h3Cells, ok := args["h3_cells"].([]any); ok && len(h3Cells) > 0 {
		cells := make([]string, 0, len(h3Cells))
		for _, c := range h3Cells {
			if s, ok := c.(string); ok {
				cells = append(cells, s)
			}
		}
		if len(cells) > 0 {
			citations = append(citations, agent.CitationSource{
				Type:    "h3_cells",
				ID:      "spatial:" + toolName,
				Label:   "Spatial query via " + toolName,
				H3Cells: cells,
			})
		}
	}

	// 4. Temporal citations from args.
	validFrom, _ := args["valid_from"].(string)
	validTo, _ := args["valid_to"].(string)
	if validFrom != "" || validTo != "" {
		citations = append(citations, agent.CitationSource{
			Type:      "time_range",
			ID:        fmt.Sprintf("temporal:%s:%d", toolName, result.StepIndex),
			Label:     "Temporal query via " + toolName,
			ValidFrom: validFrom,
			ValidTo:   validTo,
		})
	}

	// 5. Generic fallback if nothing else was extracted.
	if len(citations) == 0 {
		citations = append(citations, agent.CitationSource{
			Type:  "entity",
			ID:    fmt.Sprintf("tool:%s:%d", toolName, result.StepIndex),
			Label: "Knowledge graph query via " + toolName,
		})
	}

	return citations
}

// ExtractEntityCitations attempts to parse entity references from a tool's
// JSON result content. Handles the array shapes from both kg_search
// (`results`) and kg_query_entities (`entities`), plus a single-entity shape:
//  1. {"results":  [{"id"|"entity_id": ..., "name": ..., "entity_type": ...}, ...]}
//  2. {"entities": [{"id"|"entity_id": ..., "name": ..., "entity_type": ...}, ...]}
//  3. Single entity: {"entity_id": ..., "name": ..., "entity_type": ...}
//
// The recognized array keys mirror the entity-kind entries in the agent shape
// registry. Returns nil for unparseable content. Caps at MaxCitationsPerStep.
func ExtractEntityCitations(content string) []agent.CitationSource {
	type citItem struct {
		ID         string `json:"id"`
		EntityID   string `json:"entity_id"`
		Name       string `json:"name"`
		EntityType string `json:"entity_type"`
	}

	// Shapes 1 & 2: results / entities arrays.
	var arrayShape struct {
		Results  []citItem `json:"results"`
		Entities []citItem `json:"entities"`
	}
	if err := json.Unmarshal([]byte(content), &arrayShape); err == nil {
		items := arrayShape.Results
		if len(items) == 0 {
			items = arrayShape.Entities
		}
		if len(items) > 0 {
			citations := make([]agent.CitationSource, 0, len(items))
			for _, r := range items {
				id := r.ID
				if id == "" {
					id = r.EntityID
				}
				if id == "" {
					continue
				}
				label := r.Name
				if label == "" && r.EntityType != "" {
					label = r.EntityType + ":" + id
				}
				if label == "" {
					label = id
				}
				citations = append(citations, agent.CitationSource{
					Type:  "entity",
					ID:    id,
					Label: label,
				})
				if len(citations) >= MaxCitationsPerStep {
					break
				}
			}
			if len(citations) > 0 {
				return citations
			}
		}
	}

	// Shape 2: single entity
	var singleShape struct {
		ID         string `json:"id"`
		EntityID   string `json:"entity_id"`
		Name       string `json:"name"`
		EntityType string `json:"entity_type"`
	}
	if err := json.Unmarshal([]byte(content), &singleShape); err == nil {
		id := singleShape.ID
		if id == "" {
			id = singleShape.EntityID
		}
		if id != "" {
			label := singleShape.Name
			if label == "" && singleShape.EntityType != "" {
				label = singleShape.EntityType + ":" + id
			}
			if label == "" {
				label = id
			}
			return []agent.CitationSource{{
				Type:  "entity",
				ID:    id,
				Label: label,
			}}
		}
	}

	return nil
}

// ExtractDocumentCitations attempts to parse document references from a
// tool's JSON result content, in either of the document tools' shapes:
//
//	kg_doc_content: { "passages": [{ "document_id": "...", "document_name": "...", ... }] }
//	kg_doc_search:  { "documents": [{ "id": "...", "title": "...", "matched_on": [...], ... }] }
//
// A kg_doc_search document is cited only when it matched the query (its
// matched_on is set): a listing without a query grounds nothing.
//
// Per-document deduplication: one citation chip per document. An empty name
// or title falls back to the id so the label is never empty. Caps at
// MaxCitationsPerStep, mirroring the entity extractor's safeguard against
// oversized events.
//
// Returns nil for unparseable content or content that matches neither shape.
func ExtractDocumentCitations(content string) []agent.CitationSource {
	var parsed struct {
		Passages []struct {
			DocumentID   string `json:"document_id"`
			DocumentName string `json:"document_name"`
		} `json:"passages"`
		Documents []struct {
			ID        string   `json:"id"`
			Title     string   `json:"title"`
			MatchedOn []string `json:"matched_on"`
		} `json:"documents"`
	}
	if err := json.Unmarshal([]byte(content), &parsed); err != nil {
		return nil
	}
	var citations []agent.CitationSource
	seen := make(map[string]struct{}, len(parsed.Passages)+len(parsed.Documents))
	add := func(id, label string) bool {
		if id == "" {
			return true
		}
		if _, dup := seen[id]; dup {
			return true
		}
		seen[id] = struct{}{}
		if label == "" {
			label = id
		}
		citations = append(citations, agent.CitationSource{Type: "document", ID: id, Label: label})
		return len(citations) < MaxCitationsPerStep
	}
	for _, p := range parsed.Passages {
		if !add(p.DocumentID, p.DocumentName) {
			return citations
		}
	}
	for _, d := range parsed.Documents {
		if len(d.MatchedOn) > 0 && !add(d.ID, d.Title) {
			return citations
		}
	}
	return citations
}
