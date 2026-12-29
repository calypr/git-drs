package reconcile

import (
	"testing"
)

func TestCopyRecordMatchesIncludedSHA256(t *testing.T) {
	rec := copyRecord{Hashes: &copyHashInfo{"sha256": "ABC123"}}
	if !copyRecordMatchesIncludedSHA256(rec, map[string]struct{}{"abc123": {}}) {
		t.Fatal("expected record checksum to match local allowlist")
	}
	if copyRecordMatchesIncludedSHA256(rec, map[string]struct{}{"different": {}}) {
		t.Fatal("did not expect different checksum to match")
	}
}
