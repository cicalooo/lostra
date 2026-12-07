package basalt

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

// PackHeaderBytes is how much of a .basalt file the header occupies.
const PackHeaderBytes = 64 * 1024

var packMagic = []byte("BASALTMF")

// PackSection is one section entry in a .basalt header.
type PackSection struct {
	Name   string
	Offset uint64
	Bytes  uint64
}

// PackHeader is the parsed BASALTMF header.
type PackHeader struct {
	Version   uint32
	FileBytes uint64
	Sections  []PackSection
}

// Has reports whether the pack contains a section.
func (h PackHeader) Has(name string) bool {
	for _, s := range h.Sections {
		if s.Name == name {
			return true
		}
	}
	return false
}

// HasPrefix reports whether any section name starts with prefix.
func (h PackHeader) HasPrefix(prefix string) bool {
	for _, s := range h.Sections {
		if strings.HasPrefix(s.Name, prefix) {
			return true
		}
	}
	return false
}

// Vision lists vision/* sections.
func (h PackHeader) Vision() []string {
	var out []string
	for _, s := range h.Sections {
		if strings.HasPrefix(s.Name, "vision/") {
			out = append(out, s.Name)
		}
	}
	sort.Strings(out)
	return out
}

// ReadPackHeader reads and parses the header of a local .basalt file (64 KiB read only).
func ReadPackHeader(path string) (PackHeader, error) {
	f, err := os.Open(path)
	if err != nil {
		return PackHeader{}, err
	}
	defer f.Close()
	buf := make([]byte, PackHeaderBytes)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.ErrUnexpectedEOF {
		return PackHeader{}, err
	}
	return ParsePackHeader(buf[:n])
}

// ParsePackHeader parses a BASALTMF v2 header.
func ParsePackHeader(data []byte) (PackHeader, error) {
	if len(data) < 64 {
		return PackHeader{}, fmt.Errorf("pack header too short (%d bytes)", len(data))
	}
	if !bytes.Equal(data[:8], packMagic) {
		return PackHeader{}, fmt.Errorf("not a .basalt pack (magic %q)", data[:8])
	}
	h := PackHeader{
		Version:   binary.LittleEndian.Uint32(data[8:]),
		FileBytes: binary.LittleEndian.Uint64(data[16:]),
	}
	n := int(binary.LittleEndian.Uint32(data[12:]))
	if h.Version != 2 {
		return h, fmt.Errorf("unsupported .basalt version %d (need 2)", h.Version)
	}
	for i := 0; i < n; i++ {
		off := 64 + 128*i
		if off+128 > len(data) {
			return h, fmt.Errorf("pack header truncated at section %d of %d", i, n)
		}
		raw := data[off : off+64]
		if j := bytes.IndexByte(raw, 0); j >= 0 {
			raw = raw[:j]
		}
		h.Sections = append(h.Sections, PackSection{
			Name:   string(raw),
			Offset: binary.LittleEndian.Uint64(data[off+64:]),
			Bytes:  binary.LittleEndian.Uint64(data[off+72:]),
		})
	}
	return h, nil
}
