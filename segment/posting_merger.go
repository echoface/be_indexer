package segment

import (
	"bufio"
	"bytes"
	"container/heap"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/echoface/be_indexer/v2/core"
)

const spillIOBufferSize = 64 * 1024

// PostingGroup is a sorted-output unit produced by SortedPostingMerger: one
// opaque key plus every EntryID accumulated under it.
type PostingGroup struct {
	Key     []byte
	Entries []core.EntryID
}

// SortedPostingMerger groups EntryIDs by an opaque byte key, then emits the
// groups in ascending key order via a k-way merge. When accumulated payload
// bytes (keys + EntryIDs + per-group overhead) exceed maxBytes, it spills
// sorted runs to tmpDir using buffered I/O, bounding peak memory even for
// hot low-cardinality keys.
type SortedPostingMerger struct {
	pending       map[string]int
	groups        []PostingGroup
	maxBytes      int64
	bufferedBytes int64
	tmpDir        string
	runFiles      []string
	encoding      PostingEncoding
}

const perGroupOverheadBytes = 64

// NewSortedPostingMerger creates a merger that spills to tmpDir when in-memory
// buffered payload reaches maxBytes; maxBytes <= 0 disables spilling (memory-only).
func NewSortedPostingMerger(maxBytes int64, tmpDir string) *SortedPostingMerger {
	return &SortedPostingMerger{
		pending:  make(map[string]int),
		maxBytes: maxBytes,
		tmpDir:   tmpDir,
	}
}

// NewSortedPostingMergerFromEnv creates a merger configured from BuilderEnv,
// honoring MaxBufferBytes, TmpDir, and PostingEncoding.
func NewSortedPostingMergerFromEnv(env BuilderEnv) *SortedPostingMerger {
	return &SortedPostingMerger{
		pending:  make(map[string]int),
		maxBytes: env.MaxBufferBytes,
		tmpDir:   env.TmpDir,
		encoding: env.PostingEncoding,
	}
}

// SetPostingEncoding configures the posting list encoding used by WritePostings.
func (c *SortedPostingMerger) SetPostingEncoding(enc PostingEncoding) {
	c.encoding = enc
}

func (c *SortedPostingMerger) Add(key []byte, entries []core.EntryID) error {
	ks := string(key)
	idx, ok := c.pending[ks]
	if ok {
		c.groups[idx].Entries = append(c.groups[idx].Entries, entries...)
		c.bufferedBytes += int64(len(entries)) * 8
	} else {
		rec := PostingGroup{Key: make([]byte, len(key)), Entries: make([]core.EntryID, len(entries))}
		copy(rec.Key, key)
		copy(rec.Entries, entries)
		c.pending[ks] = len(c.groups)
		c.groups = append(c.groups, rec)
		c.bufferedBytes += int64(len(key)) + int64(len(entries))*8 + perGroupOverheadBytes
	}
	if c.maxBytes > 0 && c.bufferedBytes >= c.maxBytes {
		return c.flushRun()
	}
	return nil
}

