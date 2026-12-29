package addref

import (
	"os"
	"path/filepath"
	"testing"

	drsapi "github.com/calypr/syfon/apigen/drs"
)

func TestWriteDRSPointerPreservesExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reference")
	const original = "existing user data\n"
	if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	obj := &drsapi.DrsObject{Size: 42}
	if err := writeDRSPointer(obj, path, "drs://example.org/object-1"); err == nil {
		t.Fatal("existing destination was overwritten")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != original {
		t.Fatalf("existing file changed: %q", got)
	}
	if err := writeDRSPointer(obj, filepath.Join(filepath.Dir(path), "new-reference"), "drs://example.org/object-1"); err != nil {
		t.Fatalf("new destination rejected: %v", err)
	}
}
