package lfs

import (
	"fmt"
	"strings"
	"testing"
)

func TestParseCanonicalPointerIsStrict(t *testing.T) {
	valid := fmt.Sprintf("%s\noid sha256:%064x\nsize 17\n", standardLFSPointerVersion, 42)
	oid, size, ok, err := ParseCanonicalPointer([]byte(valid))
	if err != nil || !ok {
		t.Fatalf("parse valid pointer: ok=%t err=%v", ok, err)
	}
	if oid != fmt.Sprintf("%064x", 42) || size != 17 {
		t.Fatalf("unexpected pointer: oid=%q size=%d", oid, size)
	}
	for _, invalid := range []string{
		strings.Replace(valid, "size 17", "size -1", 1),
		strings.Replace(valid, "size 17", "size 017", 1),
		strings.Replace(valid, "size 17", "size 17\next-0-foo bar", 1),
		strings.Replace(valid, "\n", "\r\n", 1),
		strings.Replace(valid, standardLFSPointerVersion, "version https://example.org/spec/v1", 1),
		strings.Replace(valid, fmt.Sprintf("%064x", 42), strings.Repeat("g", 64), 1),
		strings.Replace(valid, fmt.Sprintf("%064x", 42), "not-a-hash", 1),
	} {
		if _, _, _, err := ParseCanonicalPointer([]byte(invalid)); err == nil {
			t.Fatalf("expected malformed pointer to be rejected: %q", invalid)
		}
	}
	if _, _, ok, err := ParseCanonicalPointer([]byte(`{"resourceType":"Patient"}`)); err != nil || ok {
		t.Fatalf("ordinary NDJSON should not be treated as a pointer: ok=%t err=%v", ok, err)
	}
}
