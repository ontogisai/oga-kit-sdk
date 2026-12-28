package egress

import (
	"encoding/json"
	"strings"
	"testing"
)

// The two classified helpers set the class alongside the code and detail that
// FailedReason sets, on both batch types.
func TestFailedTransientAndPermanent_CarryTheClass(t *testing.T) {
	b := newBatch([]Entity{{ID: "a"}, {ID: "b"}, {ID: "c"}})
	b.FailedTransient("a", "lookup_unavailable", "lookup timed out")
	b.FailedPermanent("b", "duplicate_identifier", "identifier already used")
	b.FailedReason("c", "target_unroutable", "no target")
	results, defects := b.Results()
	if len(defects) != 0 {
		t.Fatalf("defects = %v", defects)
	}
	want := map[string]RetryClass{"a": RetryTransient, "b": RetryPermanent, "c": ""}
	for _, r := range results {
		if r.RetryClass != want[r.ID] {
			t.Errorf("%s: retry_class = %q, want %q", r.ID, r.RetryClass, want[r.ID])
		}
		if r.Outcome != OutcomeFailed || r.ReasonCode == "" || r.ReasonDetail == "" || r.Error != r.ReasonDetail {
			t.Errorf("%s: %+v, want a failure with code, detail and the legacy error", r.ID, r)
		}
	}

	rb := newRelationshipBatch([]Relationship{{ID: "r1"}, {ID: "r2"}})
	rb.FailedTransient("r1", "lookup_unavailable", "lookup timed out")
	rb.FailedPermanent("r2", "invalid_parent", "parent refused")
	rr, rdefects := rb.Results()
	if len(rdefects) != 0 || rr[0].RetryClass != RetryTransient || rr[1].RetryClass != RetryPermanent {
		t.Errorf("relationship batch: %+v %v", rr, rdefects)
	}
}

// A class with no detail still gets the placeholder prose, as FailedReason does.
func TestFailedPermanent_EmptyDetailGetsPlaceholderProse(t *testing.T) {
	b := newBatch([]Entity{{ID: "a"}})
	b.FailedPermanent("a", "", "")
	r := mustOne(t, b)
	if r.RetryClass != RetryPermanent || r.ReasonCode != ReasonCodeNoReason || r.ReasonDetail == "" {
		t.Errorf("%+v", r)
	}
}

// Record keeps a valid class on a failure and drops, with a defect, a class on
// any other outcome or outside the vocabulary. The verdict itself is kept.
func TestRecord_ValidatesTheRetryClass(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   SyncResult
		want RetryClass
		bad  bool
	}{
		{"failed permanent", SyncResult{ID: "a", Outcome: OutcomeFailed, Error: "x", RetryClass: RetryPermanent}, RetryPermanent, false},
		{"failed transient", SyncResult{ID: "a", Outcome: OutcomeFailed, Error: "x", RetryClass: RetryTransient}, RetryTransient, false},
		{"unknown value", SyncResult{ID: "a", Outcome: OutcomeFailed, Error: "x", RetryClass: "sometimes"}, "", true},
		{"on a skip", SyncResult{ID: "a", Outcome: OutcomeSkipped, RetryClass: RetryPermanent}, "", true},
		{"on a create", SyncResult{ID: "a", Outcome: OutcomeCreated, ExternalRecordID: "E1", RetryClass: RetryTransient}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBatch([]Entity{{ID: "a"}})
			b.Record(tc.in)
			results, defects := b.Results()
			if results[0].RetryClass != tc.want || results[0].Outcome != tc.in.Outcome {
				t.Errorf("result = %+v, want outcome %s with class %q", results[0], tc.in.Outcome, tc.want)
			}
			if tc.bad != (len(defects) == 1 && strings.Contains(defects[0], "retry class")) {
				t.Errorf("defects = %v, want a retry-class defect: %v", defects, tc.bad)
			}

			rb := newRelationshipBatch([]Relationship{{ID: "a"}})
			rb.Record(tc.in)
			rr, rdefects := rb.Results()
			if rr[0].RetryClass != tc.want || tc.bad != (len(rdefects) == 1) {
				t.Errorf("relationship batch: %+v %v", rr[0], rdefects)
			}
		})
	}
}

// A verdict for an id outside the batch is dropped with one defect, about the id:
// its class is not judged, since the verdict goes nowhere.
func TestRecord_UnrequestedIDReportsOneDefect(t *testing.T) {
	b := newBatch([]Entity{{ID: "a"}})
	b.Record(SyncResult{ID: "x", Outcome: OutcomeSkipped, RetryClass: RetryPermanent})
	b.Failed("a", "refused")
	_, defects := b.Results()
	if len(defects) != 1 || !strings.Contains(defects[0], "not in the batch") {
		t.Errorf("defects = %v, want only the unrequested-id defect", defects)
	}
	rb := newRelationshipBatch([]Relationship{{ID: "a"}})
	rb.Record(SyncResult{ID: "x", Outcome: OutcomeSkipped, RetryClass: RetryPermanent})
	rb.Failed("a", "refused")
	if _, rdefects := rb.Results(); len(rdefects) != 1 {
		t.Errorf("relationship defects = %v, want one", rdefects)
	}
}

// Replaying Results through Record keeps the class, as it keeps the code.
func TestRecord_ReplayKeepsTheRetryClass(t *testing.T) {
	b := newBatch([]Entity{{ID: "a"}})
	b.FailedPermanent("a", "duplicate_identifier", "identifier already used")
	first, _ := b.Results()
	replay := newBatch([]Entity{{ID: "a"}})
	replay.Record(first[0])
	again, defects := replay.Results()
	if len(defects) != 0 || again[0] != first[0] {
		t.Errorf("replay = %+v (defects %v), want %+v", again[0], defects, first[0])
	}
}

// An unclassified failure omits the key, so a component that never classifies
// sends exactly what it sent before.
func TestRetryClass_OmittedWhenEmpty(t *testing.T) {
	raw, err := json.Marshal(SyncResult{ID: "a", Outcome: OutcomeFailed, Error: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "retry_class") {
		t.Errorf("wire = %s, want no retry_class key", raw)
	}
}

func mustOne(t *testing.T, b *Batch) SyncResult {
	t.Helper()
	results, defects := b.Results()
	if len(results) != 1 || len(defects) != 0 {
		t.Fatalf("results = %+v, defects = %v", results, defects)
	}
	return results[0]
}
