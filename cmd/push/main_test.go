package push

import (
	"testing"

	gitinventory "github.com/calypr/git-drs/pkg/gitrepo/inventory"
)

func TestCountUniqueOIDsDeduplicates(t *testing.T) {
	got := countUniqueOIDs(map[string]gitinventory.LfsFileInfo{
		"data/a.dat": {Oid: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"},
		"data/b.dat": {Oid: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		"data/c.dat": {Oid: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
	})
	if got != 2 {
		t.Fatalf("expected two unique oids, got %d", got)
	}
}
