package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/calypr/git-drs/pkg/lfs/pointer"
)

// Object identifies the payload expected by a Git LFS or DRS pointer.
type Object struct {
	OID         string
	Size        int64
	SHA256      string
	Placeholder bool
}

func (o Object) ExpectedSHA256() string {
	if digest := normalizeSHA256(o.SHA256); digest != "" {
		return digest
	}
	return o.oidSHA256()
}

func (o Object) oidSHA256() string {
	if o.Placeholder || pointer.IsDRSURI(o.OID) {
		return ""
	}
	return normalizeSHA256(o.OID)
}

func normalizeSHA256(value string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(value)), "sha256:")
}

type ObjectState struct {
	Info     os.FileInfo
	Complete bool
}

func (s ObjectState) Changed(path string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return s.Info != nil, nil
	}
	if err != nil {
		return false, err
	}
	return s.Info == nil || !os.SameFile(info, s.Info) || info.Size() != s.Info.Size() ||
		!info.ModTime().Equal(s.Info.ModTime()), nil
}

// Inspect checks the payload and its transfer checkpoint before reusing a
// previous verification. A missing path is an ordinary cache miss.
func (o Object) Inspect(ctx context.Context, path string) (ObjectState, error) {
	return o.InspectWithProgress(ctx, path, nil)
}

// InspectWithProgress reports bytes hashed when a fresh verification is needed.
func (o Object) InspectWithProgress(ctx context.Context, path string, onProgress func(int64)) (ObjectState, error) {
	var state ObjectState
	if err := ctx.Err(); err != nil {
		return state, err
	}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	state.Info = info
	if !info.Mode().IsRegular() {
		return state, fmt.Errorf("cached object path is not a regular file: %s", path)
	}
	if (o.Size >= 0 && info.Size() != o.Size) || IncompleteDownloadCheckpoint(path, -1) {
		return state, nil
	}
	want := o.ExpectedSHA256()
	if oid := o.oidSHA256(); oid != "" && oid != want {
		return state, nil
	}
	if want == "" || o.hasVerification(path, info) {
		state.Complete = true
		return state, nil
	}
	src, err := os.Open(path)
	if err != nil {
		return state, err
	}
	defer src.Close()
	opened, err := src.Stat()
	if err != nil {
		return state, err
	}
	if !os.SameFile(info, opened) || !opened.Mode().IsRegular() {
		return state, nil
	}
	hasher := sha256.New()
	if onProgress != nil {
		onProgress(0)
	}
	writer := io.Writer(hasher)
	if onProgress != nil {
		writer = &hashProgressWriter{Writer: hasher, report: onProgress}
	}
	n, err := io.Copy(writer, cancellableHashReader{ctx: ctx, Reader: src})
	if err != nil {
		return state, err
	}
	if onProgress != nil {
		onProgress(n)
	}
	changed, err := state.Changed(path)
	if err != nil || changed || IncompleteDownloadCheckpoint(path, -1) {
		return state, err
	}
	state.Complete = n == info.Size() && hex.EncodeToString(hasher.Sum(nil)) == want
	if state.Complete {
		o.RememberVerified(path, info)
	}
	return state, nil
}

type hashProgressWriter struct {
	io.Writer
	report      func(int64)
	total, last int64
}

func (w *hashProgressWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	w.total += int64(n)
	if w.total-w.last >= 64<<20 {
		w.report(w.total)
		w.last = w.total
	}
	return n, err
}

type verification struct {
	Version    int    `json:"version"`
	OID        string `json:"oid"`
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
	ModifiedNS int64  `json:"modified_ns"`
	Device     uint64 `json:"device"`
	Inode      uint64 `json:"inode"`
}

func verificationPath(path string) string { return path + ".git-drs-verified.json" }

func (o Object) verification(info os.FileInfo) verification {
	device, inode := cacheFileIdentity(info)
	return verification{Version: 1, OID: o.OID, SHA256: o.ExpectedSHA256(), Size: o.Size,
		ModifiedNS: info.ModTime().UnixNano(), Device: device, Inode: inode}
}

func (o Object) hasVerification(path string, info os.FileInfo) bool {
	expected := o.verification(info)
	if expected.Inode == 0 {
		return false
	}
	data, err := os.ReadFile(verificationPath(path))
	var saved verification
	return err == nil && json.Unmarshal(data, &saved) == nil && saved == expected
}

// RememberVerified records an already checked object. The receipt is optional
// and is reused only while it describes the same cache file.
func (o Object) RememberVerified(path string, info os.FileInfo) {
	if info == nil || o.ExpectedSHA256() == "" || IncompleteDownloadCheckpoint(path, -1) {
		return
	}
	record := o.verification(info)
	if record.Inode == 0 {
		return
	}
	if changed, err := (ObjectState{Info: info}).Changed(path); err != nil || changed {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".git-drs-verified-*")
	if err != nil {
		return
	}
	defer os.Remove(tmp.Name())
	err = json.NewEncoder(tmp).Encode(record)
	if closeErr := tmp.Close(); err == nil && closeErr == nil {
		_ = os.Rename(tmp.Name(), verificationPath(path))
	}
}
