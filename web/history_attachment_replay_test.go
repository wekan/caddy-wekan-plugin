package web

import "testing"

func TestAttachmentReplayDeletionLegacyRestore(t *testing.T) {
	row := map[string]any{
		"changeType": "restored", "restoredFromId": "removed-attachment",
		"newContent": map[string]any{"deleted": false},
	}
	if deleted, ok := attachmentReplayDeletion(row, "undo", nil); !ok || !deleted {
		t.Fatalf("legacy restore undo: deleted=%v ok=%v", deleted, ok)
	}
	if deleted, ok := attachmentReplayDeletion(row, "redo", row["newContent"].(map[string]any)); !ok || deleted {
		t.Fatalf("legacy restore redo: deleted=%v ok=%v", deleted, ok)
	}
	delete(row, "restoredFromId")
	if _, ok := attachmentReplayDeletion(row, "undo", nil); ok {
		t.Fatal("a row without a restore source must not infer the old state")
	}
}
