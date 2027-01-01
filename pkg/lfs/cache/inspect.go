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

	"github.com/calypr/git-drs/pkg/lfs/pointer"
)

// Object describes the expected payload at a cache path.
type Object struct {
	OID    string
	Size   int64
	SHA256 string
}

// ObjectFromPointer resolves pointer metadata before using it to verify bytes.
func ObjectFromPointer(p pointer.Pointer) (Object, error) {
	checksum, err := p.ExpectedSHA256()
	if err != nil {
		return Object{}, err
	}
	return Object{OID: p.Oid, Size: p.Size, SHA256: checksum}, nil
}

type ObjectState struct {
	Info           os.FileInfo
	Complete       bool
	verifiedSHA256 string
	mismatchSHA256 string
}

func (s ObjectState) Changed(path string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return s.Info != nil, nil
	}
	if err != nil {
		return false, err
	}
	return !s.sameFile(info), nil
}

func sameFileAndModTime(before, after os.FileInfo) bool {
	return before != nil && after != nil && os.SameFile(before, after) &&
		before.Size() == after.Size() && before.ModTime().Equal(after.ModTime())
}

func (s ObjectState) sameFile(info os.FileInfo) bool {
	if !sameFileAndModTime(s.Info, info) {
		return false
	}
	_, _, before := cacheFileIdentity(s.Info)
	_, _, after := cacheFileIdentity(info)
	return before == after
}

// MatchesVerifiedFile checks that an open file still matches the inspected
// snapshot and was checked against the requested checksum.
func (s ObjectState) MatchesVerifiedFile(info os.FileInfo, checksum string) bool {
	if checksum == "" || s.verifiedSHA256 != checksum || !s.sameFile(info) {
		return false
	}
	_, inode, _ := cacheFileIdentity(info)
	return inode != 0
}

// Inspect checks the payload and its transfer checkpoint before reusing a
// previous verification. A missing path is an ordinary cache miss.
func (o Object) Inspect(ctx context.Context, path string) (ObjectState, error) {
	return o.InspectWithProgress(ctx, path, nil)
}

// InspectWithProgress reports bytes hashed when a fresh verification is needed.
func (o Object) InspectWithProgress(ctx context.Context, path string, onProgress func(int64)) (ObjectState, error) {
	return o.inspect(ctx, path, onProgress, false)
}

func (o Object) inspect(ctx context.Context, path string, onProgress func(int64), verifyWithCheckpoint bool) (ObjectState, error) {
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
	if (o.Size >= 0 && info.Size() != o.Size) || (!verifyWithCheckpoint && IncompleteDownloadCheckpoint(path, -1)) {
		return state, nil
	}
	want := o.SHA256
	if want == "" || (!verifyWithCheckpoint && o.hasVerification(path, info)) {
		state.Complete = true
		state.verifiedSHA256 = want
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
	if !state.sameFile(opened) || !opened.Mode().IsRegular() {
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
	if err != nil || changed || (!verifyWithCheckpoint && IncompleteDownloadCheckpoint(path, -1)) {
		return state, err
	}
	state.Complete = n == info.Size() && hex.EncodeToString(hasher.Sum(nil)) == want
	if state.Complete {
		state.verifiedSHA256 = want
		o.RememberVerified(path, info)
	} else if n == info.Size() {
		// Reuse a negative result only on platforms that can detect a rewrite
		// which preserves the file's size and modification time.
		if _, inode, _ := cacheFileIdentity(info); inode != 0 {
			state.mismatchSHA256 = want
		}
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
	ChangedNS  int64  `json:"changed_ns"`
	Device     uint64 `json:"device"`
	Inode      uint64 `json:"inode"`
}

func verificationPath(path string) string { return path + ".git-drs-verified.json" }

func (o Object) verification(info os.FileInfo) verification {
	device, inode, changed := cacheFileIdentity(info)
	return verification{Version: 2, OID: o.OID, SHA256: o.SHA256, Size: o.Size,
		ModifiedNS: info.ModTime().UnixNano(), ChangedNS: changed, Device: device, Inode: inode}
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

func (o Object) verifiedStage(path string, info os.FileInfo) (Object, bool) {
	if !info.Mode().IsRegular() || (o.Size >= 0 && info.Size() != o.Size) || IncompleteDownloadCheckpoint(path, -1) {
		return o, false
	}
	data, err := os.ReadFile(verificationPath(path))
	var receipt verification
	if err != nil || json.Unmarshal(data, &receipt) != nil || receipt.Inode == 0 ||
		!pointer.IsSHA256(receipt.SHA256) || pointer.NormalizeDRSURI(receipt.OID) != pointer.NormalizeDRSURI(o.OID) {
		return o, false
	}
	o.OID, o.Size, o.SHA256 = receipt.OID, info.Size(), receipt.SHA256
	return o, receipt == o.verification(info)
}

// RememberVerified records an already checked object. The receipt is optional
// and is reused only while it describes the same cache file.
func (o Object) RememberVerified(path string, info os.FileInfo) {
	if info == nil || o.SHA256 == "" || IncompleteDownloadCheckpoint(path, -1) {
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
