package drs

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	bucketapi "github.com/calypr/syfon/apigen/bucketapi"
)

func TestResolveBucketScope_UsesMapping(t *testing.T) {
	tmpDir := t.TempDir()
	orig, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	defer os.Chdir(orig)
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	if err := exec.Command("git", "init").Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}

	if err := SetBucketMapping("calypr", "", "mapped-bucket", "program-root"); err != nil {
		t.Fatalf("SetBucketMapping org: %v", err)
	}
	if err := SetBucketMapping("calypr", "proj1", "mapped-bucket", "proj1-root"); err != nil {
		t.Fatalf("SetBucketMapping project: %v", err)
	}

	got, err := ResolveBucketScope("calypr", "proj1", "", "")
	if err != nil {
		t.Fatalf("ResolveBucketScope error: %v", err)
	}
	if got.Bucket != "mapped-bucket" {
		t.Fatalf("bucket mismatch: %q", got.Bucket)
	}
	if got.Prefix != "program-root/proj1-root" {
		t.Fatalf("prefix mismatch: %q", got.Prefix)
	}
}

func TestResolveBucketScope_FallbackConfiguredBucket(t *testing.T) {
	tmpDir := t.TempDir()
	orig, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	defer os.Chdir(orig)
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	if err := exec.Command("git", "init").Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}

	got, err := ResolveBucketScope("calypr", "proj1", "configured-bucket", "fallback/prefix")
	if err != nil {
		t.Fatalf("ResolveBucketScope error: %v", err)
	}
	if got.Bucket != "configured-bucket" {
		t.Fatalf("bucket mismatch: %q", got.Bucket)
	}
	if got.Prefix != "fallback/prefix" {
		t.Fatalf("prefix mismatch: %q", got.Prefix)
	}
}

func TestResolveBucketScope_MappingOverridesConfiguredBucket(t *testing.T) {
	tmpDir := t.TempDir()
	orig, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	defer os.Chdir(orig)
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	if err := exec.Command("git", "init").Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}

	if err := SetBucketMapping("calypr", "", "mapped-bucket", ""); err != nil {
		t.Fatalf("SetBucketMapping: %v", err)
	}

	got, err := ResolveBucketScope("calypr", "proj1", "different-bucket", "")
	if err != nil {
		t.Fatalf("ResolveBucketScope error: %v", err)
	}
	if got.Bucket != "mapped-bucket" {
		t.Fatalf("expected mapped bucket, got %q", got.Bucket)
	}
}

func TestResolveBucketScope_ProgramPathWithNoProjectSubpath(t *testing.T) {
	tmpDir := t.TempDir()
	orig, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	defer os.Chdir(orig)
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	if err := exec.Command("git", "init").Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}

	if err := SetBucketMapping("calypr", "", "program-bucket", "program-root"); err != nil {
		t.Fatalf("SetBucketMapping: %v", err)
	}

	got, err := ResolveBucketScope("calypr", "proj1", "", "")
	if err != nil {
		t.Fatalf("ResolveBucketScope error: %v", err)
	}
	if got.Bucket != "program-bucket" || got.Prefix != "program-root" {
		t.Fatalf("unexpected scope: %+v", got)
	}
}

func TestBucketMapping_ProjectThenOrgFallback(t *testing.T) {
	tmpDir := t.TempDir()
	orig, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	defer os.Chdir(orig)
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	if err := exec.Command("git", "init").Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}

	if err := SetBucketMapping("CBDS", "", "org-bucket", "cbds"); err != nil {
		t.Fatalf("set org mapping: %v", err)
	}
	if err := SetBucketMapping("CBDS", "projA", "project-bucket", "cbds/proj-a"); err != nil {
		t.Fatalf("set project mapping: %v", err)
	}

	m, ok, err := GetBucketMapping("cbds", "proja")
	if err != nil {
		t.Fatalf("get project mapping: %v", err)
	}
	if !ok {
		t.Fatalf("expected project mapping to exist")
	}
	if m.Bucket != "project-bucket" || m.Prefix != "cbds/proj-a" {
		t.Fatalf("unexpected project mapping: %+v", m)
	}

	m2, ok, err := GetBucketMapping("cbds", "missing")
	if err != nil {
		t.Fatalf("get org fallback mapping: %v", err)
	}
	if !ok {
		t.Fatalf("expected org fallback mapping to exist")
	}
	if m2.Bucket != "org-bucket" || m2.Prefix != "cbds" {
		t.Fatalf("unexpected org fallback mapping: %+v", m2)
	}

	// sanity: still in repo; avoid flaky path resolution assertions in CI
	if _, err := filepath.EvalSymlinks(filepath.Join(tmpDir, ".git")); err != nil {
		t.Fatalf("expected git repo to exist: %v", err)
	}
}

