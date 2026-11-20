package keploy

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"sort"
)

// covmeta.go reads the function names of a build from the coverage meta-data
// file (covmeta.<hash>) that coverage.WriteMetaDir writes. The file is Go's own
// format (internal/coverage, meta-data file version 1), which a program can't
// import, so the few parts needed are read here. Only the build's functions
// are read: their names, files and code ranges.

// codeFunc is one function of the build: its name as Go's coverage tool names
// it ("getUser", "*Server.Handle", or "func.L12.C9" for a function literal
// outside any function) and the range of its code as
// [startLine, startCol, endLine, endCol], from its first block to its last.
type codeFunc struct {
	Name string `json:"name"`
	Span [4]int `json:"span"`
}

// Layout of meta-data file version 1 (internal/coverage/defs.go).
const (
	metaFileVersion = 1
	// metaFileHeaderSize is MetaFileHeader: magic, version, total length,
	// entries, file hash, string table offset and length, counter mode and
	// granularity, padding.
	metaFileHeaderSize = 4 + 4 + 8 + 8 + 16 + 4 + 4 + 1 + 1 + 6
	// metaPkgHeaderSize is MetaSymbolHeader (CovMetaHeaderSize); NumFuncs is
	// its last field.
	metaPkgHeaderSize   = 44
	metaPkgNumFuncsAt   = 40
	maxFuncNameLen      = 1024
	maxUnitsPerFunction = 1 << 20
)

var (
	metaMagic         = [4]byte{0x00, 0x63, 0x76, 0x6d}
	errMetaCorrupt    = errors.New("corrupt coverage meta-data")
	errMetaNewVersion = errors.New("coverage meta-data of an unknown version")
)

// readBuildFuncs reads the functions of the main module from the meta-data
// file at path, keyed like the blocks (fileKey). Functions with no blocks are
// left out; each file's functions are sorted by where they start.
func readBuildFuncs(path, modulePath string) (map[string][]codeFunc, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseMetaFuncs(data, modulePath)
}

// parseMetaFuncs reads the functions out of a meta-data file's bytes.
func parseMetaFuncs(data []byte, modulePath string) (map[string][]codeFunc, error) {
	if len(data) < metaFileHeaderSize || [4]byte(data[:4]) != metaMagic {
		return nil, errMetaCorrupt
	}
	if v := binary.LittleEndian.Uint32(data[4:]); v > metaFileVersion {
		return nil, fmt.Errorf("%w %d", errMetaNewVersion, v)
	}
	entries := binary.LittleEndian.Uint64(data[16:])
	tableEnd := uint64(metaFileHeaderSize) + 16*entries
	if entries > uint64(len(data)) || tableEnd > uint64(len(data)) {
		return nil, errMetaCorrupt
	}
	out := make(map[string][]codeFunc)
	for i := uint64(0); i < entries; i++ {
		off := binary.LittleEndian.Uint64(data[metaFileHeaderSize+8*i:])
		size := binary.LittleEndian.Uint64(data[metaFileHeaderSize+8*(entries+i):])
		if off > uint64(len(data)) || size > uint64(len(data))-off {
			return nil, errMetaCorrupt
		}
		if err := parsePackageFuncs(data[off:off+size], modulePath, out); err != nil {
			return nil, err
		}
	}
	for _, funcs := range out {
		sort.Slice(funcs, func(i, j int) bool {
			return lessPos(funcs[i].Span[0], funcs[i].Span[1], funcs[j].Span[0], funcs[j].Span[1])
		})
	}
	return out, nil
}

// parsePackageFuncs adds one package's functions to out.
func parsePackageFuncs(pkg []byte, modulePath string, out map[string][]codeFunc) error {
	if len(pkg) < metaPkgHeaderSize {
		return errMetaCorrupt
	}
	numFuncs := uint64(binary.LittleEndian.Uint32(pkg[metaPkgNumFuncsAt:]))
	if numFuncs > uint64(len(pkg)-metaPkgHeaderSize)/4 {
		return errMetaCorrupt
	}
	r := &metaReader{b: pkg, off: metaPkgHeaderSize + 4*int(numFuncs)}
	strs := make([]string, r.uleb(uint64(len(pkg))))
	for k := range strs {
		strs[k] = r.str()
	}
	if r.err != nil {
		return r.err
	}
	for f := uint64(0); f < numFuncs; f++ {
		r.off = int(binary.LittleEndian.Uint32(pkg[metaPkgHeaderSize+4*f:]))
		units := r.uleb(maxUnitsPerFunction)
		name, file := r.index(strs), r.index(strs)
		var span [4]int
		for u := uint64(0); u < units; u++ {
			var unit [5]int
			for k := range unit {
				unit[k] = int(r.uleb(1 << 31))
			}
			if u == 0 || lessPos(unit[0], unit[1], span[0], span[1]) {
				span[0], span[1] = unit[0], unit[1]
			}
			if u == 0 || lessPos(span[2], span[3], unit[2], unit[3]) {
				span[2], span[3] = unit[2], unit[3]
			}
		}
		r.uleb(1) // literal flag: a literal inside a function is already part of it
		if r.err != nil {
			return r.err
		}
		key, ok := fileKey(file, modulePath)
		if !ok || units == 0 || name == "" || len(name) > maxFuncNameLen {
			continue
		}
		out[key] = append(out[key], codeFunc{Name: name, Span: span})
	}
	return nil
}

// lessPos reports whether line:col a is before line:col b.
func lessPos(aLine, aCol, bLine, bCol int) bool {
	return aLine < bLine || (aLine == bLine && aCol < bCol)
}

// metaReader reads ULEB128 numbers and strings from a package's meta-data. The
// first error sticks; reads after it return zero values.
type metaReader struct {
	b   []byte
	off int
	err error
}

// uleb reads one ULEB128 number, which must not be over max.
func (r *metaReader) uleb(max uint64) uint64 {
	var v uint64
	for shift := uint(0); r.err == nil; shift += 7 {
		if r.off < 0 || r.off >= len(r.b) || shift > 63 {
			r.err = errMetaCorrupt
			break
		}
		c := r.b[r.off]
		r.off++
		v |= uint64(c&0x7f) << shift
		if c&0x80 == 0 {
			if v > max {
				r.err = errMetaCorrupt
				break
			}
			return v
		}
	}
	return 0
}

// str reads one string: its length, then its bytes.
func (r *metaReader) str() string {
	n := r.uleb(uint64(len(r.b)))
	if r.err != nil || uint64(len(r.b)-r.off) < n {
		r.err = errMetaCorrupt
		return ""
	}
	s := string(r.b[r.off : r.off+int(n)])
	r.off += int(n)
	return s
}

// index reads a string table index and returns its string.
func (r *metaReader) index(strs []string) string {
	i := r.uleb(uint64(len(strs)))
	if r.err != nil || i >= uint64(len(strs)) {
		r.err = errMetaCorrupt
		return ""
	}
	return strs[i]
}
