package main

import (
	"testing"

	"github.com/flashproxy/flashproxy-status/internal/ledger"
)

// verifyStored checks every stored ledger entry against the rows at its seq and the
// chain, like cmd/verify: missing seqs are allowed, wrong rows are not.
func verifyStored(t *testing.T, s *fakeStore, from, to uint64) (entries int) {
	t.Helper()
	prev := ledger.GenesisHash
	for seq := from; seq <= to; seq++ {
		for _, e := range s.ledger {
			if e.Seq != seq {
				continue
			}
			canon := []string{}
			for _, rs := range s.probes {
				for _, r := range rs {
					if r.Seq == seq {
						canon = append(canon, r.Canonical())
					}
				}
			}
			if err := ledger.VerifyEntry(e, canon, prev); err != nil {
				t.Fatal(err)
			}
			prev = e.EntryHash
			entries++
		}
	}
	return entries
}

// IT-311: the server stops during the insert, keeps the token and loses the rows. The
// retry is acked as a duplicate.
func TestLostBatchIsSentAgain(t *testing.T) {
	s := newFakeStore()
	b := testBatcher(s, 0)
	addAll(b, probes(0, 3))
	b.flushOnce()
	s.probeFaults = []fault{failLost}
	addAll(b, probes(3, 3))
	for i := 0; i < 3; i++ {
		b.flushOnce()
	}
	addAll(b, probes(6, 3))
	b.flushOnce()
	if _, ok := s.ledger["v1:2:ledger"]; ok || seqOf(b.chain) != 4 || b.pending() != 0 {
		t.Fatalf("head %d, pending %d, entry at the lost seq: %v", seqOf(b.chain), b.pending(), ok)
	}
	if got := s.probes["v1:3"]; len(got) != 3 || got[0].TotalMS != 3 {
		t.Fatalf("lost rows not stored at seq 3: %+v", got)
	}
	if n := verifyStored(t, s, 1, 4); n != 3 {
		t.Fatalf("entries %d", n)
	}
}

// A killed worker's insert lands at the first seq of the new one, which is then acked as
// a duplicate on its first attempt.
func TestFirstBatchAfterStartIsConfirmed(t *testing.T) {
	s := newFakeStore()
	old := probes(100, 2)
	for i := range old {
		old[i].Stream, old[i].Seq = "v1", 1
	}
	s.probes["v1:1"] = old
	b := testBatcher(s, 0)
	addAll(b, probes(0, 3))
	b.flushOnce()
	b.flushOnce()
	if _, ok := s.ledger["v1:1:ledger"]; ok || seqOf(b.chain) != 2 {
		t.Fatalf("head %d, entry for foreign rows: %v", seqOf(b.chain), ok)
	}
	verifyStored(t, s, 1, 2)
}

// Tokens are per partition: a killed worker's late rows of the last month and the new
// batch are both stored at one seq. Older rows there must not go unnoticed.
func TestOlderForeignRowsAreNoticed(t *testing.T) {
	s := newFakeStore()
	old := probes(-86400*40, 2)
	for i := range old {
		old[i].Stream, old[i].Seq = "v1", 1
	}
	s.probes["v1:1 of the last month"] = old
	b := testBatcher(s, 0)
	addAll(b, probes(0, 3))
	b.flushOnce()
	b.flushOnce()
	if _, ok := s.ledger["v1:1:ledger"]; ok || seqOf(b.chain) != 2 {
		t.Fatalf("head %d, entry at the shared seq: %v", seqOf(b.chain), ok)
	}
	verifyStored(t, s, 1, 2)
}

func TestConfirmOnlyWhenDoubtful(t *testing.T) {
	s := newFakeStore()
	b := testBatcher(s, 0)
	for i := 0; i < 5; i++ {
		addAll(b, probes(i, 1))
		b.flushOnce()
	}
	if s.reads != 1 { // the first batch after the start
		t.Fatalf("%d reads", s.reads)
	}
	s.probeFaults, s.readFaults = []fault{failAfter}, []fault{failBefore}
	addAll(b, probes(5, 1))
	for i := 0; i < 3; i++ {
		b.flushOnce()
	}
	// retry, read fails, read again; the rows insert is not repeated and nothing moves
	if s.reads != 3 || len(s.probeCalls) != 7 || seqOf(b.chain) != 6 {
		t.Fatalf("reads %d, inserts %d, head %d", s.reads, len(s.probeCalls), seqOf(b.chain))
	}
	walkChain(t, s, "v1")
}

// Rows that can never be confirmed must not be copied to a new seq for ever.
func TestUnconfirmableBatchMovesOnce(t *testing.T) {
	s := newFakeStore()
	s.probeFaults = []fault{failLost, ok, failLost, ok} // lost at seq 1, then at seq 2
	b := testBatcher(s, 0)
	addAll(b, probes(0, 2))
	for i := 0; i < 10; i++ {
		b.flushOnce()
	}
	if e := s.ledger["v1:2:ledger"]; len(s.probeCalls) != 4 || e.RowCount != 2 {
		t.Fatalf("inserts %d, entry at seq 2: %+v", len(s.probeCalls), e)
	}
	if len(s.probes) != 2 || seqOf(b.chain) != 2 || b.pending() != 0 {
		t.Fatalf("seqs used %d, head %d, pending %d", len(s.probes), seqOf(b.chain), b.pending())
	}
}
