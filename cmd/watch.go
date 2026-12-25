package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/spf13/cobra"

	"github.com/SuperMarioYL/draftproof/internal/chain"
	"github.com/SuperMarioYL/draftproof/internal/store"
)

// DefaultDebounce coalesces the burst of events one editor save produces.
// The plan fixes this at >= 5s so rapid autosaves land as one snapshot.
const DefaultDebounce = 5 * time.Second

// watchExts are the tracked draft formats. Files are hashed byte-wise, so
// the format does not matter to the chain — only to what gets watched.
var watchExts = map[string]bool{".docx": true, ".md": true, ".tex": true}

func eligible(name string) bool {
	base := strings.ToLower(filepath.Base(name))
	if strings.HasPrefix(base, "~$") { // Word/WPS lock files
		return false
	}
	if strings.HasSuffix(base, ".tmp") || strings.HasSuffix(base, ".swp") {
		return false
	}
	return watchExts[filepath.Ext(base)]
}

// canonicalPath resolves a path to an absolute, symlink-free path.
func canonicalPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// resolveWatchDir validates a watch argument as an existing directory and
// resolves symlinks. fsnotify and WalkDir need a real directory: a symlinked
// root would otherwise be lstat'ed as a non-directory and watched with zero
// entries.
func resolveWatchDir(arg string) (string, error) {
	dir, err := canonicalPath(arg)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("目录不存在: %s", arg)
		}
		return "", err
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("目录不存在: %s", arg)
	}
	return dir, nil
}

// relativeTo computes path relative to root. If path reaches root through an
// unresolved symlink component (for example /var vs /private/var on macOS),
// retry with the resolved path so equivalent root aliases keep the same
// document identity.
func relativeTo(root, path string) (string, error) {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return "", err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		if resolved, rerr := filepath.EvalSymlinks(path); rerr == nil {
			if r, e := filepath.Rel(root, resolved); e == nil {
				rel = r
			}
		}
	}
	return filepath.ToSlash(rel), nil
}

// watcher captures qualifying saves under one directory into the store.
// All captures run on the fsnotify loop goroutine, so chain-head state needs
// no locking. The debounce timer table is the only shared state: timers fire
// on their own goroutine and, under pendingMu, move their path into the
// ready set and wake the loop — they never capture directly.
type watcher struct {
	dir          string
	st           *store.Store
	keys         *chain.AuthorKeys
	heads        map[string]store.DocState
	debounce     time.Duration
	processStart time.Time

	pendingMu sync.Mutex
	stopped   bool // set by stopPending: fired timers must not re-arm ready
	timers    map[string]*time.Timer
	ready     map[string]bool
	wake      chan struct{} // 1-buffered; never closed, sends never block
	captured  int64
}

func newWatcher(dir string, st *store.Store, keys *chain.AuthorKeys, debounce time.Duration) (*watcher, error) {
	resolved, err := canonicalPath(dir)
	if err != nil {
		return nil, err
	}
	all, err := st.LoadAll()
	if err != nil {
		return nil, err
	}
	heads, err := store.Heads(all)
	if err != nil {
		return nil, err
	}
	return &watcher{
		dir: resolved, st: st, keys: keys, heads: heads, debounce: debounce,
		processStart: time.Now(),
		timers:       make(map[string]*time.Timer),
		ready:        make(map[string]bool),
		wake:         make(chan struct{}, 1),
	}, nil
}

// schedule (re)arms the per-path debounce timer.
func (w *watcher) schedule(absPath string) {
	w.pendingMu.Lock()
	defer w.pendingMu.Unlock()
	if t, ok := w.timers[absPath]; ok {
		t.Stop()
	}
	w.timers[absPath] = time.AfterFunc(w.debounce, func() {
		w.pendingMu.Lock()
		if w.stopped {
			w.pendingMu.Unlock()
			return
		}
		delete(w.timers, absPath)
		w.ready[absPath] = true
		w.pendingMu.Unlock()
		select {
		case w.wake <- struct{}{}:
		default:
		}
	})
}

