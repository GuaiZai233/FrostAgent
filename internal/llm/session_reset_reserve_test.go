package llm

import "testing"

func TestReservedGroupBatchDoesNotBecomeRollbackSummary(t *testing.T) {
	s := &SessionContext{ConversationID: "group:synthetic-reserve-rollback"}
	s.AppendGroupCompactMessage(GroupCompactMessage{
		Role: "user", Sender: "Alice", Content: "old source", MessageID: "synthetic-old",
	}, 10)
	oldSnapshot, ready := s.SnapshotGroupCompact(1)
	if !ready || !s.CommitGroupCompact(oldSnapshot, "old summary") {
		t.Fatal("failed to commit old compact batch")
	}
	if err := s.ResetSessionWithOptions(nil, ResetOptions{ReserveCompact: true}); err != nil {
		t.Fatal(err)
	}
	if s.GroupRunningSummary() != "" || len(s.SummaryGroups()) != 1 ||
		s.SummaryGroups()[0].Summary != "" || len(s.SummaryGroups()[0].StructuredMsgs) != 1 {
		t.Fatalf("reserve reset did not keep only the source batch: summary=%q groups=%+v", s.GroupRunningSummary(), s.SummaryGroups())
	}

	s.AppendGroupCompactMessage(GroupCompactMessage{
		Role: "user", Sender: "Bob", Content: "new source", MessageID: "synthetic-new",
	}, 10)
	newSnapshot, ready := s.SnapshotGroupCompact(1)
	if !ready || !s.CommitGroupCompact(newSnapshot, "new summary") {
		t.Fatal("failed to commit new compact batch")
	}
	if !s.DropGroupCompactMessage("synthetic-new", "") {
		t.Fatal("dropping polluted new message should succeed")
	}
	if s.GroupRunningSummary() != "" || len(s.SummaryGroups()) != 0 {
		t.Fatalf("rollback revived reserved old batch or summary: summary=%q groups=%+v", s.GroupRunningSummary(), s.SummaryGroups())
	}
}

func TestReserveResetKeepsExistingGroupSnapshotImmutable(t *testing.T) {
	s := &SessionContext{ConversationID: "group:synthetic-reserve-snapshot"}
	s.AppendGroupCompactMessage(GroupCompactMessage{
		Role: "user", Sender: "Alice", Content: "snapshot source", MessageID: "synthetic-snapshot",
	}, 10)
	snapshot, ready := s.SnapshotGroupCompact(1)
	if !ready || !s.CommitGroupCompact(snapshot, "snapshot summary") {
		t.Fatal("failed to commit compact batch")
	}
	before := s.SnapshotGroupContext(10, 10000, "")
	if len(before.SummaryGroups) != 1 || before.SummaryGroups[0].Summary != "snapshot summary" {
		t.Fatalf("unexpected active snapshot: %+v", before.SummaryGroups)
	}
	if err := s.ResetSessionWithOptions(nil, ResetOptions{ReserveCompact: true}); err != nil {
		t.Fatal(err)
	}
	if len(before.SummaryGroups) != 1 || before.SummaryGroups[0].Summary != "snapshot summary" ||
		before.SummaryGroups[0].StructuredMsgs[0].Content != "snapshot source" {
		t.Fatalf("reserve reset mutated an earlier snapshot: %+v", before.SummaryGroups)
	}
	modelView := s.SnapshotGroupContext(10, 10000, "")
	if modelView.RunningSummary != "" || len(modelView.SummaryGroups) != 0 {
		t.Fatalf("model snapshot exposed retained compact data: %+v", modelView)
	}
	inspection := s.SnapshotGroupContextForInspection(10, 10000, "")
	if len(inspection.SummaryGroups) != 1 || inspection.SummaryGroups[0].Summary != "" ||
		inspection.SummaryGroups[0].StructuredMsgs[0].Content != "snapshot source" {
		t.Fatalf("inspection snapshot lost source-only retention: %+v", inspection.SummaryGroups)
	}
	inspection.SummaryGroups[0].StructuredMsgs[0].Content = "mutated"
	again := s.SnapshotGroupContextForInspection(10, 10000, "")
	if again.SummaryGroups[0].StructuredMsgs[0].Content != "snapshot source" {
		t.Fatal("inspection snapshot exposed mutable session slices")
	}
}