func (c *SortedPostingMerger) flushRun() error {
	if len(c.groups) == 0 {
		return nil
	}
	sort.Slice(c.groups, func(i, j int) bool {
		return bytes.Compare(c.groups[i].Key, c.groups[j].Key) < 0
	})
	if c.tmpDir == "" {
		return nil
	}
	if err := os.MkdirAll(c.tmpDir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(c.tmpDir, "kpc-run-*.bin")
	if err != nil {
		return err
	}
	name := f.Name()
	bw := bufio.NewWriterSize(f, spillIOBufferSize)
	var scratch []byte
	for _, rec := range c.groups {
		scratch, err = writeKeyedRunRecord(bw, rec, scratch)
		if err != nil {
			_ = f.Close()
			_ = os.Remove(name)
			return err
		}
	}
	if err := bw.Flush(); err != nil {
		_ = f.Close()
		_ = os.Remove(name)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(name)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	c.runFiles = append(c.runFiles, name)
	c.pending = make(map[string]int)
	c.groups = c.groups[:0]
	c.bufferedBytes = 0
	return nil
}

const maxKeyedOpenRuns = 64

// MergeIter is a pull-based cursor over the merger's sorted, key-merged output.
type MergeIter struct {
	memMode bool
	groups  []PostingGroup
	pos     int

	readers  []*keyedRunReader
	h        *keyedRecordHeap
	runFiles []string

	cur PostingGroup
	err error
}

// MergeIter finalizes accumulation and returns a streaming cursor over merged records.
func (c *SortedPostingMerger) MergeIter() (*MergeIter, error) {
	if err := c.flushRun(); err != nil {
		return nil, err
	}
	for len(c.runFiles) > maxKeyedOpenRuns {
		var next []string
		for start := 0; start < len(c.runFiles); start += maxKeyedOpenRuns {
			end := start + maxKeyedOpenRuns
			if end > len(c.runFiles) {
				end = len(c.runFiles)
			}
			merged, err := c.mergeRunBatch(c.runFiles[start:end])
			if err != nil {
				return nil, err
			}
			next = append(next, merged)
			for _, file := range c.runFiles[start:end] {
				_ = os.Remove(file)
			}
		}
		c.runFiles = next
	}

	if len(c.runFiles) == 0 {
		return &MergeIter{memMode: true, groups: c.groups}, nil
	}

	it := &MergeIter{runFiles: c.runFiles}
	c.runFiles = nil
	for _, file := range it.runFiles {
		r, err := openKeyedRunReader(file)
		if err != nil {
			_ = it.Close()
			return nil, err
		}
		it.readers = append(it.readers, r)
	}
	h := &keyedRecordHeap{}
	heap.Init(h)
	for i, r := range it.readers {
		if r.hasNext {
			heap.Push(h, keyedHeapItem{rec: r.rec, reader: i})
		}
		if err := r.Err(); err != nil {
			_ = it.Close()
			return nil, err
		}
	}
	it.h = h
	return it, nil
}

func (it *MergeIter) Next() bool {
	if it.err != nil {
		return false
	}
	if it.memMode {
		if it.pos >= len(it.groups) {
			return false
		}
		it.cur = it.groups[it.pos]
		it.pos++
		return true
	}
	h := it.h
	if h.Len() == 0 {
		return false
	}
	first := heap.Pop(h).(keyedHeapItem)
	merged := first.rec
	nextReader := it.readers[first.reader]
	if nextReader.Next() {
		heap.Push(h, keyedHeapItem{rec: nextReader.rec, reader: first.reader})
	}
	if err := nextReader.Err(); err != nil {
		it.err = err
		return false
	}
	for h.Len() > 0 {
		next := (*h)[0]
		if !bytes.Equal(merged.Key, next.rec.Key) {
			break
		}
		item := heap.Pop(h).(keyedHeapItem)
		merged.Entries = append(merged.Entries, item.rec.Entries...)
		nextReader = it.readers[item.reader]
		if nextReader.Next() {
			heap.Push(h, keyedHeapItem{rec: nextReader.rec, reader: item.reader})
		}
		if err := nextReader.Err(); err != nil {
			it.err = err
			return false
		}
	}
	it.cur = merged
	return true
}

func (it *MergeIter) Record() PostingGroup { return it.cur }
func (it *MergeIter) Err() error           { return it.err }

func (it *MergeIter) Close() error {
	var firstErr error
	for _, r := range it.readers {
		if err := r.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	it.readers = nil
	for _, file := range it.runFiles {
		_ = os.Remove(file)
	}
	it.runFiles = nil
	return firstErr
}

func (c *SortedPostingMerger) Merge() ([]PostingGroup, error) {
	it, err := c.MergeIter()
	if err != nil {
		return nil, err
	}
	defer it.Close()
	if it.memMode {
		return it.groups, nil
	}
	var result []PostingGroup
	for it.Next() {
		result = append(result, it.Record())
	}
	return result, it.Err()
}

func (c *SortedPostingMerger) mergeRunBatch(files []string) (string, error) {
	readers := make([]*keyedRunReader, 0, len(files))
	defer func() {
		for _, r := range readers {
			_ = r.Close()
		}
	}()
	for _, file := range files {
		r, err := openKeyedRunReader(file)
		if err != nil {
			return "", err
		}
		readers = append(readers, r)
	}
	out, err := os.CreateTemp(c.tmpDir, "kpc-merge-*.bin")
	if err != nil {
		return "", err
	}
	outName := out.Name()
	bw := bufio.NewWriterSize(out, spillIOBufferSize)
	if err := c.writeMergedRun(bw, readers); err != nil {
		_ = out.Close()
		_ = os.Remove(outName)
		return "", err
	}
	if err := bw.Flush(); err != nil {
		_ = out.Close()
		_ = os.Remove(outName)
		return "", err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(outName)
		return "", err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(outName)
		return "", err
	}
	return outName, nil
}

func (c *SortedPostingMerger) writeMergedRun(w io.Writer, readers []*keyedRunReader) error {
	h := &keyedRecordHeap{}
	heap.Init(h)
	for i, r := range readers {
		if r.hasNext {
			heap.Push(h, keyedHeapItem{rec: r.rec, reader: i})
		}
		if err := r.Err(); err != nil {
			return err
		}
	}
	var scratch []byte
	for h.Len() > 0 {
		item := heap.Pop(h).(keyedHeapItem)
		var err error
		scratch, err = writeKeyedRunRecord(w, item.rec, scratch)
		if err != nil {
			return err
		}
		nextReader := readers[item.reader]
		if nextReader.Next() {
			heap.Push(h, keyedHeapItem{rec: nextReader.rec, reader: item.reader})
		}
		if err := nextReader.Err(); err != nil {
			return err
		}
	}
	return nil
}

// writeKeyedRunRecord writes one keyed record reusing scratch to avoid per-record allocation.
// Format: [keyLen uint32] [entryCount uint32] [entryID uint64 × entryCount] [key bytes]
func writeKeyedRunRecord(w io.Writer, rec PostingGroup, scratch []byte) ([]byte, error) {
	keyLen, err := checkedU32(len(rec.Key), "spill key length")
	if err != nil {
		return scratch, err
	}
	entryCount, err := checkedU32(len(rec.Entries), "spill entry count")
	if err != nil {
		return scratch, err
	}
	var header [8]byte
	binary.LittleEndian.PutUint32(header[0:4], keyLen)
	binary.LittleEndian.PutUint32(header[4:8], entryCount)
	if _, err := w.Write(header[:]); err != nil {
		return scratch, err
	}
	need := int(entryCount) * 8
	if cap(scratch) < need {
		scratch = make([]byte, need)
	}
	buf := scratch[:need]
	for i, e := range rec.Entries {
		binary.LittleEndian.PutUint64(buf[i*8:], uint64(e))
	}
	if _, err := w.Write(buf); err != nil {
		return scratch, err
	}
	_, werr := w.Write(rec.Key)
	return scratch, werr
}

type keyedRunReader struct {
	f        *os.File
	br       *bufio.Reader
	fileSize int64
	hasNext  bool
	rec      PostingGroup
	err      error
	path     string
	offset   int64
	scratch  []byte
}

func openKeyedRunReader(path string) (*keyedRunReader, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	r := &keyedRunReader{
		f:        f,
		br:       bufio.NewReaderSize(f, spillIOBufferSize),
		fileSize: info.Size(),
		path:     path,
	}
	r.advance()
	if r.err != nil {
		_ = f.Close()
		return nil, r.err
	}
	return r, nil
}

func (r *keyedRunReader) advance() {
	if r.err != nil {
		r.hasNext = false
		return
	}
	var header [8]byte
	n, err := io.ReadFull(r.br, header[:])
	r.offset += int64(n)
	if err != nil {
		if errors.Is(err, io.EOF) {
			if r.offset == 0 {
				r.setErr(errors.New("empty spill run"))
			}
			r.hasNext = false
			return
		}
		r.setErr(err)
		return
	}
	keyLen := binary.LittleEndian.Uint32(header[0:4])
	entryCount := binary.LittleEndian.Uint32(header[4:8])

	// Validate header against the cached immutable file size before allocating.
	need := int64(uint64(entryCount))*8 + int64(keyLen)
	if remain := r.fileSize - r.offset; need > remain {
		r.setErr(fmt.Errorf(
			"corrupt run record header at offset %d: needs %d bytes, only %d remain in %s",
			r.offset-8, need, remain, r.path,
		))
		return
	}

	entryBytesLen := int(entryCount) * 8
	if cap(r.scratch) < entryBytesLen {
		r.scratch = make([]byte, entryBytesLen)
	}
	entryBytes := r.scratch[:entryBytesLen]
	n, err = io.ReadFull(r.br, entryBytes)
	r.offset += int64(n)
	if err != nil {
		r.setErr(err)
		return
	}
	entries := make([]core.EntryID, entryCount)
	for i := range entries {
		entries[i] = core.EntryID(binary.LittleEndian.Uint64(entryBytes[i*8:]))
	}

	key := make([]byte, keyLen)
	n, err = io.ReadFull(r.br, key)
	r.offset += int64(n)
	if err != nil {
		r.setErr(err)
		return
	}

	r.rec.Key = key
	r.rec.Entries = entries
	r.hasNext = true
}

func (r *keyedRunReader) setErr(err error) {
	r.err = fmt.Errorf("read spill run %s at offset %d: %w", r.path, r.offset, err)
	r.hasNext = false
}

func (r *keyedRunReader) Next() bool {
	r.advance()
	return r.hasNext
}

func (r *keyedRunReader) Err() error   { return r.err }
func (r *keyedRunReader) Close() error { return r.f.Close() }

type keyedHeapItem struct {
	rec    PostingGroup
	reader int
}

type keyedRecordHeap []keyedHeapItem

func (h keyedRecordHeap) Len() int            { return len(h) }
func (h keyedRecordHeap) Less(i, j int) bool  { return bytes.Compare(h[i].rec.Key, h[j].rec.Key) < 0 }
func (h keyedRecordHeap) Swap(i, j int)       { h[i], h[j] = h[j], h[i] }
func (h *keyedRecordHeap) Push(x interface{}) { *h = append(*h, x.(keyedHeapItem)) }
func (h *keyedRecordHeap) Pop() interface{} {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}
