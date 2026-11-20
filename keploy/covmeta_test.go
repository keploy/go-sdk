package keploy

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

// metaFunc is one function for encodeMeta: its name, file, blocks
// ([startLine, startCol, endLine, endCol, numStmt]) and literal flag.
type metaFunc struct {
	name, file string
	units      [][5]int
	lit        bool
}

// encodeMeta writes a meta-data file of version 1 with one package per entry
// of pkgs, as internal/coverage/encodemeta does.
func encodeMeta(version uint32, pkgs ...[]metaFunc) []byte {
	payloads := make([][]byte, 0, len(pkgs))
	for _, funcs := range pkgs {
		payloads = append(payloads, encodeMetaPackage(funcs))
	}
	var b bytes.Buffer
	b.Write(metaMagic[:])
	binary.Write(&b, binary.LittleEndian, version)
	binary.Write(&b, binary.LittleEndian, uint64(0)) // total length, not read
	binary.Write(&b, binary.LittleEndian, uint64(len(payloads)))
	b.Write(make([]byte, 16+4+4+1+1+6)) // file hash, string table, mode, granularity, padding
	off := uint64(metaFileHeaderSize + 16*len(payloads))
	for _, p := range payloads {
		binary.Write(&b, binary.LittleEndian, off)
		off += uint64(len(p))
	}
	for _, p := range payloads {
		binary.Write(&b, binary.LittleEndian, uint64(len(p)))
	}
	for _, p := range payloads {
		b.Write(p)
	}
	return b.Bytes()
}

func encodeMetaPackage(funcs []metaFunc) []byte {
	var strs []string
	index := map[string]int{}
	intern := func(s string) int {
		if i, ok := index[s]; ok {
			return i
		}
		index[s] = len(strs)
		strs = append(strs, s)
		return index[s]
	}
	var table []byte
	encoded := make([][]byte, 0, len(funcs))
	for _, f := range funcs {
		var e []byte
		e = binary.AppendUvarint(e, uint64(len(f.units)))
		e = binary.AppendUvarint(e, uint64(intern(f.name)))
		e = binary.AppendUvarint(e, uint64(intern(f.file)))
		for _, u := range f.units {
			for _, v := range u {
				e = binary.AppendUvarint(e, uint64(v))
			}
		}
		lit := uint64(0)
		if f.lit {
			lit = 1
		}
		encoded = append(encoded, binary.AppendUvarint(e, lit))
	}
	table = binary.AppendUvarint(table, uint64(len(strs)))
	for _, s := range strs {
		table = binary.AppendUvarint(table, uint64(len(s)))
		table = append(table, s...)
	}
	header := make([]byte, metaPkgHeaderSize)
	binary.LittleEndian.PutUint32(header[metaPkgNumFuncsAt:], uint32(len(funcs)))
	out := append(header, make([]byte, 4*len(funcs))...)
	out = append(out, table...)
	for i, e := range encoded {
		binary.LittleEndian.PutUint32(out[metaPkgHeaderSize+4*i:], uint32(len(out)))
		out = append(out, e...)
	}
	return out
}

