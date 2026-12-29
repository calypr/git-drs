package addref

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/calypr/git-drs/pkg/gitrepo/pointer"

	drsapi "github.com/calypr/syfon/apigen/drs"
	"github.com/calypr/syfon/client/hash"
)

// writeDRSPointer writes a git-drs pointer that preserves the retrievable DRS URI.
func writeDRSPointer(drsObj *drsapi.DrsObject, dst string, drsURI string) error {
	checksum := hash.NormalizeChecksum(hash.ConvertDrsChecksumsToHashInfo(drsObj.Checksums).SHA256)
	content, err := pointer.FormatDRS(drsURI, checksum, drsObj.Size)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return fmt.Errorf("failed to write DRS pointer file: %w", err)
	}
	_, writeErr := io.WriteString(f, content)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(dst)
		return fmt.Errorf("failed to write DRS pointer file: %w", errors.Join(writeErr, closeErr))
	}
	return nil
}
