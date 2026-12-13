package segment

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
)

// segmentBlockWriter implements BlockWriter for a single field within a segment.
// It derives full block names from the field name and kind, handles 8-byte
// alignment, offset tracking, checksums, and block registration.
type segmentBlockWriter struct {
	field       string
	w           io.Writer
	off         *uint64
	blockIndex  map[string]BlockDef
	curChecksum hash.Hash
	openStream  bool
}

func newSegmentBlockWriter(
	field string,
	w io.Writer,
	off *uint64,
	blockIndex map[string]BlockDef,
) *segmentBlockWriter {
	return &segmentBlockWriter{
		field:      field,
		w:          w,
		off:        off,
		blockIndex: blockIndex,
	}
}

func (bw *segmentBlockWriter) WriteBlock(kind string, data []byte) error {
	s, err := bw.OpenBlock(kind)
	if err != nil {
		return err
	}
	if _, err := s.Write(data); err != nil {
		return err
	}
	return s.Close()
}

// OpenBlock begins a streamed block for bw.field. It aligns the stream to 8
// bytes, records the post-alignment offset, and starts an incremental checksum.
// The returned blockStream feeds bytes straight through writeBytes (advancing
// the shared offset and checksum) so a large payload never has to be buffered.
func (bw *segmentBlockWriter) OpenBlock(kind string) (BlockStream, error) {
	if bw.field == "" {
		return nil, fmt.Errorf("segmentBlockWriter: empty field name")
	}
	if kind == "" || kind == BlockKindWildcards {
		return nil, fmt.Errorf("segmentBlockWriter: invalid block kind %q", kind)
	}
	return bw.openNamedBlock(blockKey(bw.field, kind), bw.field, kind)
}

func (bw *segmentBlockWriter) openNamedBlock(key, field, kind string) (BlockStream, error) {
	if bw.openStream {
		return nil, fmt.Errorf("segmentBlockWriter: previous block stream still open")
	}
	if err := bw.alignTo8(); err != nil {
		return nil, err
	}
	bw.openStream = true
	bw.beginChecksum()
	return &blockStream{bw: bw, key: key, field: field, kind: kind, offset: *bw.off}, nil
}

// blockStream is a single in-progress block owned by one segmentBlockWriter.
type blockStream struct {
	bw     *segmentBlockWriter
	key    string
	field  string
	kind   string
	offset uint64
	closed bool
}

func (s *blockStream) Write(p []byte) (int, error) {
	if s.closed {
		return 0, fmt.Errorf("blockStream: write after close")
	}
	before := *s.bw.off
	err := s.bw.writeBytes(p)
	return int(*s.bw.off - before), err
}

func (s *blockStream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	bw := s.bw
	bw.openStream = false
	sum := bw.finishChecksum()
	if _, exists := bw.blockIndex[s.key]; exists {
		return fmt.Errorf("segmentBlockWriter: duplicate block %q (field=%q kind=%q)", s.key, s.field, s.kind)
	}
	bw.blockIndex[s.key] = BlockDef{
		Field:    s.field,
		Kind:     s.kind,
		Offset:   s.offset,
		Size:     *bw.off - s.offset,
		Checksum: sum,
	}
	return nil
}

func (bw *segmentBlockWriter) alignTo8() error {
	pad := (8 - int(*bw.off%8)) % 8
	if pad == 0 {
		return nil
	}
	var zero [8]byte
	return bw.writeBytes(zero[:pad])
}

func (bw *segmentBlockWriter) beginChecksum() {
	bw.curChecksum = sha256.New()
}

func (bw *segmentBlockWriter) finishChecksum() string {
	if bw.curChecksum == nil {
		return ""
	}
	sum := checksumPrefix + hex.EncodeToString(bw.curChecksum.Sum(nil))
	bw.curChecksum = nil
	return sum
}

func (bw *segmentBlockWriter) writeBytes(b []byte) error {
	n, err := bw.w.Write(b)
	*bw.off += uint64(n)
	if bw.curChecksum != nil && n > 0 {
		bw.curChecksum.Write(b[:n])
	}
	if err != nil {
		return err
	}
	if n != len(b) {
		return fmt.Errorf("short write: wrote %d of %d bytes", n, len(b))
	}
	return nil
}
