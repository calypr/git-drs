package query

import (
	"strings"
	"testing"

	drsapi "github.com/calypr/syfon/apigen/drs"
	"github.com/stretchr/testify/require"
)

func TestChecksumRejectsNonHexBeforeRemoteSelection(t *testing.T) {
	previous := checksum
	t.Cleanup(func() { checksum = previous })
	checksum = true
	require.ErrorContains(t, Cmd.RunE(Cmd, []string{strings.Repeat("z", 64)}), "64 hexadecimal")
}

func TestPrintDRSObject(t *testing.T) {
	obj := drsapi.DrsObject{Id: "test-id"}
	if err := printDRSObject(obj, false); err != nil {
		t.Fatalf("printDRSObject failed: %v", err)
	}
	if err := printDRSObject(obj, true); err != nil {
		t.Fatalf("printDRSObject pretty failed: %v", err)
	}
}
