package core

// SliceIterator wraps an in-memory sorted slice of EntryIDs.
type SliceIterator struct {
	cursor int
	EIDs   []EntryID
}

func NewSliceIterator(eids []EntryID) *SliceIterator {
	return &SliceIterator{
		cursor: 0,
		EIDs:   eids,
	}
}

func (s *SliceIterator) Current() EntryID {
	if s.cursor >= len(s.EIDs) {
		return EndEntryID
	}
	return s.EIDs[s.cursor]
}

func (s *SliceIterator) SkipTo(target EntryID) EntryID {
	n := len(s.EIDs)
	if s.cursor >= n {
		return EndEntryID
	}
	// Galloping search: exponential probe to locate a narrow search window,
	// then binary search within that window. Collapses to a single check
	// for sequential advances (the dominant pattern in matchConjunctions).
	lo := s.cursor
	if s.EIDs[lo] >= target {
		return s.EIDs[lo]
	}
	lo++
	hi := lo
	step := 1
	for hi < n && s.EIDs[hi] < target {
		lo = hi + 1
		step *= 2
		hi = s.cursor + step
	}
	if hi >= n {
		hi = n - 1
	}
	for lo <= hi {
		mid := lo + (hi-lo)/2
		if s.EIDs[mid] < target {
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	s.cursor = lo
	return s.Current()
}

func (s *SliceIterator) ReachEnd() bool {
	return s.cursor >= len(s.EIDs)
}

// FieldCursor maintains a min-heap of PostingIterators ordered by Current() EntryID.
// The minimum EntryID is always at index 0. Typed heap operations avoid container/heap
// interface dispatch, and single-iterator cursors bypass the heap entirely.
type FieldCursor struct {
	Iters []PostingIterator
}

func NewFieldCursor(iters ...PostingIterator) FieldCursor {
	fc := FieldCursor{Iters: make([]PostingIterator, 0, len(iters))}
	for _, it := range iters {
		if it != nil && !it.Current().IsEnd() {
			fc.Iters = append(fc.Iters, it)
		}
	}
	fc.heapify()
	return fc
}

// Reset reinitializes the cursor from iters, reusing the existing backing array.
func (f *FieldCursor) Reset(iters ...PostingIterator) {
	if cap(f.Iters) < len(iters) {
		f.Iters = make([]PostingIterator, 0, len(iters))
	}
	f.Iters = f.Iters[:0]
	for _, it := range iters {
		if it != nil && !it.Current().IsEnd() {
			f.Iters = append(f.Iters, it)
		}
	}
	f.heapify()
}

func (f *FieldCursor) heapify() {
	n := len(f.Iters)
	if n <= 1 {
		return
	}
	for i := n/2 - 1; i >= 0; i-- {
		f.siftDown(i)
	}
}

func (f *FieldCursor) siftDown(i int) {
	iters := f.Iters
	n := len(iters)
	for {
		child := 2*i + 1
		if child >= n {
			return
		}
		if child+1 < n && iters[child+1].Current() < iters[child].Current() {
			child++
		}
		if iters[i].Current() <= iters[child].Current() {
			return
		}
		iters[i], iters[child] = iters[child], iters[i]
		i = child
	}
}

// Current returns the smallest current EntryID, or EndEntryID when exhausted.
func (f *FieldCursor) Current() EntryID {
	if len(f.Iters) == 0 {
		return EndEntryID
	}
	return f.Iters[0].Current()
}

func (f *FieldCursor) SkipTo(id EntryID) EntryID {
	n := len(f.Iters)
	if n == 0 {
		return EndEntryID
	}
	if n == 1 {
		it := f.Iters[0]
		cur := it.Current()
		if cur >= id {
			return cur
		}
		next := it.SkipTo(id)
		if next.IsEnd() {
			f.Iters[0] = nil
			f.Iters = f.Iters[:0]
			return EndEntryID
		}
		return next
	}
	for len(f.Iters) > 0 {
		cur := f.Iters[0].Current()
		if cur >= id {
			return cur
		}
		next := f.Iters[0].SkipTo(id)
		if next.IsEnd() {
			last := len(f.Iters) - 1
			f.Iters[0] = f.Iters[last]
			f.Iters[last] = nil
			f.Iters = f.Iters[:last]
			if last > 1 {
				f.siftDown(0)
			}
			continue
		}
		f.siftDown(0)
	}
	return EndEntryID
}

// ReachEnd reports whether all iterators in this cursor have exhausted.
// Exhausted iterators are evicted on NewFieldCursor/Reset/SkipTo, so len==0 is exact.
func (f *FieldCursor) ReachEnd() bool {
	return len(f.Iters) == 0
}

func (f *FieldCursor) DumpInfo() []string {
	var res []string
	for _, it := range f.Iters {
		if it == nil || it.Current().IsEnd() {
			continue
		}
		res = append(res, it.Current().DocString())
	}
	return res
}

// FieldCursors is a wrapper over []FieldCursor ordered by current EntryID.
// It uses insertion sort because matchConjunctions leaves the slice almost sorted.
type FieldCursors struct {
	items []FieldCursor
}

func NewFieldCursors(cap int) *FieldCursors {
	return &FieldCursors{items: make([]FieldCursor, 0, cap)}
}

// Reset returns the cursor set to an empty state, preserving and possibly
// growing the backing array.
func (fcs *FieldCursors) Reset(capacity int) {
	if capacity > cap(fcs.items) {
		fcs.items = make([]FieldCursor, 0, capacity)
		return
	}
	fcs.items = fcs.items[:0]
}

func (fcs *FieldCursors) Len() int { return len(fcs.items) }

func (fcs *FieldCursors) Append(fc FieldCursor) {
	fcs.items = append(fcs.items, fc)
}

// AppendCursor appends a cursor built from iters, reusing retired cursor slots.
func (fcs *FieldCursors) AppendCursor(iters ...PostingIterator) {
	if len(fcs.items) < cap(fcs.items) {
		idx := len(fcs.items)
		fcs.items = fcs.items[:idx+1]
		fcs.items[idx].Reset(iters...)
		return
	}
	fcs.items = append(fcs.items, NewFieldCursor(iters...))
}

// ClearRecycled clears every slot up to capacity so a pooled cursor set never
// pins iterators or backing mmap views from a previous query.
func (fcs *FieldCursors) ClearRecycled() {
	full := fcs.items[:cap(fcs.items)]
	for i := range full {
		clear(full[i].Iters[:cap(full[i].Iters)])
		full[i].Iters = full[i].Iters[:0]
	}
	fcs.items = fcs.items[:0]
}

func (fcs *FieldCursors) Sort() {
	for i := 1; i < len(fcs.items); i++ {
		item := fcs.items[i]
		key := item.Current()
		j := i - 1
		for j >= 0 && fcs.items[j].Current() > key {
			fcs.items[j+1] = fcs.items[j]
			j--
		}
		fcs.items[j+1] = item
	}
}

// Peek returns the smallest EntryID among all FieldCursors.
func (fcs *FieldCursors) Peek() EntryID {
	if len(fcs.items) == 0 {
		return EndEntryID
	}
	return fcs.items[0].Current()
}

// PeekAt returns the k-th smallest EntryID (0-indexed).
func (fcs *FieldCursors) PeekAt(k int) EntryID {
	if k < 0 || k >= len(fcs.items) {
		return EndEntryID
	}
	return fcs.items[k].Current()
}

// AdvanceFirst advances the first k elements past nextID, then re-sorts.
func (fcs *FieldCursors) AdvanceFirst(k int, nextID EntryID) {
	if k <= 0 || len(fcs.items) == 0 {
		return
	}
	if k > len(fcs.items) {
		k = len(fcs.items)
	}
	for i := 0; i < k; i++ {
		fcs.items[i].SkipTo(nextID)
	}
	fcs.Sort()
}

// AdvanceAllBelow advances every cursor whose current EntryID is strictly less
// than nextID, then performs a single Sort. This avoids the double-sort on
// Exclude short-circuit and doc-level skips.
func (fcs *FieldCursors) AdvanceAllBelow(nextID EntryID) {
	for i := range fcs.items {
		if fcs.items[i].Current() < nextID {
			fcs.items[i].SkipTo(nextID)
		}
	}
	fcs.Sort()
}

// ShortCircuitAfter conditionally advances all elements after the first k
// whose current EntryID is less than nextID, then re-sorts.
func (fcs *FieldCursors) ShortCircuitAfter(k int, nextID EntryID) {
	n := len(fcs.items)
	if k >= n {
		return
	}
	for i := k; i < n; i++ {
		if fcs.items[i].Current() < nextID {
			fcs.items[i].SkipTo(nextID)
		}
	}
	fcs.Sort()
}

// RemoveExhausted removes exhausted cursors from the end of the list.
// Call Sort() before RemoveExhausted().
func (fcs *FieldCursors) RemoveExhausted() {
	for fcs.Len() > 0 {
		last := fcs.Len() - 1
		if fcs.items[last].ReachEnd() {
			fcs.items = fcs.items[:last]
		} else {
			break
		}
	}
}
