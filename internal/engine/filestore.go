package engine

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	g "github.com/anacrolix/generics"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/segments"
	"github.com/anacrolix/torrent/storage"

	"sharkbite/internal/platform"
	"sharkbite/internal/scan"
)

// fileStore is torrent storage tuned for slow or network disks (e.g. a NAS
// share), where anacrolix's default file storage managed ~0.5 MB/s:
//
//   - Files stay open while the torrent is active, instead of an open/close
//     per 16 KiB block (each one a network round trip on SMB).
//   - New files are sparse and pre-sized, so writing past the end doesn't
//     make the filesystem zero-fill the gap first.
//   - Blocks are gathered in memory per piece and written in one go once the
//     piece passes its hash check. On a NAS, 16 KiB random writes ran at
//     ~2 MB/s; piece-sized writes at ~17 MB/s.
//   - Piece completion is persisted (shared database in the app's data
//     folder), so restarts don't re-hash or re-download anything.
//
// Files are written at their final names. Handles are closed and unfinished
// buffers dropped when the torrent is dropped, so files can be deleted after.
//
// The store only writes into and deletes files it created for this torrent
// in this folder (see ownership.go); a torrent whose paths are taken by
// other files is blocked instead.
type fileStore struct {
	// suspect: why data written for this torrent may not have reached the
	// drive intact (its drive went away, a read or write failed), for an
	// automatic Verify before the malware scan; "" if nothing happened.
	suspect  atomic.Pointer[string]
	dir      string // download folder for this torrent
	pc       storage.PieceCompletion
	ownedDir string // ownership records (see ownership.go); "" skips the checks
	adopt    bool   // a torrent saved by an older version: adopt its files if it has no record yet

	mu      sync.Mutex
	own     *ownership    // set by claim; nil without ownedDir
	blocked error         // set if the torrent mustn't write (shown in the list)
	gone    error         // the download folder isn't available (its drive is disconnected); see reclaim
	ih      metainfo.Hash // the torrent's, once it's being opened
	mount   string        // the mount point its record noted (see folderAway)
	// onMarkFailed: set by the engine, called when a finished piece couldn't
	// be saved (see markFailed), with why, and whether to give up.
	onMarkFailed func(idx int, err error, giveUp bool)
	// saveFails counts each piece's failed saves since it was last saved;
	// failsInRow those of all pieces since any was (see markFailed).
	saveFails  map[int]int
	failsInRow int
	ft         *fileTorrent // the torrent's storage, once opened
	removed    bool         // being removed: don't write out buffered pieces on close
}

// dropping tells the store its torrent is being removed, before it's closed.
func (s *fileStore) dropping() {
	s.mu.Lock()
	s.removed = true
	s.mu.Unlock()
}

// files are the torrent's files that it created (none if it's blocked).
// Without ownership records: those that exist, as regular files, at its
// paths.
func (s *fileStore) files() []string {
	s.mu.Lock()
	t, blocked, own := s.ft, s.blocked, s.own
	s.mu.Unlock()
	if t == nil || blocked != nil {
		return nil
	}
	if own != nil {
		return own.files()
	}
	var out []string
	for _, p := range t.paths {
		if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() {
			out = append(out, p)
		}
	}
	return out
}

// folderUnavailable reports why dir can't be used now: it's missing, or
// (Linux) it's on a drive that isn't mounted, whose mount point is an empty
// folder on this computer's own disk.
func folderUnavailable(dir string) error {
	if mp := platform.UnmountedDrive(dir); mp != "" {
		return fmt.Errorf("the download folder %s isn't available: the drive at %s isn't mounted. The torrent continues when it's back", dir, mp)
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return fmt.Errorf("the download folder %s isn't available (is its drive connected?). The torrent continues when it's back", dir)
	}
	return nil
}

// Unavailable reports why the torrent's download folder can't be used, if
// it can't (shown in the list until it's back).
func (s *fileStore) Unavailable() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gone
}

// unavailableNow checks whether the download folder can be used now (see
// folderAway), with the mount point the torrent's record noted.
func (s *fileStore) unavailableNow() error {
	s.mu.Lock()
	mount, ih := s.mount, s.ih
	s.mu.Unlock()
	if err := folderAway(s.dir, mount); err != nil {
		return err
	}
	// A record from before mount points were noted (or never claimed
	// while its drive was there): if every file it lists is missing at
	// once, its drive is more likely away than the files deleted. Claiming
	// it now would note this computer's disk as the drive, download onto
	// it, and then refuse the real files once the drive is back. So it
	// waits for a file to reappear. (Not on Windows, which notes no mount
	// points: a drive that's away there has no folder at all.)
	if mount == "" && s.ownedDir != "" && ih != (metainfo.Hash{}) && mountRoot("/") != "" &&
		allListedMissing(recordPath(s.ownedDir, ih, s.dir), s.dir) {
		return fmt.Errorf("none of the torrent's files are in %s (is its drive connected?). The torrent continues when they're back; if you deleted them, remove the torrent and add it again", s.dir)
	}
	return nil
}

// checkGone notes that the download folder has become unavailable, if it
// has (after a file couldn't be opened, written or found), and reports
// whether.
func (s *fileStore) checkGone() bool {
	err := s.unavailableNow()
	if err == nil {
		return false
	}
	s.mu.Lock()
	if s.gone == nil {
		s.gone = err
	}
	s.mu.Unlock()
	// Over any earlier reason: a write that failed as the drive dropped is
	// recorded first, but "disconnected" says what happened.
	why := "its drive was disconnected"
	s.suspect.Store(&why)
	return true
}

// markSuspect notes why the torrent's data needs checking (the first
// reason wins); Suspect reports it, ClearSuspect forgets it.
func (s *fileStore) markSuspect(why string) { s.suspect.CompareAndSwap(nil, &why) }

func (s *fileStore) Suspect() string {
	if p := s.suspect.Load(); p != nil {
		return *p
	}
	return ""
}

func (s *fileStore) ClearSuspect() { s.suspect.Store(nil) }

// reclaim runs once the download folder is back: the torrent's check
// (claim), skipped while its files couldn't be seen, and then writing
// resumes. A claim that fails blocks the torrent as usual.
func (s *fileStore) reclaim() error {
	s.mu.Lock()
	t, claimed := s.ft, s.own != nil
	s.mu.Unlock()
	var err error
	if t != nil && !claimed && s.Blocked() == nil {
		if err = s.claim(t.ih, t.info, t.paths); err != nil {
			s.block(err)
		}
		t.mu.Lock()
		if !t.closed { // after close, writeFinished reads own and blocked unlocked
			t.own, t.blocked = s.ownership(), err
		}
		t.mu.Unlock()
	}
	if t != nil {
		t.dropHandles() // opened over the old connection: they'd fail every write
	}
	s.mu.Lock()
	s.gone = nil
	s.mu.Unlock()
	return err
}

