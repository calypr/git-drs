package drs

import (
	"path/filepath"
	"strings"
	"testing"

	drsapi "github.com/calypr/syfon/apigen/drs"
)

func TestUnsupportedAccessScheme(t *testing.T) {
	for _, tc := range []struct{ rawURL, want string }{
		{"gs://bucket/object", "gs"},
		{" S3://bucket/object?token=secret ", "s3"},
		{"https://storage.example/object", ""},
		{"http://storage.example/object", ""},
		{"file:///tmp/object", ""},
		{"/tmp/object", ""},
		{"", ""},
	} {
		if got := UnsupportedAccessScheme(tc.rawURL); got != tc.want {
			t.Errorf("UnsupportedAccessScheme(%q) = %q, want %q", tc.rawURL, got, tc.want)
		}
	}
}

func TestNormalizeOidPreservesLegacyChecksumSemantics(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "whitespace", input: "  abc123  ", want: "abc123"},
		{name: "lowercase prefix", input: " sha256:abc123 ", want: "abc123"},
		{name: "uppercase prefix unchanged", input: " SHA256:abc123 ", want: "SHA256:abc123"},
		{name: "arbitrary short value", input: "abc123", want: "abc123"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NormalizeOid(tt.input); got != tt.want {
				t.Fatalf("NormalizeOid(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestBuilderDoesNotSynthesizeGen3StoragePrefix(t *testing.T) {
	obj, err := BuildWithOptions("file.txt", "abc123", 10, "drs-1", LocationOptions{
		Bucket:       "bucket",
		Organization: "org",
		Project:      "proj",
	})
	if err != nil {
		t.Fatalf("BuildWithOptions returned error: %v", err)
	}
	if obj.AccessMethods == nil || len(*obj.AccessMethods) != 1 {
		t.Fatalf("expected access method, got %+v", obj.AccessMethods)
	}
	if got := (*obj.AccessMethods)[0].AccessUrl.Url; got != "s3://bucket/abc123" {
		t.Fatalf("unexpected access url: %q", got)
	}

	obj, err = BuildWithOptions("file.txt", "def456", 10, "drs-2", LocationOptions{
		Bucket:        "bucket",
		Organization:  "org",
		Project:       "proj",
		StoragePrefix: "program-root/project-subpath",
	})
	if err != nil {
		t.Fatalf("BuildWithOptions with prefix returned error: %v", err)
	}
	if got := (*obj.AccessMethods)[0].AccessUrl.Url; got != "s3://bucket/program-root/project-subpath/def456" {
		t.Fatalf("unexpected prefixed access url: %q", got)
	}
}

func TestWriteReadObject(t *testing.T) {
	tmp := t.TempDir()
	basePath := filepath.Join(tmp, ".git", "drs", "objects")
	oid := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	obj := &drsapi.DrsObject{
		Id:        "did-1",
		Name:      ptrString("file.txt"),
		Checksums: []drsapi.Checksum{{Type: "sha256", Checksum: oid}},
	}
	if err := WriteObject(basePath, obj, oid); err != nil {
		t.Fatalf("WriteObject error: %v", err)
	}
	read, err := ReadObject(basePath, oid)
	if err != nil {
		t.Fatalf("ReadObject error: %v", err)
	}
	if read.Id != "did-1" {
		t.Fatalf("unexpected object: %+v", read)
	}
}

func TestWriteObjectBasePath(t *testing.T) {
	path, err := objectPath(".git/drs/objects", "short")
	if err == nil {
		t.Fatalf("expected validation error, got %s", path)
	}
}

func TestWriteObjectRejectsNonHexObjectIDs(t *testing.T) {
	for _, oid := range []string{strings.Repeat("g", 64), strings.Repeat("/", 64), strings.Repeat("a", 63) + "/"} {
		if path, err := objectPath(filepath.Join(t.TempDir(), "objects"), oid); err == nil {
			t.Fatalf("objectPath accepted %q as %s", oid, path)
		}
	}
}

func TestObjectPathCanonicalizesUppercaseSHA256(t *testing.T) {
	path, err := objectPath(filepath.Join(t.TempDir(), "objects"), "SHA256:"+strings.Repeat("A", 64))
	if err != nil {
		t.Fatalf("objectPath returned error: %v", err)
	}
	if !strings.HasSuffix(path, filepath.Join("aa", "aa", strings.Repeat("a", 64))) {
		t.Fatalf("objectPath = %q, want canonical lowercase fanout", path)
	}
}

func ptrString(s string) *string { return &s }
