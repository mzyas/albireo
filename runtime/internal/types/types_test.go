package types

import (
	"encoding/json"
	"testing"
)

func strPtr(s string) *string { return &s }

func TestReconstructBranchHistory(t *testing.T) {
	u1 := Message{ID: "n1", Role: "user", Content: []ContentPart{{Type: "text", Text: "one"}}}
	a1 := Message{ID: "n2", Role: "assistant", Content: []ContentPart{{Type: "text", Text: "two"}}}
	c1 := Message{ID: "c1", Role: "user", Kind: "compaction", Content: []ContentPart{{Type: "text", Text: "sum"}}}
	u2 := Message{ID: "n3", Role: "user", Content: []ContentPart{{Type: "text", Text: "three"}}}
	a2 := Message{ID: "n4", Role: "assistant", Content: []ContentPart{{Type: "text", Text: "four"}}}

	nodes := map[string]*HistoryNode{
		"n1": {ID: "n1", ParentID: nil, At: 1, Message: u1},
		"n2": {ID: "n2", ParentID: strPtr("n1"), At: 2, Message: a1},
		"c1": {ID: "c1", ParentID: strPtr("n2"), At: 3, Message: c1, ResetBranch: true},
		"n3": {ID: "n3", ParentID: strPtr("c1"), At: 4, Message: u2},
		"n4": {ID: "n4", ParentID: strPtr("n3"), At: 5, Message: a2},
	}

	// Nil head
	gotNodes, gotMsgs := ReconstructBranchHistory(nodes, nil)
	if len(gotNodes) != 0 || len(gotMsgs) != 0 {
		t.Fatalf("expected empty branch for nil head, got %d", len(gotNodes))
	}

	// Stops at ResetBranch compaction node
	gotNodes, gotMsgs = ReconstructBranchHistory(nodes, strPtr("n4"))
	if len(gotNodes) != 3 {
		t.Fatalf("expected 3 nodes after compaction, got %d", len(gotNodes))
	}
	wantIDs := []string{"c1", "n3", "n4"}
	for i, w := range wantIDs {
		if gotNodes[i].ID != w || gotMsgs[i].ID != w {
			t.Fatalf("index %d: got (%s, %s), want %s", i, gotNodes[i].ID, gotMsgs[i].ID, w)
		}
	}

	// Branching to older node n2 works normally
	gotNodes, _ = ReconstructBranchHistory(nodes, strPtr("n2"))
	if len(gotNodes) != 2 || gotNodes[0].ID != "n1" || gotNodes[1].ID != "n2" {
		t.Fatalf("unexpected branch to n2: %+v", gotNodes)
	}

	// Missing parent stops cleanly
	nodes["orphan"] = &HistoryNode{ID: "orphan", ParentID: strPtr("missing"), At: 6, Message: u1}
	gotNodes, _ = ReconstructBranchHistory(nodes, strPtr("orphan"))
	if len(gotNodes) != 1 || gotNodes[0].ID != "orphan" {
		t.Fatalf("expected single orphan node, got %+v", gotNodes)
	}

	// Cycle protection
	nodes["cycA"] = &HistoryNode{ID: "cycA", ParentID: strPtr("cycB"), At: 7, Message: u1}
	nodes["cycB"] = &HistoryNode{ID: "cycB", ParentID: strPtr("cycA"), At: 8, Message: a1}
	gotNodes, _ = ReconstructBranchHistory(nodes, strPtr("cycB"))
	if len(gotNodes) != 2 {
		t.Fatalf("expected cycle guard to break at 2 nodes, got %d", len(gotNodes))
	}
}

func TestProviderHeadersNullRoundTrip(t *testing.T) {
	val := "golden"
	in := ProviderHeaders{
		"x-custom":       &val,
		"anthropic-beta": nil,
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	var out ProviderHeaders
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if out["x-custom"] == nil || *out["x-custom"] != "golden" {
		t.Fatalf("expected x-custom='golden', got %v", out["x-custom"])
	}
	v, exists := out["anthropic-beta"]
	if !exists || v != nil {
		t.Fatalf("expected explicit nil entry for anthropic-beta, exists=%v v=%v", exists, v)
	}

	cloned := CloneHeaders(out)
	*out["x-custom"] = "mutated"
	if *cloned["x-custom"] != "golden" {
		t.Fatalf("CloneHeaders did not deep copy values")
	}
}

func TestContentPartEmptyTextAndNativeRoundTrip(t *testing.T) {
	msg := Message{
		Role: "assistant",
		Content: []ContentPart{
			{Type: "text", Text: ""},
			{Type: "tool_call", ID: "c1", Name: "bash", Input: json.RawMessage(`{"cmd":"echo & ls"}`)},
		},
		Native: &NativePayload{
			Provider: "anthropic",
			Model:    "claude-opus-5-5",
			API:      "anthropic-messages",
			Payload:  json.RawMessage(`{"blocks":[{"type":"thinking","signature":"sig=="}]}`),
		},
	}
	b, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	var round Message
	if err := json.Unmarshal(b, &round); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if len(round.Content) != 2 || round.Content[0].Type != "text" || round.Content[0].Text != "" {
		t.Fatalf("unexpected content round-trip: %+v", round.Content)
	}
	if round.Native == nil || string(round.Native.Payload) != `{"blocks":[{"type":"thinking","signature":"sig=="}]}` {
		t.Fatalf("unexpected native round-trip: %+v", round.Native)
	}
}