// ownership is the torrent's record of its files, once claimed.
func (s *fileStore) ownership() *ownership {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.own
}

func newFileStore(dir string, pc storage.PieceCompletion, ownedDir string, adopt bool) *fileStore {
	return &fileStore{dir: dir, pc: pc, ownedDir: ownedDir, adopt: adopt}
}

// Blocked reports why the torrent may not write its files, if it may not.
func (s *fileStore) Blocked() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.blocked
}

func (s *fileStore) block(err error) {
	s.mu.Lock()
	s.blocked = err
	s.mu.Unlock()
}

// torrentPaths returns where each of the torrent's files goes under dir.
// It refuses names that could leave dir, hide among the user's own files
// (a top-level ".ssh" or ".bashrc" in a home folder), name the download
// folder itself ("" or "."), or mean something special to the OS (Windows
// device names like CON, ":" streams, trailing dots and spaces).
func torrentPaths(dir string, info *metainfo.Info) ([]string, error) {
	name := info.BestName()
	if !safeName(name) || strings.HasPrefix(name, ".") {
		return nil, fmt.Errorf("the torrent's name %q isn't safe to use as a file name", name)
	}
	var out []string
	for _, fi := range info.UpvertedFiles() {
		parts := []string{dir, name}
		if info.IsDir() {
			for _, c := range fi.BestPath() {
				if !safeName(c) {
					return nil, fmt.Errorf("the torrent has a file name that isn't safe: %q", strings.Join(fi.BestPath(), "/"))
				}
				parts = append(parts, c)
			}
		}
		p := filepath.Join(parts...)
		if !isSub(dir, p) || p == filepath.Clean(dir) {
			return nil, fmt.Errorf("unsafe file path in torrent: %q", p)
		}
		out = append(out, p)
	}
	return out, nil
}

// safeName reports whether c is usable as one file or folder name.
func safeName(c string) bool {
	return c != "" && c != "." && filepath.IsLocal(c) &&
		!strings.ContainsAny(c, `/\:`) && strings.IndexFunc(c, unicode.IsControl) < 0 &&
		!strings.HasSuffix(c, ".") && !strings.HasSuffix(c, " ")
}

const blockSize = 16 << 10 // BitTorrent's request size; buffers track blocks

// maxBuffered caps memory used by unfinished pieces per torrent. Past it,
// the oldest buffered piece is written to disk early. (A variable for tests.)
var maxBuffered int64 = 256 << 20

func (s *fileStore) OpenTorrent(_ context.Context, info *metainfo.Info, ih metainfo.Hash) (storage.TorrentImpl, error) {
	s.mu.Lock()
	s.ih = ih // for its record, from here on (see unavailableNow)
	s.mu.Unlock()
	ft := &fileTorrent{
		store:   s,
		info:    info,
		pc:      s.pc,
		ih:      ih,
		index:   info.FileSegmentsIndex(),
		handles: map[int]*handlePool{},
		bufs:    map[int]*pieceBuf{},
		busy:    map[int]int{},
		lent:    map[*os.File]bool{},
		stale:   map[*os.File]bool{},
	}
	paths, err := torrentPaths(s.dir, info)
	if err == nil {
		if s.ownedDir != "" {
			s.mu.Lock()
			s.mount = recordedMount(recordPath(s.ownedDir, ih, s.dir))
			s.mu.Unlock()
		}
		if gone := s.unavailableNow(); gone != nil {
			// Claimed once it's back (see reclaim): its files, and so its
			// ownership record, can't be checked now.
			s.mu.Lock()
			s.gone = gone
			s.mu.Unlock()
		} else {
			err = s.claim(ih, info, paths)
		}
	}
	if err != nil {
		// Blocked: no file is opened (see acquire), and the engine stops
		// the torrent and shows why.
		s.block(err)
		ft.blocked = err
		paths = make([]string, len(info.UpvertedFiles()))
	}
	ft.paths = paths
	s.mu.Lock()
	ft.own = s.own
	s.mu.Unlock()
	for _, fi := range info.UpvertedFiles() {
		ft.lengths = append(ft.lengths, fi.Length)
	}
	ft.freed = sync.NewCond(&ft.mu)
	ft.flushed = sync.NewCond(&ft.mu)
	ft.flushing, ft.flushFailed = map[int][]*pieceBuf{}, map[int]error{}
	ft.write = (*os.File).WriteAt
	s.mu.Lock()
	s.ft = ft
	s.mu.Unlock()
	return storage.TorrentImpl{
		Piece: func(p metainfo.Piece) storage.PieceImpl {
			return &filePiece{t: ft, p: p}
		},
		Close: ft.close,
	}, nil
}

