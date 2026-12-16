package main

import (
	"context"
	"fmt"
	"math"
	"sort"

	"github.com/flashproxy/flashproxy-status/internal/ledger"
)

// fetchFunc returns one page of seq-ordered items with from <= seq <= to: at most
// limit items, plus every further item that shares the seq of the limit-th one
// (ClickHouse `ORDER BY seq LIMIT n WITH TIES`). A batch's rows share one seq, so a
// page never ends in the middle of a batch, and one seq with more rows than limit
// comes back whole in a single (oversized) page instead of being truncated.
type fetchFunc[T any] func(ctx context.Context, from, to uint64, limit int) ([]T, error)

// boundFunc gives the upper seq bound of the page that starts at from, and whether
// that bound is the end of the source (final). A narrow bound lets the server skip
// everything above it (probe_raw's seq index, migration 006) instead of sorting the
// rest of the stream for every page. It only narrows each query: the pager still
// reads every seq from 0 up to the final bound, so a bound computed from untrusted
// data (the ledger's row counts) can change the number of pages, never the rows read.
type boundFunc func(from uint64) (to uint64, final bool)

// unbounded reads up to the end of the source in every page.
func unbounded(uint64) (uint64, bool) { return math.MaxUint64, true }

// pager walks a seq-ordered source in whole-seq pages and checks that every page
// is consistent with the contract above. Any violation is an error: the verifier
// fails closed rather than verify against a partial or reordered read.
type pager[T any] struct {
	fetch fetchFunc[T]
	bound boundFunc
	seqOf func(T) uint64
	limit int
	from  uint64
	done  bool
}

func newPager[T any](fetch fetchFunc[T], bound boundFunc, seqOf func(T) uint64, limit int) *pager[T] {
	if bound == nil {
		bound = unbounded
	}
	return &pager[T]{fetch: fetch, bound: bound, seqOf: seqOf, limit: limit}
}

// next returns the next non-empty page, or nil once the source is exhausted.
func (p *pager[T]) next(ctx context.Context) ([]T, error) {
	for !p.done {
		to, final := p.bound(p.from)
		if to < p.from { // nothing left below the bound
			if final {
				p.done = true
				return nil, nil
			}
			return nil, fmt.Errorf("page bound %d below from %d", to, p.from)
		}
		page, err := p.fetch(ctx, p.from, to, p.limit)
		if err != nil {
			return nil, fmt.Errorf("read page from seq %d: %w", p.from, err)
		}
		prev := p.from
		for i, it := range page {
			s := p.seqOf(it)
			if s < prev {
				return nil, fmt.Errorf("page from seq %d is not seq-ordered (seq %d after %d at row %d)", p.from, s, prev, i)
			}
			if s > to {
				return nil, fmt.Errorf("page from seq %d holds seq %d past its bound %d", p.from, s, to)
			}
			if i >= p.limit && s != p.seqOf(page[p.limit-1]) {
				return nil, fmt.Errorf("page from seq %d has %d rows (limit %d) but row %d has seq %d, not the tied seq %d",
					p.from, len(page), p.limit, i, s, p.seqOf(page[p.limit-1]))
			}
			prev = s
		}
		// Fewer than limit rows: nothing else at or below the bound remains.
		// Otherwise the page ended on a whole seq and the next one starts after it.
		reached := to
		if len(page) >= p.limit {
			reached = p.seqOf(page[len(page)-1])
		}
		if reached == math.MaxUint64 || (final && reached >= to) {
			p.done = true
		} else {
			p.from = reached + 1
		}
		if len(page) > 0 {
			return page, nil
		}
	}
	return nil, nil
}

// seqRow is one canonical row tagged with its batch seq.
type seqRow struct {
	Seq   uint64
	Canon string
}

// rowCursor serves a stream's canonical rows batch by batch for ledger entries
// visited in ascending seq order, holding only the current page in memory.
type rowCursor struct {
	p      *pager[seqRow]
	buf    map[uint64][]string
	bufMax uint64
	have   bool
}

func newRowCursor(fetch fetchFunc[seqRow], bound boundFunc, limit int) *rowCursor {
	return &rowCursor{p: newPager(fetch, bound, func(r seqRow) uint64 { return r.Seq }, limit)}
}

// ledgerBound bounds each row page by the ledger: the page starting at from ends
// at the seq where the recorded row counts of entries >= from first reach limit
// (at least one entry), or at the head. entries are seq-ascending.
func ledgerBound(entries []ledger.Entry, limit int) boundFunc {
	var head uint64
	if len(entries) > 0 {
		head = entries[len(entries)-1].Seq
	}
	return func(from uint64) (uint64, bool) {
		i := sort.Search(len(entries), func(i int) bool { return entries[i].Seq >= from })
		sum := 0
		for ; i < len(entries); i++ {
			sum += int(entries[i].RowCount)
			if sum >= limit {
				break
			}
		}
		if i >= len(entries)-1 {
			return head, true
		}
		return entries[i].Seq, false
	}
}

// rowsFor returns the rows stored under seq (ok=false if none). seq must not
// decrease between calls. Pages that lie wholly below seq hold rows with no ledger
// entry; they are skipped, exactly as the single-query verifier ignored them.
func (c *rowCursor) rowsFor(ctx context.Context, seq uint64) ([]string, bool, error) {
	for !(c.have && seq <= c.bufMax) && !c.p.done {
		page, err := c.p.next(ctx)
		if err != nil {
			return nil, false, err
		}
		if len(page) == 0 {
			break
		}
		c.buf = make(map[uint64][]string)
		for _, r := range page {
			c.buf[r.Seq] = append(c.buf[r.Seq], r.Canon)
		}
		c.bufMax = page[len(page)-1].Seq
		c.have = true
	}
	r, ok := c.buf[seq]
	return r, ok, nil
}