func TestParseMetaFuncs(t *testing.T) {
	data := encodeMeta(metaFileVersion,
		[]metaFunc{
			// Blocks in any order: the span is the first start to the last end.
			{name: "GetUser", file: "example.com/app/handlers/user.go", units: [][5]int{{12, 3, 14, 4, 2}, {10, 2, 11, 9, 1}}},
			{name: "*Server.Handle", file: "example.com/app/handlers/user.go", units: [][5]int{{3, 2, 5, 1, 2}}},
			{name: "func.L20.C9", file: "example.com/app/handlers/user.go", units: [][5]int{{21, 3, 21, 20, 1}}, lit: true},
			// A function with no blocks shows nothing.
			{name: "empty", file: "example.com/app/handlers/user.go"},
		},
		[]metaFunc{
			{name: "Run", file: "example.com/app/main.go", units: [][5]int{{8, 2, 9, 1, 1}}},
			// Other modules' files are left out, as their blocks are.
			{name: "Do", file: "example.com/lib/lib.go", units: [][5]int{{1, 1, 2, 1, 1}}},
		},
	)
	got, err := parseMetaFuncs(data, "example.com/app")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]codeFunc{
		"handlers/user.go": {
			{Name: "*Server.Handle", Span: [4]int{3, 2, 5, 1}},
			{Name: "GetUser", Span: [4]int{10, 2, 14, 4}},
			{Name: "func.L20.C9", Span: [4]int{21, 3, 21, 20}},
		},
		"main.go": {{Name: "Run", Span: [4]int{8, 2, 9, 1}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseMetaFuncs = %v, want %v", got, want)
	}
}

func TestParseMetaFuncsRefusesBadData(t *testing.T) {
	good := encodeMeta(metaFileVersion, []metaFunc{
		{name: "GetUser", file: "example.com/app/user.go", units: [][5]int{{10, 2, 14, 4, 2}}},
	})
	if _, err := parseMetaFuncs(encodeMeta(metaFileVersion+1), "example.com/app"); !errors.Is(err, errMetaNewVersion) {
		t.Errorf("a newer version: err = %v, want errMetaNewVersion", err)
	}
	bad := append([]byte(nil), good...)
	bad[0] = 'x'
	if _, err := parseMetaFuncs(bad, "example.com/app"); !errors.Is(err, errMetaCorrupt) {
		t.Errorf("a wrong magic: err = %v, want errMetaCorrupt", err)
	}
	// Every cut of the file is an error, never a panic.
	for n := 0; n < len(good); n++ {
		if _, err := parseMetaFuncs(good[:n], "example.com/app"); err == nil {
			t.Fatalf("the first %d of %d bytes: no error", n, len(good))
		}
	}
}

// TestReadBuildFuncsOfARealBuild builds a small app with -cover, runs it, and
// reads the meta-data file Go wrote for it, so the reader is checked against
// the real format.
func TestReadBuildFuncsOfARealBuild(t *testing.T) {
	if testing.Short() {
		t.Skip("builds an app")
	}
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go tool")
	}
	dir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.21\n",
		"main.go": `package main

import "example.com/app/shop"

type Server struct{}

func (s *Server) Handle() int {
	n := 0
	for i := 0; i < 3; i++ {
		n += i
	}
	return n
}

var double = func(x int) int {
	return x * 2
}

func main() {
	_ = double((&Server{}).Handle())
	_ = shop.Total(nil)
}
`,
		"shop/shop.go": `package shop

func Total(prices []int) int {
	sum := 0
	for _, p := range prices {
		sum += p
	}
	return sum
}
`,
	}
	for name, text := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(dir, "app")
	build := exec.Command(goTool, "build", "-cover", "-covermode=atomic", "-o", bin, ".")
	build.Dir = dir
	build.Env = append(os.Environ(), "GOFLAGS=-mod=mod", "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	covDir := filepath.Join(dir, "cov")
	if err := os.Mkdir(covDir, 0o755); err != nil {
		t.Fatal(err)
	}
	run := exec.Command(bin)
	run.Env = append(os.Environ(), "GOCOVERDIR="+covDir)
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	hash := metaHash(covDir)
	if hash == "" {
		t.Fatal("no covmeta file written")
	}
	got, err := readBuildFuncs(filepath.Join(covDir, "covmeta."+hash), "example.com/app")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]codeFunc{
		"main.go": {
			{Name: "*Server.Handle", Span: [4]int{8, 2, 12, 10}},
			{Name: "func.L15.C14", Span: [4]int{16, 2, 17, 1}},
			{Name: "main", Span: [4]int{20, 2, 22, 1}},
		},
		"shop/shop.go": {{Name: "Total", Span: [4]int{4, 2, 8, 12}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("readBuildFuncs = %v, want %v", got, want)
	}
}

// BenchmarkParseMetaFuncs: reading the function names of a large build (300 packages of 470
// functions, 141k in all, 7 blocks each) from its meta-data file, as the SDK does once per test set.
func BenchmarkParseMetaFuncs(b *testing.B) {
	pkgs := make([][]metaFunc, 300)
	for p := range pkgs {
		for f := 0; f < 470; f++ {
			units := make([][5]int, 7)
			for k := range units {
				line := 1 + f*24 + 3*k
				units[k] = [5]int{line, 2, line + 2, 9, 2}
			}
			pkgs[p] = append(pkgs[p], metaFunc{
				name:  fmt.Sprintf("*Service%d.Handle%d", p, f),
				file:  fmt.Sprintf("example.com/app/svc%03d/file%d.go", p, f/47),
				units: units,
			})
		}
	}
	data := encodeMeta(metaFileVersion, pkgs...)
	b.ReportAllocs()
	b.ResetTimer() // it also drops reported metrics, so the file's size is reported after it
	b.ReportMetric(float64(len(data))/(1<<20), "MB-meta")
	for i := 0; i < b.N; i++ {
		if _, err := parseMetaFuncs(data, "example.com/app"); err != nil {
			b.Fatal(err)
		}
	}
}
