package epub

import (
	"archive/zip"
	"fmt"
	"path"
	"strings"
)

// Archive is an opened EPUB for read-only access by exporters.
type Archive struct {
	zr   *zip.ReadCloser
	arch *epubArchive
	// OPF is the archive path of the package document.
	OPF string
}

// OpenArchive opens an EPUB and locates its package document.
func OpenArchive(filePath string) (*Archive, error) {
	zr, err := zip.OpenReader(filePath)
	if err != nil {
		return nil, fmt.Errorf("invalid EPUB archive: %w", err)
	}
	arch := newArchive(&zr.Reader)
	opf, err := arch.findPackage()
	if err != nil {
		zr.Close()
		return nil, err
	}
	return &Archive{zr: zr, arch: arch, OPF: opf}, nil
}

// Close releases the archive.
func (a *Archive) Close() error { return a.zr.Close() }

// Files lists the archive entries in stored order.
func (a *Archive) Files() []*zip.File { return a.zr.File }

// Read returns an entry's bytes under the same size limits as ReadBook.
func (a *Archive) Read(name string) ([]byte, error) { return a.arch.readByName(name) }

// Resolve maps a path to an archive entry name, tolerating case and
// Unicode normalization differences; "" when absent or ambiguous.
func (a *Archive) Resolve(name string) string { return a.arch.resolve(name) }

// ResolveHref resolves a manifest href relative to the package document.
func (a *Archive) ResolveHref(href string) string {
	base := path.Dir(a.OPF)
	if base == "." {
		base = ""
	}
	p, _, _ := strings.Cut(strings.ReplaceAll(strings.TrimSpace(href), "\\", "/"), "#")
	return a.arch.resolveHref(base, p)
}

// Spine returns the narratable spine documents in reading order, matching
// the Chapter.Href values produced by ReadBook.
func (a *Archive) Spine() ([]string, error) {
	raw, err := a.Read(a.OPF)
	if err != nil {
		return nil, err
	}
	pkg, err := parseOPF(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid EPUB package %q: %w", a.OPF, err)
	}
	return spineDocuments(a.arch, pkg, a.OPF), nil
}
