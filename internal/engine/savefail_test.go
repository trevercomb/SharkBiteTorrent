package engine

import (
	"bytes"
	"errors"
	"math/rand"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
	_ "unsafe" // for go:linkname

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"golang.org/x/time/rate"
)

const savePieces, savePieceLen = 32, 64 << 10

// How often the library checks its lists of pieces against each other (and
// panics if they differ): on the 1st, 2nd, 4th, 8th... chance since the
// program started. A test starts the count again to have it checked now.
//
//go:linkname libraryChecks github.com/anacrolix/torrent/internal/amortize.global
var libraryChecks struct {
	chances atomic.Int64
	done    atomic.Int32
}

func checkNow() { libraryChecks.chances.Store(0); libraryChecks.done.Store(0) }

// loopbackClient is a library client that only this computer can reach. down
// limits its downloads (nil: no limit).
func loopbackClient(t *testing.T, dir string, down *rate.Limiter) *torrent.Client {
	t.Helper()
	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir, cfg.Seed = dir, true
	cfg.NoDHT, cfg.DisableUTP, cfg.DisableTrackers, cfg.DisableIPv6 = true, true, true, true
	cfg.DisableWebtorrent, cfg.DisableWebseeds, cfg.NoDefaultPortForwarding = true, true, true
	cfg.LocalServiceDiscovery = nil
	if down != nil {
		cfg.DownloadRateLimiter = down
	}
	cfg.SetListenAddr("127.0.0.1:0")
	cl, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cl.Close() })
	return cl
}

// saveTest is a download from a seeder on this computer, onto a drive whose
// writes fail when fail says so (given where in the file they start).
type saveTest struct {
	e       *Engine
	en      *entry
	seeder  *torrent.Client
	data    []byte
	refused atomic.Int64 // writes that failed
}

func newSaveTest(t *testing.T, down *rate.Limiter, fail func(s *saveTest, off int64) bool) *saveTest {
	t.Helper()
	oldSync := syncEvery
	syncEvery = 50 * time.Millisecond
	t.Cleanup(func() { syncEvery = oldSync })
	s := &saveTest{data: make([]byte, savePieces*savePieceLen)}
	rand.New(rand.NewSource(1)).Read(s.data)
	from := t.TempDir()
	if err := os.WriteFile(filepath.Join(from, "f.bin"), s.data, 0o600); err != nil {
		t.Fatal(err)
	}
	info := metainfo.Info{PieceLength: savePieceLen}
	if err := info.BuildFromFilePath(filepath.Join(from, "f.bin")); err != nil {
		t.Fatal(err)
	}
	ib, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	add := func(cl *torrent.Client, st storage.ClientImpl) *torrent.Torrent {
		spec := &torrent.TorrentSpec{}
		spec.InfoHash, spec.InfoBytes, spec.Storage = metainfo.HashBytes(ib), ib, st
		tt, _, err := cl.AddTorrentSpec(spec)
		if err != nil {
			t.Fatal(err)
		}
		<-tt.GotInfo()
		return tt
	}
	s.seeder = loopbackClient(t, from, nil)
	add(s.seeder, nil).VerifyData()

	pc, err := storage.NewBoltPieceCompletion(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	st := newFileStore(t.TempDir(), pc, "", false)
	cl := loopbackClient(t, t.TempDir(), down)
	s.e = &Engine{cl: cl}
	s.en = &entry{t: add(cl, st), storage: st, inspected: true}
	s.e.watchWrites(s.en)
	st.ft.mu.Lock()
	st.ft.write = func(f *os.File, b []byte, off int64) (int, error) {
		if fail(s, off) {
			s.refused.Add(1)
			return 0, errors.New("no space left on the drive")
		}
		return f.WriteAt(b, off)
	}
	st.ft.mu.Unlock()
	s.e.applyPriorities(s.en)
	s.en.t.AddClientPeer(s.seeder)
	return s
}

func (s *saveTest) stopped() error {
	s.e.mu.Lock()
	defer s.e.mu.Unlock()
	if !s.en.paused {
		return nil
	}
	return s.en.writeErr
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting: %s", what)
		}
	}
}

// finished waits until every piece is on the drive and recorded, and checks
// the file.
func (s *saveTest) finished(t *testing.T) {
	t.Helper()
	pc := s.en.storage.pc
	waitUntil(t, "every piece recorded", func() bool {
		for i := range savePieces {
			if c, _ := pc.Get(metainfo.PieceKey{InfoHash: s.en.t.InfoHash(), Index: i}); !c.Ok || !c.Complete {
				return false
			}
		}
		return true
	})
	got, err := os.ReadFile(filepath.Join(s.en.storage.dir, "f.bin"))
	if err != nil || !bytes.Equal(got, s.data) {
		t.Fatalf("the file differs (%d bytes, %v)", len(got), err)
	}
}

