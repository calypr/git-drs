package drsobject

import "testing"

func TestUnsupportedAccessScheme(t *testing.T) {
	for _, tc := range []struct{ methodType, rawURL, want string }{
		{"gs", "", "gs"},
		{" S3 ", "", "s3"},
		{"https", "gs://bucket/object", "gs"},
		{"", " S3://bucket/object?token=secret ", "s3"},
		{"gs", "https://storage.example/object", ""},
		{"s3", "http://storage.example/object", ""},
		{"gs", "file:///tmp/object", ""},
		{"s3", "/tmp/object", ""},
		{"https", "", ""},
		{"", "", ""},
	} {
		if got := UnsupportedAccessScheme(tc.methodType, tc.rawURL); got != tc.want {
			t.Errorf("UnsupportedAccessScheme(%q, %q) = %q, want %q", tc.methodType, tc.rawURL, got, tc.want)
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
