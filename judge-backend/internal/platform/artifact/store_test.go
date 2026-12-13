package artifact

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalFSStore_PutDeleteCommitAndHashValidation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := NewLocalFSStore(dir)
	if err != nil {
		t.Fatalf("NewLocalFSStore: %v", err)
	}

	// PutTemp + DeleteTemp cleans up file immediately (ISSUE-012)
	tmpKey, n, hash, err := store.PutTemp(ctx, strings.NewReader("hello"), 1024)
	if err != nil || n != 5 || len(hash) != 64 {
		t.Fatalf("PutTemp = (%q, %d, %q, %v)", tmpKey, n, hash, err)
	}
	if err := store.DeleteTemp(ctx, tmpKey); err != nil {
		t.Fatalf("DeleteTemp: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "tmp", tmpKey)); !os.IsNotExist(err) {
		t.Fatalf("expected temp file removed, got err=%v", err)
	}

	// CommitFromTemp rejects path traversal or non-64-hex hash
	tmpKey2, _, hash2, err := store.PutTemp(ctx, strings.NewReader("world"), 1024)
	if err != nil {
		t.Fatalf("PutTemp 2: %v", err)
	}
	if _, err := store.CommitFromTemp(ctx, tmpKey2, "ab/../../etc/passwd"); err == nil {
		t.Fatal("expected CommitFromTemp to reject path traversal hash")
	}
	if _, err := store.CommitFromTemp(ctx, tmpKey2, "not-a-hex-hash"); err == nil {
		t.Fatal("expected CommitFromTemp to reject non-sha256 hash")
	}
	objKey, err := store.CommitFromTemp(ctx, tmpKey2, hash2)
	if err != nil || objKey == "" {
		t.Fatalf("CommitFromTemp valid hash failed: %q, %v", objKey, err)
	}
}