// takeReady swaps out and returns the set of paths whose debounce elapsed.
func (w *watcher) takeReady() []string {
	w.pendingMu.Lock()
	defer w.pendingMu.Unlock()
	paths := make([]string, 0, len(w.ready))
	for path := range w.ready {
		paths = append(paths, path)
	}
	w.ready = make(map[string]bool)
	return paths
}

// stopPending cancels every armed debounce timer and returns the paths they
// were holding plus any path already sitting in ready. It sets stopped, so a
// timer callback racing with the shutdown can no longer re-arm ready — the
// returned set is exactly what has not been captured yet. Shutdown only.
func (w *watcher) stopPending() []string {
	w.pendingMu.Lock()
	defer w.pendingMu.Unlock()
	w.stopped = true
	paths := make([]string, 0, len(w.timers)+len(w.ready))
	for path, t := range w.timers {
		t.Stop()
		paths = append(paths, path)
	}
	w.timers = make(map[string]*time.Timer)
	for path := range w.ready {
		paths = append(paths, path)
	}
	w.ready = make(map[string]bool)
	return paths
}

// capture reads the settled file and appends a signed snapshot, or skips it
// (content unchanged since the last snapshot of this document).
func (w *watcher) capture(absPath string) error {
	data, err := os.ReadFile(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // editor removed the file between event and capture
		}
		return fmt.Errorf("读取 %s 失败: %w", absPath, err)
	}
	rel, err := relativeTo(w.dir, absPath)
	if err != nil {
		return err
	}
	docID := chain.DocID(rel)
	contentHash := chain.HashBytes(data)
	head := w.heads[docID]
	if head.LastContentHash == contentHash {
		return nil // same bytes as the last snapshot: dedupe
	}
	snap := chain.Snapshot{
		DocID:       docID,
		Path:        rel,
		Seq:         head.LastSeq + 1,
		SavedAt:     time.Now(),
		MonoNanos:   int64(time.Since(w.processStart)),
		PrevHash:    head.LastRecordHash,
		ContentHash: contentHash,
		Size:        int64(len(data)),
	}
	if err := w.keys.SignSnapshot(&snap); err != nil {
		return err
	}
	if err := w.st.Append(snap); err != nil {
		return fmt.Errorf("快照写入失败: %w", err)
	}
	recHash, err := snap.RecordHash()
	if err != nil {
		return err
	}
	w.heads[docID] = store.DocState{
		Path: rel, LastSeq: snap.Seq, LastContentHash: contentHash, LastRecordHash: recHash,
	}
	atomic.AddInt64(&w.captured, 1)
	fmt.Fprintf(os.Stdout, "[draftproof] 捕获 %s #%d  %dB  sha256:%s…\n",
		rel, snap.Seq, snap.Size, snap.ContentHash[:12])
	return nil
}