func TestBucketMapping_ClearsStalePrefixOnOverwrite(t *testing.T) {
	tmpDir := t.TempDir()
	orig, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	defer os.Chdir(orig)
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	if err := exec.Command("git", "init").Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}

	if err := SetBucketMapping("CBDS", "projA", "project-bucket-v1", "cbds/proj-a"); err != nil {
		t.Fatalf("set project mapping with prefix: %v", err)
	}
	if err := SetBucketMapping("CBDS", "projA", "project-bucket-v2", ""); err != nil {
		t.Fatalf("overwrite project mapping without prefix: %v", err)
	}

	m, ok, err := GetBucketMapping("cbds", "proja")
	if err != nil {
		t.Fatalf("get project mapping: %v", err)
	}
	if !ok {
		t.Fatalf("expected project mapping to exist")
	}
	if m.Bucket != "project-bucket-v2" {
		t.Fatalf("unexpected project bucket: %+v", m)
	}
	if m.Prefix != "" {
		t.Fatalf("expected cleared project prefix, got %q", m.Prefix)
	}

	if err := SetBucketMapping("CBDS", "", "org-bucket-v1", "cbds/org"); err != nil {
		t.Fatalf("set org mapping with prefix: %v", err)
	}
	if err := SetBucketMapping("CBDS", "", "org-bucket-v2", ""); err != nil {
		t.Fatalf("overwrite org mapping without prefix: %v", err)
	}

	m2, ok, err := GetBucketMapping("cbds", "missing")
	if err != nil {
		t.Fatalf("get org mapping: %v", err)
	}
	if !ok {
		t.Fatalf("expected org mapping to exist")
	}
	if m2.Bucket != "org-bucket-v2" {
		t.Fatalf("unexpected org bucket: %+v", m2)
	}
	if m2.Prefix != "" {
		t.Fatalf("expected cleared org prefix, got %q", m2.Prefix)
	}
}

func TestMatchesResourceSortsAndDeduplicatesBuckets(t *testing.T) {
	programs := []string{
		"/organization/org/project/project",
		"/organization/org/project/project/",
	}
	payload := bucketapi.BucketsResponse{S3BUCKETS: map[string]bucketapi.BucketMetadata{
		"zeta":  {Programs: &programs},
		"alpha": {Programs: &programs},
		"empty": {},
		"other": {Programs: stringSlice("/organization/other/project/project")},
	}}

	got := MatchesBucketResource(payload, "/organization/org/project/project")
	want := []string{"alpha", "zeta"}
	if len(got) != len(want) {
		t.Fatalf("MatchesResource returned %d buckets, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("MatchesResource[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestMatchesResourceIgnoresEmptyAndInvalidResources(t *testing.T) {
	programs := []string{"/organization/org/project/project"}
	payload := bucketapi.BucketsResponse{S3BUCKETS: map[string]bucketapi.BucketMetadata{
		"bucket": {Programs: &programs},
	}}

	if got := MatchesBucketResource(payload, ""); got != nil {
		t.Errorf("MatchesResource(empty resource) = %v, want nil", got)
	}
	for _, resource := range []string{"project/project", "/organization/other/project/project"} {
		if got := MatchesBucketResource(payload, resource); len(got) != 0 {
			t.Errorf("MatchesResource(%q) = %v, want no matches", resource, got)
		}
	}
}

func stringSlice(values ...string) *[]string {
	return &values
}
