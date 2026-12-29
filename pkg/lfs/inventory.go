package lfs

// LfsFileInfo represents a Git LFS pointer discovered in Git history or CLI output.
type LfsFileInfo struct {
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	Checkout    bool   `json:"checkout"`
	Downloaded  bool   `json:"downloaded"`
	IsPointer   bool   `json:"is_pointer,omitempty"`
	OidType     string `json:"oid_type"`
	Oid         string `json:"oid"`
	Version     string `json:"version"`
	SHA256      string `json:"sha256,omitempty"`
	Placeholder bool   `json:"placeholder,omitempty"`
}
