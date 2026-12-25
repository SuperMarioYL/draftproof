package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SuperMarioYL/draftproof/internal/chain"
	"github.com/SuperMarioYL/draftproof/internal/store"
)

func TestEndToEndInitCaptureExportVerify(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	thesis := t.TempDir()
	outDir := t.TempDir()

	// 1. init generates keys + key card under $HOME/.draftproof
	var initOut bytes.Buffer
	initCmd := NewInitCmd()
	initCmd.SetOut(&initOut)
	if err := initCmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(initOut.String(), "sha256:") {
		t.Fatalf("init must print the key card, got: %s", initOut.String())
	}
	if _, err := os.Stat(filepath.Join(home, ".draftproof", "keycard.txt")); err != nil {
		t.Fatal("keycard.txt not written")
	}
	keys, err := chain.LoadKeys(filepath.Join(home, ".draftproof"))
	if err != nil {
		t.Fatal(err)
	}

	// 2. capture saves directly through the watcher core (fsnotify covered
	// separately below) — including one duplicate save that must dedupe.
	st, err := store.Open(thesis)
	if err != nil {
		t.Fatal(err)
	}
	w, err := newWatcher(thesis, st, keys, 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	doc := filepath.Join(thesis, "thesis.md")
	saves := []string{
		"# 绪论\n",
		"# 绪论\n\n研究背景……\n",
		"# 绪论\n\n研究背景……\n（未变化的重复保存）\n",
	}
	for _, content := range saves {
		if err := os.WriteFile(doc, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := w.capture(doc); err != nil {
			t.Fatal(err)
		}
	}
	// duplicate content: re-capture the same bytes — must not append
	if err := w.capture(doc); err != nil {
		t.Fatal(err)
	}
	all, err := st.LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("expected 3 snapshots (dedupe keeps identical content out), got %d", len(all))
	}

	// 3. log prints a timeline
	var logOut bytes.Buffer
	logCmd := NewLogCmd()
	logCmd.SetOut(&logOut)
	logCmd.SetArgs([]string{thesis})
	if err := logCmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logOut.String(), "写作时间线") || !strings.Contains(logOut.String(), "thesis.md") {
		t.Fatalf("log output wrong: %s", logOut.String())
	}

	// 4. export writes .dpb + .html
	var exportOut bytes.Buffer
	exportCmd := NewExportCmd()
	exportCmd.SetOut(&exportOut)
	exportCmd.SetArgs([]string{thesis, "--out", outDir})
	if err := exportCmd.Execute(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	var dpbPath string
	sawHTML := false
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".dpb") {
			dpbPath = filepath.Join(outDir, e.Name())
		}
		if strings.HasSuffix(e.Name(), ".html") {
			sawHTML = true
		}
	}
	if dpbPath == "" || !sawHTML {
		t.Fatalf("export must produce .dpb and .html, got %v", entries)
	}
	html, err := os.ReadFile(strings.Replace(dpbPath, ".dpb", ".html", 1))
	if err != nil || !bytes.Contains(html, []byte("写作过程回执")) {
		t.Fatalf("html receipt wrong: err=%v", err)
	}

	// 5. verify PASS (exit nil)
	var verifyOut bytes.Buffer
	verifyCmd := NewVerifyCmd()
	verifyCmd.SetOut(&verifyOut)
	verifyCmd.SetArgs([]string{dpbPath})
	if err := verifyCmd.Execute(); err != nil {
		t.Fatalf("clean receipt must verify, output: %s err: %v", verifyOut.String(), err)
	}
	if !strings.Contains(verifyOut.String(), "PASS") {
		t.Fatalf("verify output missing PASS: %s", verifyOut.String())
	}

	// 6. tamper one snapshot's content hash -> verify FAIL with breakpoint
	raw, err := os.ReadFile(dpbPath)
	if err != nil {
		t.Fatal(err)
	}
	receiptJSON := string(raw)
	idx := strings.Index(receiptJSON, `"content_hash": "`)
	tampered := receiptJSON[:idx+len(`"content_hash": "`)] + "deadbeef" +
		receiptJSON[idx+len(`"content_hash": "`)+8:]
	if tampered == receiptJSON {
		t.Fatal("tamper substitution failed")
	}
	if err := os.WriteFile(dpbPath, []byte(tampered), 0o644); err != nil {
		t.Fatal(err)
	}
	var failOut bytes.Buffer
	failCmd := NewVerifyCmd()
	failCmd.SetOut(&failOut)
	failCmd.SetArgs([]string{dpbPath})
	err = failCmd.Execute()
	if !errors.Is(err, ErrVerifyFailed) {
		t.Fatalf("tampered receipt must return ErrVerifyFailed, got %v (out: %s)", err, failOut.String())
	}
	if !strings.Contains(failOut.String(), "FAIL") || !strings.Contains(failOut.String(), "断点") &&
		!strings.Contains(failOut.String(), "快照 #") {
		t.Fatalf("FAIL output must locate the break: %s", failOut.String())
	}
}

