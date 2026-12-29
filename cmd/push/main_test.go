package push

import (
	"testing"

	"github.com/calypr/git-drs/pkg/gitrepo/lfs"
)

func TestCountUniqueOIDsDeduplicates(t *testing.T) {
	got := countUniqueOIDs(map[string]lfs.LfsFileInfo{
		"data/a.dat": {Oid: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"},
		"data/b.dat": {Oid: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		"data/c.dat": {Oid: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
	})
	if got != 2 {
		t.Fatalf("expected two unique oids, got %d", got)
	}
}
