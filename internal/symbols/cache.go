package symbols

import (
	"crypto/sha256"
	"encoding/binary"
	"maps"
	"runtime"
	"slices"
)

// Cache keeps what was parsed of the packages that cannot change.
type Cache interface {
	// Load returns the blob kept under key.
	Load(key uint64) (blob []byte, ok bool)
	// Store keeps each blob under its key. It may return before doing so.
	Store(blobs map[uint64][]byte)
}

// format names what a blob holds. It changes with what parseFile finds and
// with the encoding, so that no blob of another is read.
const format = "symbols1"

// declBytes is the size of an encoded decl.
const declBytes = 16

// Key returns the Package.Key of the packages below dir, whose files never
// change. version tells apart the contents dir has held, if it has held more
// than one.
func Key(dir, version string) uint64 {
	h := sha256.New()
	// The parser is that of the Go golance was built with.
	for _, s := range []string{format, runtime.Version(), dir, version} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	return binary.LittleEndian.Uint64(h.Sum(nil))
}

// encode returns the blob holding files, by path.
func encode(files map[string]*file) []byte {
	var out []byte
	text := func(s string) {
		out = binary.AppendUvarint(out, uint64(len(s)))
		out = append(out, s...)
	}
	for _, path := range slices.Sorted(maps.Keys(files)) {
		f := files[path]
		text(path)
		text(f.names)
		out = binary.AppendUvarint(out, uint64(len(f.decls)))
		for _, d := range f.decls {
			out = binary.LittleEndian.AppendUint32(out, d.mask)
			out = binary.LittleEndian.AppendUint32(out, d.line)
			out = binary.LittleEndian.AppendUint16(out, d.start)
			out = binary.LittleEndian.AppendUint16(out, d.end)
			out = binary.LittleEndian.AppendUint16(out, d.size)
			out = append(out, d.kind, d.flags)
		}
	}
	return out
}

// decode returns the files of blob by path, nil if blob is not what encode
// wrote.
func decode(blob []byte) map[string]*file {
	number := func() (int, bool) {
		n, size := binary.Uvarint(blob)
		if size <= 0 || n > uint64(len(blob)) {
			return 0, false
		}
		blob = blob[size:]
		return int(n), true //nolint:gosec // at most len(blob), checked above
	}
	text := func() (string, bool) {
		n, ok := number()
		if !ok || n > len(blob) {
			return "", false
		}
		s := string(blob[:n])
		blob = blob[n:]
		return s, true
	}
	files := map[string]*file{}
	for len(blob) > 0 {
		path, okPath := text()
		names, okNames := text()
		n, okCount := number()
		if !okPath || !okNames || !okCount || n > len(blob)/declBytes {
			return nil
		}
		f := &file{names: names, decls: make([]decl, n)}
		size := 0
		for i := range f.decls {
			e := blob[i*declBytes:][:declBytes]
			f.decls[i] = decl{
				mask:  binary.LittleEndian.Uint32(e),
				line:  binary.LittleEndian.Uint32(e[4:]),
				start: binary.LittleEndian.Uint16(e[8:]),
				end:   binary.LittleEndian.Uint16(e[10:]),
				size:  binary.LittleEndian.Uint16(e[12:]),
				kind:  e[14],
				flags: e[15],
			}
			size += int(f.decls[i].size)
		}
		// A search slices names by the sizes.
		if size != len(names) {
			return nil
		}
		blob = blob[n*declBytes:]
		files[path] = f
	}
	return files
}