// runWatch drives the fsnotify loop and the capture loop until ctx ends.
func (w *watcher) runWatch(ctx context.Context, out io.Writer) error {
	fw, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	defer fw.Close()

	addTree := func(root string) (int, error) {
		dirs, err := store.WalkWatchable(root)
		if err != nil {
			return 0, err
		}
		for i, d := range dirs {
			if err := fw.Add(d); err != nil {
				return i, err
			}
		}
		return len(dirs), nil
	}
	watched, err := addTree(w.dir)
	if err != nil {
		return err
	}
	if watched == 0 {
		return fmt.Errorf("没有可监听的目录: %s", w.dir)
	}

	fmt.Fprintf(out, "[draftproof] watch %s — 追踪 .docx/.md/.tex（任何编辑器的保存都会被捕获）\n", w.dir)
	fmt.Fprintf(out, "[draftproof] 存证库 %s · 防抖 %s · 作者指纹 sha256:%s…\n",
		w.st.Dir(), w.debounce, chain.Fingerprint(w.keys.Public)[:12])
	fmt.Fprintf(out, "[draftproof] 已有快照 %d 个（%d 个文档）；Ctrl-C 结束\n",
		w.countExisting(), len(w.heads))

	for {
		select {
		case <-ctx.Done():
			// Final flush: paths still inside their debounce window must land
			// on the chain — the last save before Ctrl-C is exactly the
			// version the author needs. stopPending guarantees no timer
			// callback can re-arm ready afterwards; captures stay on this
			// goroutine, so nothing races with the chain head.
			flushErr := w.capturePaths(w.stopPending())
			fmt.Fprintf(out, "[draftproof] 结束：本次新增 %d 个快照，存证库 %s\n",
				atomic.LoadInt64(&w.captured), w.st.Dir())
			return flushErr
		case err, ok := <-fw.Errors:
			if !ok {
				return nil
			}
			fmt.Fprintf(os.Stderr, "[draftproof] watch 错误: %v\n", err)
		case <-w.wake:
			_ = w.capturePaths(w.takeReady())
		case ev, ok := <-fw.Events:
			if !ok {
				return nil
			}
			if ev.Op&(fsnotify.Create) != 0 {
				if info, err := os.Stat(ev.Name); err == nil && info.IsDir() {
					_, _ = addTree(ev.Name)
					continue
				}
			}
			if ev.Op&(fsnotify.Create|fsnotify.Write|fsnotify.Rename) == 0 {
				continue
			}
			if !eligible(ev.Name) {
				continue
			}
			w.schedule(ev.Name)
		}
	}
}

// capturePaths captures the given paths, reporting per-file failures without
// stopping the rest, and returns the joined failures.
func (w *watcher) capturePaths(paths []string) error {
	var errs []error
	for _, path := range paths {
		if err := w.capture(path); err != nil {
			fmt.Fprintf(os.Stderr, "[draftproof] %v\n", err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (w *watcher) countExisting() int {
	n := 0
	for _, h := range w.heads {
		n += int(h.LastSeq)
	}
	return n
}

// runWatchSession owns one watch run: resolve the root, take the exclusive
// store lock, open the store and run until ctx ends. The lock is released on
// every exit path, including startup errors.
func runWatchSession(ctx context.Context, watchArg string, debounce time.Duration, out io.Writer) error {
	dir, err := resolveWatchDir(watchArg)
	if err != nil {
		return err
	}
	lock, err := store.AcquireWatchLock(dir)
	if err != nil {
		return err
	}
	defer lock.Release()

	keyDir, err := chain.DefaultKeyDir()
	if err != nil {
		return err
	}
	keys, err := chain.LoadKeys(keyDir)
	if err != nil {
		return fmt.Errorf("未找到作者密钥——请先运行 draftproof init")
	}
	st, err := store.Open(dir)
	if err != nil {
		return err
	}
	w, err := newWatcher(dir, st, keys, debounce)
	if err != nil {
		return err
	}
	return w.runWatch(ctx, out)
}

// NewWatchCmd implements `draftproof watch <dir>`.
func NewWatchCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "watch <目录>",
		Short: "常驻监听论文目录，每次保存追加一条 ed25519 签名的哈希链快照",
		Long: "递归监听目录下的 *.docx/*.md/*.tex（跳过隐藏目录）。编辑器每次保存\n" +
			"（防抖 5 秒、同内容去重）都会追加一条签名快照到 <目录>/.draftproof/chain.jsonl，\n" +
			"写作期间零感知，草稿与密钥都不出本机。",
		Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			debounce, err := c.Flags().GetDuration("debounce")
			if err != nil {
				return err
			}
			// Ctrl-C / SIGTERM ends cleanly: stop the loop, flush pending captures.
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return runWatchSession(ctx, args[0], debounce, c.OutOrStdout())
		},
	}
	c.Flags().Duration("debounce", DefaultDebounce, "同一路径保存事件的合并等待（演示/测试可调小，如 600ms）")
	return c
}