func isSub(base, p string) bool {
	rel, err := filepath.Rel(base, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

type fileTorrent struct {
	store   *fileStore
	info    *metainfo.Info
	pc      storage.PieceCompletion
	ih      metainfo.Hash
	index   segments.Index
	paths   []string
	lengths []int64
	blocked error      // see fileStore.claim; no file is opened if set
	own     *ownership // the store's, fixed once opened; nil without records

	mu            sync.Mutex
	freed         *sync.Cond          // signalled when a handle is released
	handles       map[int]*handlePool // open handles, by file index
	bufs          map[int]*pieceBuf   // unfinished pieces, by piece index
	buffered      int64
	seq           uint64 // allocation order, to evict the oldest buffer
	closed        bool
	inUse         int         // handles handed out and not yet released, plus MarkCompletes running
	closeTimedOut bool        // close stopped waiting for inUse
	busy          map[int]int // handles in use, by file index
	// lent are the handles in use; stale, those of them opened before the
	// download folder went away and came back (dropHandles): closed, not
	// reused, when they're released. By handle: a fresh one opened since
	// mustn't be taken for an old one.
	lent  map[*os.File]bool
	stale map[*os.File]bool
	// failLog, while Verify runs, collects the pieces that failed their
	// check (see MarkNotComplete); nil otherwise.
	failLog map[int]bool
	// readFailed: pieces whose data couldn't be read (an error, not a
	// mismatch) since their last check. Their check fails too, but they
	// aren't damaged: MarkNotComplete keeps their record. Cleared when the
	// piece is completed and when a check starts (see startFailLog), so an
	// old failure (serving a peer while the drive was away) can't excuse a
	// piece that's really damaged.
	readFailed map[int]bool
	// unreadLog, while Verify runs, collects the pieces that couldn't be
	// read (not counted as damaged, and not verified either).
	unreadLog map[int]bool
	// pending: pieces MarkComplete wrote since the last batch, waiting for
	// their files to be synced before they're recorded (see syncPending);
	// syncing: the batch being synced now. Both count as complete (see
	// Completion). syncTimer starts the next batch; syncMu runs one at a time.
	pending, syncing map[int]bool
	syncTimer        *time.Timer
	syncMu           sync.Mutex
	// flushing: buffers pushed out of memory and not yet written, oldest
	// first, by piece index (see WriteAt). They're read from memory until
	// then, and MarkComplete waits for them. flushed is signalled as each is
	// done. flushFailed: pieces with one that couldn't be written, and why;
	// they aren't complete, even if their check passed (from memory, meanwhile).
	flushing    map[int][]*pieceBuf
	flushed     *sync.Cond
	flushFailed map[int]error
	// write writes to an open file: (*os.File).WriteAt, but for tests.
	write func(f *os.File, b []byte, off int64) (int, error)
	// How fast the drive takes data (see bufferCap): bytes written, and the
	// time spent writing and syncing them, since the last estimate; drain is
	// the estimate in bytes a second (0 until there's one).
	ioBytes int64
	ioTime  time.Duration
	drain   float64
}

// The memory backlog follows the drive: about bufferSeconds of what it takes
// in, between minBuffered (or 4 pieces) and maxBuffered. A fixed 256 MB was a
// minute of writing to a Mac's NAS (~5 MB/s against a 20 MB/s download), all
// of it lost when the app was killed (50% back to 16%); on a fast disk it
// stays at maxBuffered. Whatever doesn't fit is written out early (see
// WriteAt), which keeps the download at the drive's pace, and a whole piece
// written that way is checked from the drive after a crash, not lost.
// (Variables for tests.)
var (
	bufferSeconds       = 5.0
	minBuffered   int64 = 32 << 20
)

// bufferCap is the backlog allowed now. Call with t.mu held.
func (t *fileTorrent) bufferCap() int64 {
	if t.drain <= 0 {
		return maxBuffered // not measured yet
	}
	return min(max(int64(t.drain*bufferSeconds), minBuffered, 4*t.info.PieceLength), maxBuffered)
}

// noteIO adds a write (n bytes) or a sync (n = 0) and the time it took.
func (t *fileTorrent) noteIO(n int64, d time.Duration) {
	t.mu.Lock()
	t.ioBytes += n
	t.ioTime += d
	t.mu.Unlock()
}

// updateDrain turns what was written since the last estimate into a new one,
// once there's enough of it (a moving average, so one slow sync doesn't
// shrink the backlog to nothing). Call with t.mu held.
func (t *fileTorrent) updateDrain() {
	if t.ioBytes < 1<<20 || t.ioTime < 200*time.Millisecond {
		return
	}
	sample := float64(t.ioBytes) / t.ioTime.Seconds()
	if t.drain == 0 {
		t.drain = sample
	} else {
		t.drain = 0.7*t.drain + 0.3*sample
	}
	t.ioBytes, t.ioTime = 0, 0
}

// syncEvery is how long a finished piece waits for its batch: the files
// are synced once for all the pieces written meanwhile, instead of once per
// piece. (A variable for tests.)
var syncEvery = time.Second

// pieceBuf holds a piece's blocks until it's complete. have marks which
// blocks were written into it.
type pieceBuf struct {
	data []byte
	have []bool
	seq  uint64
	// dropped: pushed out of memory, then its piece failed its check
	// (MarkNotComplete). Guarded by fileTorrent.mu.
	dropped bool
}

// handlesPerFile is how many handles a file may have open at once. On
// Windows, reads and writes through a single *os.File run one at a time, so
// with one handle every piece write waited for the previous one's network
// round trip to the NAS. Several handles keep several writes in flight.
const handlesPerFile = 8

type handlePool struct {
	idle []*os.File
	open int // handles opened, idle or in use
}

// acquire returns an open handle for file i, waiting if all of the file's
// handles are busy. With create false, a missing file returns
// fs.ErrNotExist instead of being created (reads of data we don't have,
// e.g. skipped files, shouldn't leave empty files behind). A newly created
// file is made sparse and sized to its full length. Call release after use.
func (t *fileTorrent) acquire(i int, create bool) (*os.File, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.blocked != nil {
		return nil, t.blocked
	}
	if err := t.store.Unavailable(); err != nil {
		return nil, err
	}
	for {
		if t.closed {
			return nil, errors.New("torrent storage closed")
		}
		pool := t.handles[i]
		if pool == nil {
			pool = &handlePool{}
			t.handles[i] = pool
		}
		if n := len(pool.idle); n > 0 {
			f := pool.idle[n-1]
			pool.idle = pool.idle[:n-1]
			t.inUse++
			t.busy[i]++
			t.lent[f] = true
			return f, nil
		}
		if pool.open < handlesPerFile {
			f, err := t.openFile(i, create)
			if err != nil {
				if t.store.checkGone() {
					return nil, t.store.Unavailable()
				}
				return nil, err
			}
			pool.open++
			t.inUse++
			t.busy[i]++
			t.lent[f] = true
			return f, nil
		}
		t.freed.Wait()
	}
}

func (t *fileTorrent) release(i int, f *os.File) { t.giveBack(i, f, false) }

// discard gives back a handle that failed a read or write: it's closed, not
// reused. On a network drive a handle can go bad for good (the connection
// dropped and came back) while the folder looks fine; reusing it made every
// write fail ("An unexpected network error occurred"), so the torrent
// downloaded the same pieces over and over without saving them.
func (t *fileTorrent) discard(i int, f *os.File) { t.giveBack(i, f, true) }

func (t *fileTorrent) giveBack(i int, f *os.File, bad bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.inUse--
	if t.busy[i]--; t.busy[i] <= 0 {
		delete(t.busy, i)
	}
	delete(t.lent, f)
	if t.stale[f] {
		delete(t.stale, f)
		bad = true
	}
	if t.closed {
		f.Close()
		t.freed.Broadcast() // waitReleased
		return
	}
	if bad {
		t.store.markSuspect("reading or writing its files failed")
		f.Close()
		t.handles[i].open--
		t.freed.Signal() // a handle can be opened in its place
		return
	}
	t.handles[i].idle = append(t.handles[i].idle, f)
	t.freed.Signal()
}

// dropHandles closes the handles opened before the download folder went
// away (they belong to a connection that no longer exists); those in use
// are closed when they're given back. New ones are opened as needed.
func (t *fileTorrent) dropHandles() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, pool := range t.handles {
		for _, f := range pool.idle {
			f.Close()
			pool.open--
		}
		pool.idle = nil
	}
	for f := range t.lent {
		t.stale[f] = true
	}
	t.freed.Broadcast()
}

// waitReleased waits (up to timeout) until the closed torrent's last file
// handle is closed and no piece is still being written, and returns the
// files still open after that. Deleting a file that's still open fails on
// Windows and, on an SMB share, leaves a ".__smbfile_silly" file and can
// stall the share.
func (s *fileStore) waitReleased(timeout time.Duration) (stillOpen map[string]bool) {
	s.mu.Lock()
	t := s.ft
	s.mu.Unlock()
	if t == nil {
		return nil
	}
	timedOut := false
	timer := time.AfterFunc(timeout, func() {
		t.mu.Lock()
		timedOut = true
		t.freed.Broadcast()
		t.mu.Unlock()
	})
	defer timer.Stop()
	t.mu.Lock()
	defer t.mu.Unlock()
	for t.inUse > 0 && !timedOut {
		t.freed.Wait()
	}
	if len(t.busy) == 0 {
		return nil
	}
	stillOpen = map[string]bool{}
	for i := range t.busy {
		stillOpen[t.paths[i]] = true
	}
	return stillOpen
}

// openFile opens (or creates) file i. Called with t.mu held.
func (t *fileTorrent) openFile(i int, create bool) (*os.File, error) {
	f, err := os.OpenFile(t.paths[i], os.O_RDWR, 0o644)
	if errors.Is(err, fs.ErrNotExist) && create {
		return t.createFile(i)
	}
	if err != nil {
		return nil, err
	}
	if err := t.ours(i); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// ours refuses file i if the store didn't create it: it appeared at the
// torrent's path after the torrent was checked.
func (t *fileTorrent) ours(i int) error {
	if t.own == nil || t.own.has(t.paths[i]) {
		return nil
	}
	return fmt.Errorf("%s wasn't created by Shark BiteTorrent, so it won't write into it", filepath.Base(t.paths[i]))
}

// createFile creates file i, which mustn't exist yet, sparse and sized to
// its full length, and records it (and any folders made for it) as the
// torrent's own.
func (t *fileTorrent) createFile(i int) (*os.File, error) {
	p := t.paths[i]
	// Not onto the empty folder a drive that went away left behind.
	if t.store.checkGone() {
		return nil, t.store.Unavailable()
	}
	tag := newTag(t.lengths[i])
	if t.own != nil {
		if err := t.own.pending(p, tag); err != nil {
			return nil, err
		}
	}
	if err := t.mkdirs(filepath.Dir(p)); err != nil {
		t.cancel(p)
		return nil, err
	}
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		t.cancel(p) // there already (someone else's), or can't be made
		return nil, err
	}
	makeSparse(f) // best effort: unsupported filesystems still work, just slower
	if _, err = f.WriteAt(tag, 0); err != nil {
		err = fmt.Errorf("can't create %s: %w", filepath.Base(p), err)
	} else if err = f.Truncate(t.lengths[i]); err != nil {
		// Too big for the drive (FAT32), full, over quota: don't leave a
		// stub behind.
		err = fmt.Errorf("can't create %s: %w", filepath.Base(p), err)
	} else if t.own != nil {
		err = t.own.add(p)
	}
	if err != nil {
		f.Close()
		os.Remove(p)
		t.cancel(p)
		return nil, err
	}
	// Marked as downloaded from the internet from the start, so a file
	// opened before the torrent finishes is checked by the OS.
	scan.MarkDownloaded(p)
	return f, nil
}

func (t *fileTorrent) cancel(p string) {
	if t.own != nil {
		t.own.cancel(p)
	}
}

// mkdirs creates folder d inside the download folder, recording each one it
// makes, so removing the torrent prunes only folders it created.
func (t *fileTorrent) mkdirs(d string) error {
	root := filepath.Clean(t.store.dir)
	var missing []string
	for ; d != root && isSub(root, d); d = filepath.Dir(d) {
		fi, err := os.Lstat(d)
		if err == nil {
			if !fi.IsDir() {
				rel, _ := filepath.Rel(root, d)
				return fmt.Errorf("%q in the download folder is a link or a file, not a folder", rel)
			}
			break
		}
		missing = append(missing, d)
	}
	// The download folder itself is never created here (the app makes it
	// before adding a torrent): if it's gone, its drive isn't connected (a
	// network drive's mount point on Linux is an empty folder), and making
	// it would download onto this computer's own disk instead.
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		return fmt.Errorf("the download folder %s isn't available; if it's on a network drive or another disk, connect it", root)
	}
	for i := len(missing) - 1; i >= 0; i-- {
		if err := os.Mkdir(missing[i], 0o755); err != nil {
			if errors.Is(err, fs.ErrExist) {
				continue // made by someone else meanwhile: not ours
			}
			return err
		}
		if t.own != nil {
			if err := t.own.addDir(missing[i]); err != nil {
				return err
			}
		}
	}
	return nil
}

