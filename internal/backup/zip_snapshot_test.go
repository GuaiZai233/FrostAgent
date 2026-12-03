package backup

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/GuaiZai233/FrostAgent/internal/testutil/sqlfault"
)

func TestInstanceZIPReleasesSnapshotBeforeStickerIO(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db, err := storage.Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	id := "synthetic-snapshot"
	if err := db.CreateInstance(ctx, storage.InstanceRecord{ID: id, Name: id, CreatedAt: time.Now()}, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL.Exec(`INSERT INTO sticker_entries(instance_id,id,file_name,weight,status,model_suspected,manual_blocked,created_at,updated_at,position)
		VALUES(?, 'synthetic-sticker', 'sticker.png', 1, 'ok', 0, 0, 1, 1, 0)`, id); err != nil {
		t.Fatal(err)
	}
	// Use a non-directory so both store setup and file access would fail if
	// either still ran before the snapshot commit. No timing assertion needed.
	imageDir := filepath.Join(root, "not-a-directory")
	if err := os.WriteFile(imageDir, nil, 0600); err != nil {
		t.Fatal(err)
	}
	fault := sqlfault.Install(t, db, filepath.Join(root, "frostagent.db"))
	if _, err := BuildInstanceZIP(db, id, imageDir); err == nil || !strings.Contains(err.Error(), "synthetic COMMIT acknowledgement lost") {
		t.Fatalf("sticker I/O ran before the snapshot commit: %v", err)
	}
	if _, err := BuildInstanceZIP(db, id, imageDir); err == nil || !strings.Contains(err.Error(), `read sticker "sticker.png"`) {
		t.Fatalf("retry should reach sticker I/O after releasing the snapshot: %v", err)
	}
	if commits := fault.Commits.Load(); commits != 2 {
		t.Fatalf("snapshot commits = %d, want 2", commits)
	}
}