func TestWatchCapturesRealSaves(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	thesis := t.TempDir()

	if err := NewInitCmd().Execute(); err != nil {
		t.Fatal(err)
	}
	keys, err := chain.LoadKeys(filepath.Join(home, ".draftproof"))
	if err != nil {
		t.Fatal(err)
	}

	watchCmd := NewWatchCmd()
	watchCmd.SetArgs([]string{thesis, "--debounce", "150ms"})
	// run in background; kill via timeout
	done := make(chan error, 1)
	go func() { done <- watchCmd.Execute() }()

	// wait for the watcher to come up, then save twice
	time.Sleep(400 * time.Millisecond)
	doc := filepath.Join(thesis, "chapter.md")
	if err := os.WriteFile(doc, []byte("第一版\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(450 * time.Millisecond)
	if err := os.WriteFile(doc, []byte("第一版\n第二段\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// wait for debounce + capture
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, err := store.OpenExisting(thesis)
		if err == nil {
			all, err2 := st.LoadAll()
			if err2 == nil && len(all) >= 2 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("watch did not capture two saves in time (fsnotify integration)")
		}
		time.Sleep(100 * time.Millisecond)
	}

	// the snapshots must verify
	st, err := store.OpenExisting(thesis)
	if err != nil {
		t.Fatal(err)
	}
	all, err := st.LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("expected exactly 2 snapshots, got %d", len(all))
	}
	for _, s := range all {
		if err := chain.VerifySnapshot(s, keys.Public); err != nil {
			t.Fatalf("captured snapshot seq %d does not verify: %v", s.Seq, err)
		}
		if s.Path != "chapter.md" {
			t.Fatalf("unexpected path %q", s.Path)
		}
	}
	// store writes themselves must not be captured (no .jsonl matches)
	if all[0].ContentHash == all[1].ContentHash {
		t.Fatal("two different saves must produce different content hashes")
	}
}

// Regression: a save scheduled just before shutdown used to be silently
// dropped, and its debounce timer could panic sending on the closed capture
// channel. The shutdown path must flush the pending save onto the chain.
func TestShutdownFlushesPendingSave(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	thesis := t.TempDir()

	if err := NewInitCmd().Execute(); err != nil {
		t.Fatal(err)
	}
	keys, err := chain.LoadKeys(filepath.Join(home, ".draftproof"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(thesis)
	if err != nil {
		t.Fatal(err)
	}
	w, err := newWatcher(thesis, st, keys, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	doc := filepath.Join(thesis, "final.md")
	if err := os.WriteFile(doc, []byte("最后一版，停 watch 前保存\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.schedule(doc) // debounce still pending when shutdown arrives
	time.Sleep(50 * time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.runWatch(ctx, io.Discard) }()
	time.Sleep(100 * time.Millisecond) // let the loop come up
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("shutdown must end cleanly: %v", err)
	}

	all, err := st.LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 {
		t.Fatalf("shutdown must flush the pending save onto the chain, got %d snapshots", len(all))
	}
	if all[0].Path != "final.md" {
		t.Fatalf("unexpected path %q", all[0].Path)
	}
	if err := chain.VerifySnapshot(all[0], keys.Public); err != nil {
		t.Fatalf("flushed snapshot does not verify: %v", err)
	}
}

func TestParseSince(t *testing.T) {
	for _, ok := range []string{"2026-06-01", "2026-06-01 09:30", "2026-06-01 09:30:15"} {
		if _, err := parseSince(ok); err != nil {
			t.Fatalf("parseSince(%q) failed: %v", ok, err)
		}
	}
	if _, err := parseSince("June 1"); err == nil {
		t.Fatal("parseSince must reject non-ISO input")
	}
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func chainSnapshots(dir string) []chain.Snapshot {
	st, err := store.OpenExisting(dir)
	if err != nil {
		return nil
	}
	all, err := st.LoadAll()
	if err != nil {
		return nil
	}
	return all
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// startWatchForTest runs a watch session and waits until its banner is
// printed, which happens after fsnotify has registered the watched tree.
func startWatchForTest(t *testing.T, ctx context.Context, dir string, debounce time.Duration) (chan error, *syncBuffer) {
	t.Helper()
	out := &syncBuffer{}
	done := make(chan error, 1)
	go func() { done <- runWatchSession(ctx, dir, debounce, out) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(out.String(), "[draftproof] watch ") {
			return done, out
		}
		select {
		case err := <-done:
			t.Fatalf("watch exited before starting: %v", err)
		default:
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out waiting for watch to start")
	return done, out
}

func TestEligibleUsesBasename(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"/tmp/thesis/~$thesis.docx", false},
		{"~$thesis.docx", false},
		{"/tmp/thesis/~$hesis.docx", false},
		{"/tmp/thesis/thesis.docx", true},
		{"/tmp/thesis/thesis.md", true},
		{"/tmp/thesis/skip.docx.tmp", false},
	}
	for _, tc := range cases {
		if got := eligible(tc.path); got != tc.want {
			t.Errorf("eligible(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestWatchIgnoresWordLockFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	thesis := t.TempDir()
	outDir := t.TempDir()
	if err := NewInitCmd().Execute(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done, _ := startWatchForTest(t, ctx, thesis, 100*time.Millisecond)
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("watch ended with error: %v", err)
		}
	}()

	lockFile := filepath.Join(thesis, "~$thesis.docx")
	doc := filepath.Join(thesis, "thesis.docx")
	if err := os.WriteFile(lockFile, []byte("word lock"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(doc, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "first thesis.docx snapshot", func() bool {
		return len(chainSnapshots(thesis)) >= 1
	})
	if err := os.WriteFile(doc, []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "second thesis.docx snapshot", func() bool {
		return len(chainSnapshots(thesis)) >= 2
	})
	time.Sleep(250 * time.Millisecond) // let any ~$ debounce timer fire

	all := chainSnapshots(thesis)
	if len(all) != 2 {
		t.Fatalf("expected 2 snapshots, got %d: %+v", len(all), all)
	}
	docIDs := map[string]bool{}
	for _, s := range all {
		if strings.Contains(s.Path, "~$") {
			t.Fatalf("Word lock file must not be captured: %+v", s)
		}
		if s.Path != "thesis.docx" {
			t.Fatalf("unexpected snapshot path %q", s.Path)
		}
		docIDs[s.DocID] = true
	}
	if len(docIDs) != 1 {
		t.Fatalf("expected one doc_id, got %v", docIDs)
	}

	var exportOut bytes.Buffer
	exportCmd := NewExportCmd()
	exportCmd.SetOut(&exportOut)
	exportCmd.SetArgs([]string{thesis, "--out", outDir})
	if err := exportCmd.Execute(); err != nil {
		t.Fatalf("plain export without --doc must succeed: %v (%s)", err, exportOut.String())
	}
	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	sawDPB := false
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".dpb") {
			sawDPB = true
		}
	}
	if !sawDPB {
		t.Fatalf("export wrote no receipt: %v", entries)
	}
}

func TestWatchSymlinkRootCapturesSave(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := NewInitCmd().Execute(); err != nil {
		t.Fatal(err)
	}
	keys, err := chain.LoadKeys(filepath.Join(home, ".draftproof"))
	if err != nil {
		t.Fatal(err)
	}
	realDir := t.TempDir()
	linkDir := filepath.Join(t.TempDir(), "thesis-link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done, _ := startWatchForTest(t, ctx, linkDir, 100*time.Millisecond)
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("watch ended with error: %v", err)
		}
	}()

	doc := filepath.Join(realDir, "thesis.md")
	if err := os.WriteFile(doc, []byte("# 通过符号链接监听\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "snapshot captured through symlinked root", func() bool {
		return len(chainSnapshots(realDir)) >= 1
	})
	all := chainSnapshots(realDir)
	if len(all) != 1 {
		t.Fatalf("expected 1 snapshot, got %d", len(all))
	}
	if all[0].Path != "thesis.md" {
		t.Fatalf("unexpected path %q", all[0].Path)
	}
	if err := chain.VerifySnapshot(all[0], keys.Public); err != nil {
		t.Fatalf("snapshot captured through symlinked root does not verify: %v", err)
	}
	if problems := chain.ValidateChain(all, keys.Public, true); len(problems) != 0 {
		t.Fatalf("captured chain has problems: %+v", problems)
	}
}

func TestWatchFailsWhenNothingWatchable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := NewInitCmd().Execute(); err != nil {
		t.Fatal(err)
	}
	keys, err := chain.LoadKeys(filepath.Join(home, ".draftproof"))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	notADir := filepath.Join(root, "thesis.md")
	if err := os.WriteFile(notADir, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	w, err := newWatcher(notADir, st, keys, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("newWatcher should let setup fail closed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := w.runWatch(ctx, io.Discard); err == nil {
		t.Fatal("watcher setup with zero watchable directories must return an error")
	}
}

func TestSecondWatchOnSameStoreFails(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	thesis := t.TempDir()
	if err := NewInitCmd().Execute(); err != nil {
		t.Fatal(err)
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	firstDone, _ := startWatchForTest(t, ctx1, thesis, 100*time.Millisecond)

	secondDone := make(chan error, 1)
	go func() {
		secondCmd := NewWatchCmd()
		secondCmd.SetArgs([]string{thesis, "--debounce", "100ms"})
		secondCmd.SetOut(io.Discard)
		secondCmd.SetErr(io.Discard)
		secondDone <- secondCmd.Execute()
	}()
	var secondErr error
	select {
	case secondErr = <-secondDone:
	case <-time.After(3 * time.Second):
		cancel1()
		t.Fatal("second watch did not fail while the first holds the lock")
	}
	if secondErr == nil {
		cancel1()
		t.Fatal("second watch must fail while the first is running")
	}
	if !errors.Is(secondErr, store.ErrWatchLocked) || !strings.Contains(secondErr.Error(), "另一个 watch") {
		cancel1()
		t.Fatalf("second watch error = %v, want already-running error", secondErr)
	}
	if all := chainSnapshots(thesis); len(all) != 0 {
		cancel1()
		t.Fatalf("second watch appended snapshots: %+v", all)
	}

	doc := filepath.Join(thesis, "thesis.md")
	if err := os.WriteFile(doc, []byte("first watcher save\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "first watch capture", func() bool {
		return len(chainSnapshots(thesis)) >= 1
	})
	cancel1()
	if err := <-firstDone; err != nil {
		t.Fatalf("first watch shutdown error: %v", err)
	}

	ctx3, cancel3 := context.WithCancel(context.Background())
	thirdDone, _ := startWatchForTest(t, ctx3, thesis, 100*time.Millisecond)
	if err := os.WriteFile(doc, []byte("first watcher save\nsecond watcher save\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "new watch capture after lock release", func() bool {
		return len(chainSnapshots(thesis)) >= 2
	})
	cancel3()
	if err := <-thirdDone; err != nil {
		t.Fatalf("third watch shutdown error: %v", err)
	}
}

func TestCaptureReportsReadError(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	thesis := t.TempDir()
	if err := NewInitCmd().Execute(); err != nil {
		t.Fatal(err)
	}
	keys, err := chain.LoadKeys(filepath.Join(home, ".draftproof"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(thesis)
	if err != nil {
		t.Fatal(err)
	}
	w, err := newWatcher(thesis, st, keys, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}

	readable := filepath.Join(thesis, "readable.md")
	if err := os.WriteFile(readable, []byte("readable\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := w.capture(readable); err != nil {
		t.Fatalf("readable save must capture: %v", err)
	}
	if got := len(chainSnapshots(thesis)); got != 1 {
		t.Fatalf("expected 1 snapshot after readable save, got %d", got)
	}

	// A directory named like a document is unreadable on every platform.
	dirAsDoc := filepath.Join(thesis, "unreadable.md")
	if err := os.Mkdir(dirAsDoc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := w.capture(dirAsDoc); err == nil {
		t.Fatal("capture on a directory must return a read error")
	}
	if got := len(chainSnapshots(thesis)); got != 1 {
		t.Fatalf("failed capture must not append, got %d", got)
	}

	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		secret := filepath.Join(thesis, "secret.md")
		if err := os.WriteFile(secret, []byte("secret\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(secret, 0); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(secret, 0o644)
		if err := w.capture(secret); err == nil {
			t.Fatal("capture on a chmod 000 file must return a read error")
		}
		if got := len(chainSnapshots(thesis)); got != 1 {
			t.Fatalf("unreadable capture must not append, got %d", got)
		}
	}

	missing := filepath.Join(thesis, "missing.md")
	if err := w.capture(missing); err != nil {
		t.Fatalf("capture on a missing path must stay silent: %v", err)
	}
	if got := len(chainSnapshots(thesis)); got != 1 {
		t.Fatalf("missing path must not append, got %d", got)
	}
}

func TestDebounceSurfacesUnreadableSave(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	thesis := t.TempDir()
	if err := NewInitCmd().Execute(); err != nil {
		t.Fatal(err)
	}

	errLog, err := os.CreateTemp(t.TempDir(), "stderr-*")
	if err != nil {
		t.Fatal(err)
	}
	oldStderr := os.Stderr
	os.Stderr = errLog
	t.Cleanup(func() {
		os.Stderr = oldStderr
		errLog.Close()
	})

	ctx, cancel := context.WithCancel(context.Background())
	done, _ := startWatchForTest(t, ctx, thesis, 600*time.Millisecond)
	stopped := false
	stop := func() error {
		if stopped {
			return nil
		}
		stopped = true
		cancel()
		return <-done
	}
	t.Cleanup(func() { _ = stop() })

	blocked := filepath.Join(thesis, "blocked.md")
	readable := filepath.Join(thesis, "readable.md")
	if err := os.WriteFile(blocked, []byte("will become unreadable\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(readable, []byte("readable control\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Let fsnotify register both writes and arm their debounce timers, then
	// make the blocked save unreadable before the timers fire.
	time.Sleep(200 * time.Millisecond)
	if err := os.Chmod(blocked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(blocked, 0o644) })

	waitFor(t, 5*time.Second, "readable control snapshot", func() bool {
		return len(chainSnapshots(thesis)) >= 1
	})
	waitFor(t, 5*time.Second, "unreadable save stderr report", func() bool {
		b, err := os.ReadFile(errLog.Name())
		return err == nil && strings.Contains(string(b), "blocked.md")
	})
	if err := stop(); err != nil {
		t.Fatalf("clean shutdown must not fail: %v", err)
	}

	stderrBytes, err := os.ReadFile(errLog.Name())
	if err != nil {
		t.Fatal(err)
	}
	stderrOut := string(stderrBytes)
	if !strings.Contains(stderrOut, "blocked.md") || !strings.Contains(stderrOut, "读取") {
		t.Fatalf("unreadable save failure not reported to stderr: %q", stderrOut)
	}
	all := chainSnapshots(thesis)
	if len(all) != 1 || all[0].Path != "readable.md" {
		t.Fatalf("expected only the readable control snapshot, got %+v", all)
	}
}

func TestShutdownFlushFailureReturnsError(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := NewInitCmd().Execute(); err != nil {
		t.Fatal(err)
	}
	keys, err := chain.LoadKeys(filepath.Join(home, ".draftproof"))
	if err != nil {
		t.Fatal(err)
	}

	// Failure fixture: two pending saves, chain target unwritable.
	thesis := t.TempDir()
	st, err := store.Open(thesis)
	if err != nil {
		t.Fatal(err)
	}
	w, err := newWatcher(thesis, st, keys, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	pending := []string{
		filepath.Join(thesis, "final.md"),
		filepath.Join(thesis, "extra.md"),
	}
	for i, path := range pending {
		if err := os.WriteFile(path, []byte(strings.Repeat("pending\n", i+1)), 0o644); err != nil {
			t.Fatal(err)
		}
		w.schedule(path)
	}
	time.Sleep(50 * time.Millisecond)

	chainPath := filepath.Join(thesis, store.DirName, store.LogName)
	restore := func() {}
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		if err := os.Remove(chainPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(chainPath, 0o755); err != nil {
			t.Fatal(err)
		}
		restore = func() { _ = os.RemoveAll(chainPath) }
	} else {
		if err := os.Chmod(chainPath, 0o444); err != nil {
			t.Fatal(err)
		}
		restore = func() { _ = os.Chmod(chainPath, 0o644) }
	}
	defer restore()

	errLog, err := os.CreateTemp(t.TempDir(), "stderr-*")
	if err != nil {
		t.Fatal(err)
	}
	oldStderr := os.Stderr
	os.Stderr = errLog
	errLogClosed := false
	defer func() {
		os.Stderr = oldStderr
		if !errLogClosed {
			errLog.Close()
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.runWatch(ctx, io.Discard) }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	err = <-done
	if err == nil {
		t.Fatal("shutdown flush failure must return an error")
	}
	if !strings.Contains(err.Error(), "快照写入失败") {
		t.Fatalf("shutdown error = %v, want append failure", err)
	}
	stderrBytes, readErr := os.ReadFile(errLog.Name())
	if readErr != nil {
		t.Fatal(readErr)
	}
	if got := strings.Count(string(stderrBytes), "快照写入失败"); got != len(pending) {
		t.Fatalf("shutdown flush reported %d failures, want %d (every pending path attempted): %q",
			got, len(pending), string(stderrBytes))
	}

	// Control fixture: same shape with a writable store captures and verifies.
	thesis2 := t.TempDir()
	st2, err := store.Open(thesis2)
	if err != nil {
		t.Fatal(err)
	}
	w2, err := newWatcher(thesis2, st2, keys, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	doc2 := filepath.Join(thesis2, "final.md")
	if err := os.WriteFile(doc2, []byte("最后保存\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w2.schedule(doc2)
	time.Sleep(50 * time.Millisecond)

	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() { done2 <- w2.runWatch(ctx2, io.Discard) }()
	time.Sleep(100 * time.Millisecond)
	cancel2()
	if err := <-done2; err != nil {
		t.Fatalf("clean shutdown must return nil: %v", err)
	}
	all, err := st2.LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 || all[0].Path != "final.md" {
		t.Fatalf("expected one flushed snapshot for final.md, got %+v", all)
	}
	if err := chain.VerifySnapshot(all[0], keys.Public); err != nil {
		t.Fatalf("flushed snapshot does not verify: %v", err)
	}
}