// A drive that refuses a piece briefly: it's downloaded again and saved,
// without stopping.
func TestSaveFailsBriefly(t *testing.T) {
	s := newSaveTest(t, nil, func(s *saveTest, off int64) bool {
		return off < savePieceLen && s.refused.Load() < maxSaveTries-1
	})
	s.finished(t)
	if err := s.stopped(); err != nil {
		t.Errorf("stopped: %v", err)
	}
}

// A drive that never takes one piece, while others are saved: with torrent
// v1.66 it was downloaded again and again (370 times the file in 8 s) until
// something stopped it. Resume tries again.
func TestSaveKeepsFailing(t *testing.T) {
	var fixed atomic.Bool
	testStops(t, &fixed, func(_ *saveTest, off int64) bool { return off < savePieceLen && !fixed.Load() })
}

// A full drive: every piece fails.
func TestSaveDriveFull(t *testing.T) {
	var fixed atomic.Bool
	testStops(t, &fixed, func(*saveTest, int64) bool { return !fixed.Load() })
}

func testStops(t *testing.T, fixed *atomic.Bool, fail func(*saveTest, int64) bool) {
	s := newSaveTest(t, nil, fail)
	waitUntil(t, "the torrent to stop", func() bool { return s.stopped() != nil })
	// What was on its way may still arrive; then nothing more does.
	read := func() int64 { st := s.en.t.Stats(); return st.BytesReadData.Int64() }
	time.Sleep(500 * time.Millisecond)
	before := read()
	time.Sleep(time.Second)
	if after := read(); after != before {
		t.Errorf("still downloading after it stopped: %d bytes, then %d", before, after)
	}
	if n := int64(len(s.data)); before > 3*n {
		t.Errorf("downloaded %d bytes of a %d-byte file before stopping", before, n)
	}
	if s.en.t.PieceState(0).Complete {
		t.Error("piece 0 counts as complete, though it was never written")
	}

	fixed.Store(true)
	s.e.mu.Lock()
	checkNow() // pieces failed while it was stopped: Resume must not trip over them
	s.e.resumeLocked(s.en)
	if libraryChecks.done.Load() == 0 {
		t.Error("the library didn't check its lists: has its amortize package changed?")
	}
	s.e.mu.Unlock()
	s.en.t.AddClientPeer(s.seeder)
	s.finished(t)
	if err := s.stopped(); err != nil {
		t.Errorf("stopped again after Resume: %v", err)
	}
}

// Pausing while pieces are being checked, and resuming, over and over: the app
// crashed on Resume (see allowDownloadLocked).
func TestResumeAfterChecks(t *testing.T) {
	// Slowly, so pieces are on their way at every pause.
	s := newSaveTest(t, rate.NewLimiter(1<<20, 128<<10), func(*saveTest, int64) bool { return false })
	pauses := 0
	for ; pauses < 100 && s.en.t.BytesCompleted() < s.en.t.Length(); pauses++ {
		s.e.mu.Lock()
		s.en.paused = true
		s.en.t.DisallowDataDownload()
		s.e.mu.Unlock()
		for i := 0; i < savePieces; i += 5 {
			go s.en.t.Piece(i).VerifyData()
		}
		time.Sleep(10 * time.Millisecond)
		s.e.mu.Lock()
		checkNow()
		s.e.resumeLocked(s.en)
		s.e.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
	if pauses < 5 {
		t.Errorf("only %d pauses before it finished", pauses)
	}
	s.en.t.AddClientPeer(s.seeder)
	s.finished(t)
}

// When markFailed gives up.
func TestMarkFailedGivesUp(t *testing.T) {
	gaveUp := false
	s := &fileStore{onMarkFailed: func(_ int, _ error, g bool) { gaveUp = g }}
	fail := func(idx int) bool { s.markFailed(idx, errors.New("x")); return gaveUp }
	// The same piece, with others saved in between.
	for i := 1; i <= maxSaveTries; i++ {
		if got := fail(7); got != (i == maxSaveTries) {
			t.Errorf("piece 7, failure %d: give up = %v", i, got)
		}
		s.markSaved([]int{1, 2})
	}
	s.markSaved([]int{7}) // saved after all: it starts over
	if fail(7) {
		t.Error("gave up on the first failure after a save")
	}
	// Different pieces, none saved.
	s.retrySaves()
	for i := 1; i <= maxFailsInRow; i++ {
		if got := fail(100 + i); got != (i == maxFailsInRow) {
			t.Errorf("failure %d in a row: give up = %v", i, got)
		}
	}
	s.retrySaves()
	if fail(101) {
		t.Error("gave up on the first failure after Resume")
	}
}
