package store_pebble

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"

	"github.com/cockroachdb/pebble/v2/vfs"
)

// PublicationID is local to one publication, not its portable witness content.
// The zero value means the ID is unavailable.
type PublicationID [16]byte

const (
	publicationIDFile = "publication-id"
	publicationIDTemp = ".publication-id.tmp"
	publicationIDHex  = 2 * len(PublicationID{})
	publicationIDSize = publicationIDHex + 1 + 2*len(HeadDigest{}) + 1
)

type publicationBinding struct {
	id     PublicationID
	digest HeadDigest
}

func readPublicationBinding(fs vfs.FS, dir string) publicationBinding {
	f, err := fs.Open(fs.PathJoin(dir, publicationIDFile))
	if err != nil {
		return publicationBinding{}
	}
	defer func() { _ = f.Close() }()
	// One bounded file read. Never accept a truncated file or a valid prefix.
	var raw [publicationIDSize + 1]byte
	n, err := io.ReadFull(f, raw[:])
	if err != io.ErrUnexpectedEOF || n != publicationIDSize || raw[publicationIDHex] != '\n' || raw[n-1] != '\n' {
		return publicationBinding{}
	}
	var b publicationBinding
	if _, err := hex.Decode(b.id[:], raw[:publicationIDHex]); err != nil {
		return publicationBinding{}
	}
	if _, err := hex.Decode(b.digest[:], raw[publicationIDHex+1:n-1]); err != nil {
		return publicationBinding{}
	}
	return b
}

func syncPublicationDir(fs vfs.FS, dir string) error {
	f, err := fs.OpenDir(dir)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func invalidatePublicationID(fs vfs.FS, dir string) error {
	if err := fs.Remove(fs.PathJoin(dir, publicationIDFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Sync even when the name is absent; a prior attempt may have removed it
	// but failed to make the deletion durable.
	return syncPublicationDir(fs, dir)
}

func writePublicationBinding(fs vfs.FS, dir string, b publicationBinding) error {
	// A Head owns the directory exclusively and serializes publications, so
	// there is a single reserved staging name, also safe to reuse after a crash.
	temp := fs.PathJoin(dir, publicationIDTemp)
	f, err := fs.Create(temp, vfs.WriteCategoryUnspecified)
	if err != nil {
		return err
	}
	defer func() { _ = fs.Remove(temp) }()
	var raw [publicationIDSize]byte
	hex.Encode(raw[:publicationIDHex], b.id[:])
	raw[publicationIDHex] = '\n'
	hex.Encode(raw[publicationIDHex+1:len(raw)-1], b.digest[:])
	raw[len(raw)-1] = '\n'
	n, err := f.Write(raw[:])
	if err == nil && n != len(raw) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return errors.Join(err, f.Close())
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := fs.Rename(temp, fs.PathJoin(dir, publicationIDFile)); err != nil {
		return err
	}
	return syncPublicationDir(fs, dir)
}

func (h *Head) installPublicationID(digest HeadDigest) {
	b := publicationBinding{digest: digest}
	for b.id == (PublicationID{}) {
		// crypto/rand.Read fills the buffer or terminates the process.
		_, _ = rand.Read(b.id[:])
	}
	if err := writePublicationBinding(h.options.FS, h.directory, b); err != nil {
		// Ingest already committed. Leave the ID unavailable if possible; if
		// rename was already visible it names only this committed publication.
		_ = invalidatePublicationID(h.options.FS, h.directory)
	}
}