func (t *fileTorrent) close() error {
	t.mu.Lock()
	t.closed = true
	bufs := t.bufs
	t.bufs, t.buffered = map[int]*pieceBuf{}, 0 // unfinished pieces are re-downloaded later
	for idx := range t.flushing {
		delete(bufs, idx) // older data for it is still being written, and could land last
	}
	t.mu.Unlock()
	t.store.mu.Lock()
	removed := t.store.removed
	t.store.mu.Unlock()
	if !removed {
		// In the background, bounded: one write stuck on a dead network
		// drive must not hang quitting. Pieces it doesn't get to are
		// downloaded again. 30 s writes a full backlog (maxBuffered) to a NAS
		// at the ~13 MB/s a Mac manages in order.
		deadline := time.Now().Add(30 * time.Second)
		done := make(chan struct{})
		go func() {
			defer close(done)
			t.writeFinished(bufs, deadline)
		}()
		select {
		case <-done:
		case <-time.After(time.Until(deadline) + time.Second):
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	// Let pieces already being written finish and record themselves before
	// the progress database is closed after this (a budget of their own).
	timer := time.AfterFunc(10*time.Second, func() {
		t.mu.Lock()
		t.closeTimedOut = true
		t.freed.Broadcast()
		t.mu.Unlock()
	})
	defer timer.Stop()
	for t.inUse > 0 && !t.closeTimedOut {
		t.freed.Wait()
	}
	// Then sync and record the last batch, bounded like the rest: a sync
	// stuck on a dead network drive must not hang quitting (those pieces are
	// downloaded again).
	if t.syncTimer != nil {
		t.syncTimer.Stop()
		t.syncTimer = nil
	}
	t.mu.Unlock()
	synced := make(chan struct{})
	go func() {
		defer close(synced)
		t.syncPending()
	}()
	select {
	case <-synced:
	case <-time.After(10 * time.Second):
	}
	t.mu.Lock()
	var errs []error
	for i, pool := range t.handles {
		for _, f := range pool.idle {
			errs = append(errs, f.Close())
		}
		delete(t.handles, i) // handles still in use are closed on release
	}
	t.freed.Broadcast()
	return errors.Join(errs...)
}

// writeFinished writes out, and records as finished, pieces that were
// complete in memory when the torrent closed. Pieces are written when the
// library marks them complete, and on a slow disk (a NAS) a backlog of
// complete, hash-checked pieces waiting for that built up to maxBuffered;
// quitting threw it away, so up to 256 MB downloaded again after a restart.
// Each piece's hash is checked here first; nothing unverified is recorded.
//
// They're written in order, through one handle per file, and synced in
// batches: writing each piece out of order with its own open, sync and
// close managed about 4 MB/s to a NAS from a Mac (in order, about 13), so
// most of a full backlog was still lost to the time limit. A piece is
// recorded only once the files it's in have been synced after it.
func (t *fileTorrent) writeFinished(bufs map[int]*pieceBuf, deadline time.Time) {
	const batch = 32 << 20 // written between syncs
	order := make([]int, 0, len(bufs))
	for idx := range bufs {
		order = append(order, idx)
	}
	slices.Sort(order)

	files := map[int]*os.File{} // open, ours
	failed := map[int]bool{}    // couldn't open or write: nothing in it is recorded
	defer func() {
		for _, f := range files {
			f.Close()
		}
	}()
	open := func(i int) (*os.File, error) {
		if f := files[i]; f != nil {
			return f, nil
		}
		// Blocked torrents have nothing buffered. The file may not exist yet
		// if this is its first piece to reach the disk.
		f, err := os.OpenFile(t.paths[i], os.O_WRONLY, 0o644)
		if err == nil {
			if err = t.ours(i); err != nil {
				f.Close()
			}
		} else if errors.Is(err, fs.ErrNotExist) {
			f, err = t.createFile(i)
		}
		if err != nil {
			return nil, err
		}
		files[i] = f
		return f, nil
	}

	var pending []int          // written since the last sync
	touched := map[int]bool{}  // files written since the last sync
	inFiles := map[int][]int{} // the files each pending piece is in
	commit := func() {
		for i := range touched {
			if files[i] == nil || files[i].Sync() != nil { // on the drive before it's recorded (see syncPending)
				failed[i] = true
			}
		}
		var done []metainfo.PieceKey
	pieces:
		for _, idx := range pending {
			for _, i := range inFiles[idx] {
				if failed[i] {
					continue pieces
				}
			}
			done = append(done, metainfo.PieceKey{InfoHash: t.ih, Index: idx})
		}
		recordComplete(t.pc, done...)
		pending, touched, inFiles = pending[:0], map[int]bool{}, map[int][]int{}
	}

	written := 0
	for _, idx := range order {
		if time.Now().After(deadline) {
			break // the rest downloads again: quitting mustn't hang
		}
		buf := bufs[idx]
		piece := t.info.Piece(idx)
		want := piece.V1Hash()
		if !want.Ok || int64(len(buf.data)) < piece.Length() || !covered(0, int(piece.Length()), buf) {
			continue
		}
		data := buf.data[:piece.Length()]
		if sha1.Sum(data) != want.Value {
			continue
		}
		ext := segments.Extent{Start: piece.Offset(), Length: piece.Length()}
		ok, n := true, int64(0)
		var in []int
		for i, e := range t.index.LocateIter(ext) {
			if e.Length == 0 {
				continue
			}
			in = append(in, i)
			f, err := open(i)
			if err == nil && !failed[i] {
				_, err = f.WriteAt(data[n:n+e.Length], e.Start)
			}
			if err != nil || failed[i] {
				failed[i] = true
				ok = false
				break
			}
			touched[i] = true
			n += e.Length
		}
		if ok {
			pending = append(pending, idx)
			inFiles[idx] = in
		}
		if written += len(data); written >= batch {
			commit()
			written = 0
		}
	}
	commit()
}

type filePiece struct {
	t *fileTorrent
	p metainfo.Piece
}

func (p *filePiece) key() metainfo.PieceKey {
	return metainfo.PieceKey{InfoHash: p.t.ih, Index: p.p.Index()}
}

// diskIO runs fn over each file segment covered by [off, off+len(b)) of the piece.
func (p *filePiece) diskIO(b []byte, off int64, create bool,
	fn func(f *os.File, b []byte, off int64) (int, error)) (n int, err error) {
	ext := segments.Extent{Start: p.p.Offset() + off, Length: int64(len(b))}
	for i, e := range p.t.index.LocateIter(ext) {
		if e.Length == 0 {
			continue
		}
		f, err := p.t.acquire(i, create)
		if errors.Is(err, fs.ErrNotExist) {
			return n, io.EOF // data we don't have reads as a short read
		}
		if err != nil {
			return n, err
		}
		m, err := fn(f, b[n:n+int(e.Length)], e.Start)
		if err != nil && !errors.Is(err, io.EOF) {
			p.t.discard(i, f)
		} else {
			p.t.release(i, f)
		}
		n += m
		if err != nil {
			if p.t.store.checkGone() {
				return n, p.t.store.Unavailable()
			}
			return n, err
		}
	}
	if n < len(b) {
		return n, io.EOF
	}
	return n, nil
}

// ReadAt reads from disk, then overlays any blocks still in the piece's
// buffer (so hashing sees the blocks that haven't been written out yet).
func (p *filePiece) ReadAt(b []byte, off int64) (int, error) {
	p.t.mu.Lock()
	// In memory, oldest first: what's being written out, then the buffer.
	var mem []*pieceBuf
	for _, f := range p.t.flushing[p.p.Index()] {
		if !f.dropped {
			mem = append(mem, f)
		}
	}
	if buf := p.t.bufs[p.p.Index()]; buf != nil {
		mem = append(mem, buf)
	}
	if covered(off, len(b), mem...) {
		for _, m := range mem {
			overlay(m, b, off)
		}
		p.t.mu.Unlock()
		return int(min(int64(len(b)), p.p.Length()-off)), nil
	}
	p.t.mu.Unlock()

	n, err := p.diskIO(b, off, false, (*os.File).ReadAt)
	if err != nil && !errors.Is(err, io.EOF) {
		p.t.mu.Lock()
		if p.t.readFailed == nil {
			p.t.readFailed = map[int]bool{}
		}
		p.t.readFailed[p.p.Index()] = true
		p.t.mu.Unlock()
	}
	if len(mem) > 0 {
		// Also if they've been written since: that may have been after the
		// read above.
		p.t.mu.Lock()
		for _, m := range mem {
			overlay(m, b, off)
		}
		p.t.mu.Unlock()
	}
	return n, err
}

// WriteAt buffers a block in memory. Writes that aren't whole, aligned
// blocks go straight to disk.
func (p *filePiece) WriteAt(b []byte, off int64) (int, error) {
	plen := p.p.Length()
	aligned := off%blockSize == 0 && (len(b) == blockSize || off+int64(len(b)) == plen)
	if !aligned {
		return p.diskIO(b, off, true, (*os.File).WriteAt)
	}
	idx := p.p.Index()

	p.t.mu.Lock()
	buf := p.t.bufs[idx]
	type evicted struct {
		idx int
		buf *pieceBuf
	}
	var evict []evicted
	if buf == nil {
		p.t.seq++
		buf = &pieceBuf{
			data: make([]byte, plen),
			have: make([]bool, (plen+blockSize-1)/blockSize),
			seq:  p.t.seq,
		}
		p.t.bufs[idx] = buf
		p.t.buffered += plen
		// The cap can drop below what's buffered (a slow drive measured), so
		// as many as needed go.
		for limit := p.t.bufferCap(); p.t.buffered > limit; {
			ei, eb := p.t.oldestOtherThan(idx)
			if eb == nil {
				break
			}
			delete(p.t.bufs, ei)
			p.t.buffered -= int64(len(eb.data))
			evict = append(evict, evicted{ei, eb})
			p.t.flushing[ei] = append(p.t.flushing[ei], eb)
			p.t.inUse++ // close and waitReleased wait for it
		}
	}
	copy(buf.data[off:], b)
	buf.have[off/blockSize] = true
	p.t.mu.Unlock()

	for _, e := range evict {
		evictIdx, evict := e.idx, e.buf
		// Memory cap reached: write the oldest buffer out now. A piece that's
		// whole in it (downloaded, waiting for the library's check and
		// MarkComplete) is first recorded as unknown, so if the app stops
		// before MarkComplete records it, the next start checks it from the
		// drive (the library checks every piece whose completion isn't
		// known) instead of downloading it again. On a NAS slower than the
		// download (a Mac's, ~7 MB/s against 20) hundreds of pieces waited
		// like this, and a restart lost them all. Unknown before the write,
		// so an interrupted write is caught by that check too.
		if covered(0, len(evict.data), evict) {
			p.t.pc.Set(metainfo.PieceKey{InfoHash: p.t.ih, Index: evictIdx}, g.None[bool]())
		}
		p.t.flushEvicted(evictIdx, evict)
	}
	return len(b), nil
}

// flushEvicted writes out a buffer WriteAt pushed out of memory and takes it
// off t.flushing.
func (t *fileTorrent) flushEvicted(idx int, buf *pieceBuf) {
	// One at a time for a piece, in order: after a failed check its new data
	// mustn't be overwritten by older data arriving late. (Buffers only wait
	// for ones pushed out before them, so this can't deadlock.)
	t.mu.Lock()
	for t.flushing[idx][0] != buf {
		t.flushed.Wait()
	}
	dropped := buf.dropped
	t.mu.Unlock()
	var err error
	if !dropped {
		err = (&filePiece{t: t, p: t.info.Piece(idx)}).flushAt(idx, buf)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err != nil && !buf.dropped {
		t.flushFailed[idx] = err // see MarkComplete
	}
	if t.flushing[idx] = t.flushing[idx][1:]; len(t.flushing[idx]) == 0 {
		delete(t.flushing, idx)
	}
	t.flushed.Broadcast()
	t.inUse--
	t.freed.Broadcast()
}

func (t *fileTorrent) oldestOtherThan(skip int) (int, *pieceBuf) {
	var oi int
	var ob *pieceBuf
	for i, b := range t.bufs {
		if i != skip && (ob == nil || b.seq < ob.seq) {
			oi, ob = i, b
		}
	}
	return oi, ob
}

// flushAt writes buf's blocks for piece idx to disk, as few large writes as
// possible (contiguous runs of blocks). idx may be a different piece than p
// (when evicting the oldest buffer to stay under the memory cap).
func (p *filePiece) flushAt(idx int, buf *pieceBuf) error {
	piece := p
	if idx != p.p.Index() {
		piece = &filePiece{t: p.t, p: p.t.info.Piece(idx)}
	}
	var errs []error
	start, written := time.Now(), int64(0)
	defer func() { p.t.noteIO(written, time.Since(start)) }()
	for i := 0; i < len(buf.have); {
		if !buf.have[i] {
			i++
			continue
		}
		j := i
		for j < len(buf.have) && buf.have[j] {
			j++
		}
		lo := int64(i) * blockSize
		hi := min(int64(j)*blockSize, int64(len(buf.data)))
		n, err := piece.diskIO(buf.data[lo:hi], lo, true, p.t.write)
		written += int64(n)
		if err != nil {
			errs = append(errs, err)
		}
		i = j
	}
	return errors.Join(errs...)
}

// syncPending waits until the data of the pieces MarkComplete wrote since
// the last batch is on the drive (fsync / FlushFileBuffers on each file
// they're in), then records them. Without the sync a network drive's client
// keeps writes in its cache and reports them done: if the connection then
// drops, the cached data is lost but the piece was already recorded as
// finished, so the download completed with damaged pieces (a CachyOS ISO
// failed its checksum after a mapped drive was disconnected mid-download).
//
// Once per batch (syncEvery), not per piece: syncing each piece before the
// library's next one halved the write speed to a NAS (7 MB/s against 13 on
// a Mac), so downloads outran the drive, the memory backlog filled up
// (maxBuffered), and killing the app lost all of it (50% back to 15% on
// Windows). A piece whose file fails to sync isn't recorded; the engine has
// it checked again (markFailed).
func (t *fileTorrent) syncPending() {
	t.syncMu.Lock()
	defer t.syncMu.Unlock()
	t.mu.Lock()
	t.syncTimer = nil
	batch := t.pending
	t.pending = nil
	if len(batch) == 0 {
		t.mu.Unlock()
		return
	}
	t.syncing = batch
	pieces := make([]int, 0, len(batch))
	for idx := range batch {
		pieces = append(pieces, idx)
	}
	t.inUse++ // close and waitReleased wait for this
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		t.inUse--
		t.freed.Broadcast()
		t.mu.Unlock()
	}()

	inFiles := map[int][]int{}
	syncErrs := map[int]error{} // by file; nil: synced
	for _, idx := range pieces {
		piece := t.info.Piece(idx)
		for i, e := range t.index.LocateIter(segments.Extent{Start: piece.Offset(), Length: piece.Length()}) {
			if e.Length == 0 {
				continue
			}
			inFiles[idx] = append(inFiles[idx], i)
			if _, done := syncErrs[i]; !done {
				start := time.Now()
				syncErrs[i] = t.syncFile(i)
				t.noteIO(0, time.Since(start))
			}
		}
	}
	t.store.mu.Lock()
	removed := t.store.removed
	t.store.mu.Unlock()

	var done []metainfo.PieceKey
	var saved []int
	bad := map[int]error{}
	t.mu.Lock()
	t.updateDrain() // this batch's writes and syncs
pieces:
	for _, idx := range pieces {
		if !t.syncing[idx] {
			continue // checked again meanwhile, and failed (MarkNotComplete)
		}
		for _, i := range inFiles[idx] {
			if err := syncErrs[i]; err != nil {
				bad[idx] = err
				continue pieces
			}
		}
		saved = append(saved, idx)
		done = append(done, metainfo.PieceKey{InfoHash: t.ih, Index: idx})
	}
	if !removed {
		// Under t.mu, so a MarkNotComplete can't come between the check above
		// and the record. Removed meanwhile: no "complete" records left behind.
		recordComplete(t.pc, done...)
	}
	t.syncing = nil
	t.mu.Unlock()
	t.store.markSaved(saved)
	for idx, err := range bad {
		t.store.markFailed(idx, err)
	}
}

// syncFile waits until file i's written data is on the drive. After close
// the torrent's handles are gone, so the last batch opens the file again.
func (t *fileTorrent) syncFile(i int) error {
	f, err := t.acquire(i, false)
	if err != nil {
		t.mu.Lock()
		closed := t.closed
		t.mu.Unlock()
		if !closed {
			return err
		}
		if f, err = os.OpenFile(t.paths[i], os.O_WRONLY, 0); err != nil {
			return err
		}
		return errors.Join(f.Sync(), f.Close())
	}
	if err := f.Sync(); err != nil {
		t.discard(i, f)
		t.store.checkGone()
		return err
	}
	t.release(i, f)
	return nil
}

// MarkComplete writes the piece out and leaves it for the next batch to
// sync and record (see syncPending).
func (p *filePiece) MarkComplete() error {
	idx := p.p.Index()
	p.t.mu.Lock()
	if p.t.closed {
		p.t.mu.Unlock()
		return errors.New("torrent storage closed")
	}
	p.t.inUse++ // waitReleased waits for this
	defer func() {
		p.t.mu.Lock()
		p.t.inUse--
		p.t.freed.Broadcast()
		p.t.mu.Unlock()
	}()
	// Data pushed out of memory has to be written first (the piece's check can
	// pass from memory meanwhile), and it must have worked.
	for len(p.t.flushing[idx]) > 0 {
		p.t.flushed.Wait()
	}
	buf := p.t.bufs[idx]
	if buf != nil {
		delete(p.t.bufs, idx)
		p.t.buffered -= int64(len(buf.data))
	}
	lost := p.t.flushFailed[idx]
	if buf != nil && covered(0, len(buf.data), buf) {
		lost = nil // all of it is still here to write
	}
	delete(p.t.flushFailed, idx)
	p.t.mu.Unlock()
	if lost != nil {
		p.t.store.markFailed(idx, lost)
		return fmt.Errorf("part of the piece couldn't be written: %w", lost)
	}
	if buf != nil {
		if err := p.flushAt(idx, buf); err != nil {
			p.t.store.markFailed(idx, err)
			return err
		}
	}
	p.t.store.mu.Lock()
	removed := p.t.store.removed
	p.t.store.mu.Unlock()
	if removed {
		// Removed meanwhile: don't leave a "complete" record behind. (On a
		// normal close the piece is recorded: its data is written, and close
		// waits for this and syncs the last batch, so quitting doesn't lose
		// finished pieces.)
		return errors.New("torrent storage closed")
	}
	p.t.mu.Lock()
	delete(p.t.readFailed, idx)
	if p.t.pending == nil {
		p.t.pending = map[int]bool{}
	}
	p.t.pending[idx] = true
	if p.t.syncTimer == nil {
		p.t.syncTimer = time.AfterFunc(syncEvery, p.t.syncPending)
	}
	p.t.mu.Unlock()
	return nil
}

// recordComplete records pieces as complete and saves the records now,
// once their data is on the drive. Since torrent v1.62.0 the bolt store keeps
// "complete" in memory until a checkpoint, which only the library's own file
// storage asks for: without this, only quitting saved them, and a crash or a
// forced reboot lost every piece finished since the app started.
func recordComplete(pc storage.PieceCompletion, keys ...metainfo.PieceKey) error {
	var err error
	for _, k := range keys {
		err = errors.Join(err, pc.Set(k, g.Some(true)))
	}
	if cp, ok := pc.(storage.PieceCompletionCheckpointer); ok && len(keys) > 0 {
		err = errors.Join(err, cp.Checkpoint(keys))
	}
	return err
}

func (p *filePiece) MarkNotComplete() error {
	idx := p.p.Index()
	p.t.mu.Lock()
	delete(p.t.flushFailed, idx) // it's downloaded again either way
	if p.t.readFailed[idx] {
		// Its check failed because the data couldn't be read (the drive
		// refused access, say, right after the app was killed: a NAS keeps
		// the old handle open for a while), not because it's damaged. Its
		// record stays; the library re-downloads it this session.
		delete(p.t.readFailed, idx)
		if p.t.unreadLog != nil {
			p.t.unreadLog[idx] = true
		}
		p.t.mu.Unlock()
		p.t.store.markSuspect("its files couldn't be read")
		return nil
	}
	if p.t.failLog != nil {
		p.t.failLog[idx] = true
	}
	delete(p.t.pending, idx) // written but failed a later check: not recorded
	delete(p.t.syncing, idx)
	if buf := p.t.bufs[idx]; buf != nil {
		delete(p.t.bufs, idx) // failed the hash check: discard
		p.t.buffered -= int64(len(buf.data))
	}
	for _, f := range p.t.flushing[idx] {
		f.dropped = true
	}
	p.t.mu.Unlock()
	// A check that failed because the drive is away read nothing: a piece
	// recorded as finished keeps its record (forgetting it would download
	// it again once the drive is back).
	if p.t.store.Unavailable() != nil {
		return nil
	}
	return p.t.pc.Set(p.key(), g.Some(false))
}

// Completion trusts the database, but double-checks that the files covering
// the piece still exist at full size (they may have been deleted outside the
// app). A piece written and waiting for its batch (syncPending) is complete.
func (p *filePiece) Completion() storage.Completion {
	p.t.mu.Lock()
	written := p.t.pending[p.p.Index()] || p.t.syncing[p.p.Index()]
	p.t.mu.Unlock()
	if written {
		return storage.Completion{Ok: true, Complete: true}
	}
	c, err := p.t.pc.Get(p.key())
	if err != nil {
		return storage.Completion{Err: err}
	}
	if !c.Ok || !c.Complete {
		return c
	}
	if p.t.store.Blocked() != nil {
		return storage.Completion{Ok: true, Complete: false}
	}
	if p.t.store.Unavailable() != nil {
		// Its files can't be looked at (the drive is disconnected): the
		// database's word, not "missing", or everything would download
		// again, over the files, once the drive is back.
		return c
	}
	ext := segments.Extent{Start: p.p.Offset(), Length: p.p.Length()}
	for i, e := range p.t.index.LocateIter(ext) {
		fi, err := os.Stat(p.t.paths[i])
		if err != nil && p.t.store.checkGone() {
			return c // the drive went away while running: as above
		}
		if err != nil || fi.Size() < e.Start+e.Length {
			return storage.Completion{Ok: true, Complete: false}
		}
	}
	return c
}

// covered reports whether bufs, together, have all blocks of [off, off+n).
func covered(off int64, n int, bufs ...*pieceBuf) bool {
	for i := off / blockSize; i*blockSize < off+int64(n); i++ {
		if !slices.ContainsFunc(bufs, func(b *pieceBuf) bool { return int(i) < len(b.have) && b.have[i] }) {
			return false
		}
	}
	return true
}

func overlay(buf *pieceBuf, b []byte, off int64) {
	for i := off / blockSize; i*blockSize < off+int64(len(b)); i++ {
		if int(i) >= len(buf.have) || !buf.have[i] {
			continue
		}
		lo := max(i*blockSize, off)
		hi := min((i+1)*blockSize, off+int64(len(b)), int64(len(buf.data)))
		copy(b[lo-off:hi-off], buf.data[lo:hi])
	}
}

// startFailLog begins collecting the pieces that fail their check; the
// returned func stops and returns them, sorted.
func (s *fileStore) startFailLog() func() (bad, unreadable []int) {
	s.mu.Lock()
	t := s.ft
	s.mu.Unlock()
	if t == nil {
		return func() ([]int, []int) { return nil, nil }
	}
	t.mu.Lock()
	t.failLog, t.unreadLog = map[int]bool{}, map[int]bool{}
	t.readFailed = nil // only this check's read errors count
	t.mu.Unlock()
	return func() ([]int, []int) {
		t.mu.Lock()
		defer t.mu.Unlock()
		keys := func(m map[int]bool) []int {
			out := make([]int, 0, len(m))
			for i := range m {
				out = append(out, i)
			}
			slices.Sort(out)
			return out
		}
		bad, unreadable := keys(t.failLog), keys(t.unreadLog)
		t.failLog, t.unreadLog = nil, nil
		return bad, unreadable
	}
}

// clearReadFailed forgets old read errors before the library re-checks
// pieces (see readFailed).
func (s *fileStore) clearReadFailed() {
	s.mu.Lock()
	t := s.ft
	s.mu.Unlock()
	if t != nil {
		t.mu.Lock()
		t.readFailed = nil
		t.mu.Unlock()
	}
}

// A piece is downloaded again after its save failed. With a drive that keeps
// refusing (a full one), that would go on forever, as fast as the connection
// allows: nothing else stops it, since the library only reports failed writes
// of incoming data, which goes to memory first. So the engine is told to give
// up once one piece has failed maxSaveTries times, or maxFailsInRow saves have
// failed with none working in between (a full drive fails every piece once).
const (
	maxSaveTries  = 3
	maxFailsInRow = 10
)

// markFailed reports a piece whose data couldn't be saved. The library may
// count it finished (after a failed sync), so the engine has it checked again
// (see onMarkFailed).
func (s *fileStore) markFailed(idx int, err error) {
	s.mu.Lock()
	if s.saveFails == nil {
		s.saveFails = map[int]int{}
	}
	s.saveFails[idx]++
	s.failsInRow++
	giveUp := s.saveFails[idx] >= maxSaveTries || s.failsInRow >= maxFailsInRow
	f := s.onMarkFailed
	s.mu.Unlock()
	if f != nil {
		f(idx, err, giveUp)
	}
}

// markSaved notes pieces that are on the drive.
func (s *fileStore) markSaved(pieces []int) {
	if len(pieces) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failsInRow = 0
	for _, idx := range pieces {
		delete(s.saveFails, idx)
	}
}

// retrySaves forgets earlier failed saves: the user pressed Resume, or the
// drive is back.
func (s *fileStore) retrySaves() {
	s.mu.Lock()
	s.saveFails, s.failsInRow = nil, 0
	s.mu.Unlock()
}
