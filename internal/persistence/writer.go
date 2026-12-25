package persistence

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/crypto"
	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/google/uuid"
)

// Options configures a SequentialJSONWriter.
type Options struct {
	FilePath       string
	Debounce       time.Duration
	EncryptionKey  string
	GetSnapshot    func() any
	OnWriteFailure func(err error)
}

type queueTask struct {
	fn   func() error
	done chan error
}

// SequentialJSONWriter serializes debounced and immediate atomic JSON writes
// (with optional AES-256-GCM encryption and checkpoint ordering) to a single target file.
type SequentialJSONWriter struct {
	opts Options
	log  *logger.Logger

	mu         sync.Mutex
	timer      *time.Timer
	suspended  bool
	retired    bool
	writeError error
	closed     bool

	queue chan queueTask
	wg    sync.WaitGroup
}

func NewSequentialJSONWriter(opts Options) *SequentialJSONWriter {
	w := &SequentialJSONWriter{
		opts:  opts,
		log:   logger.New("SequentialJsonWriter"),
		queue: make(chan queueTask, 256),
	}
	w.wg.Add(1)
	go w.loop()
	return w
}

func (w *SequentialJSONWriter) loop() {
	defer w.wg.Done()
	for task := range w.queue {
		err := task.fn()
		if task.done != nil {
			task.done <- err
		}
	}
}

// Schedule schedules a debounced write of GetSnapshot().
func (w *SequentialJSONWriter) Schedule() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.retired || w.suspended || w.closed {
		return
	}
	if w.opts.Debounce <= 0 {
		w.enqueueWriteLocked(nil)
		return
	}
	if w.timer != nil {
		w.timer.Stop()
	}
	w.timer = time.AfterFunc(w.opts.Debounce, func() {
		w.mu.Lock()
		w.timer = nil
		if !w.retired && !w.suspended && !w.closed {
			w.enqueueWriteLocked(nil)
		}
		w.mu.Unlock()
	})
}

func (w *SequentialJSONWriter) enqueueWriteLocked(done chan error) {
	w.queue <- queueTask{
		fn:   w.performWrite,
		done: done,
	}
}

func (w *SequentialJSONWriter) performWrite() error {
	w.mu.Lock()
	if w.retired {
		w.mu.Unlock()
		return nil
	}
	w.mu.Unlock()

	snap := w.opts.GetSnapshot()
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		w.recordError(err)
		return err
	}
	payload := string(data)
	if w.opts.EncryptionKey != "" {
		payload, err = crypto.EncryptData(payload, w.opts.EncryptionKey)
		if err != nil {
			w.recordError(err)
			return err
		}
	}

	if err := WriteAtomically(w.opts.FilePath, []byte(payload), w.opts.OnWriteFailure); err != nil {
		w.recordError(err)
		return err
	}
	// The file now holds everything, so an earlier failure no longer matters.
	w.mu.Lock()
	w.writeError = nil
	w.mu.Unlock()
	return nil
}

func (w *SequentialJSONWriter) recordError(err error) {
	w.mu.Lock()
	w.writeError = err
	w.mu.Unlock()
	if w.opts.OnWriteFailure != nil {
		w.opts.OnWriteFailure(err)
	}
	w.log.Error(fmt.Sprintf("Failed writing %s: %v", w.opts.FilePath, err))
}

// ScheduleCheckpoint runs fn sequentially on the same FIFO queue as writes,
// cancelling any pending debounce timer so stale snapshots do not overwrite checkpointed state.
func (w *SequentialJSONWriter) ScheduleCheckpoint(fn func() error) error {
	w.mu.Lock()
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	if w.closed {
		w.mu.Unlock()
		return fmt.Errorf("writer is closed")
	}
	done := make(chan error, 1)
	w.queue <- queueTask{
		fn:   fn,
		done: done,
	}
	w.mu.Unlock()
	return <-done
}

// Flush cancels any active debounce timer, enqueues an immediate write (unless retired/suspended),
// waits for the queue to drain, and returns any recorded write error when strict is true.
func (w *SequentialJSONWriter) Flush(strict bool) error {
	w.mu.Lock()
	hasTimer := false
	if w.timer != nil {
		hasTimer = w.timer.Stop()
		w.timer = nil
	}
	if w.closed {
		err := w.writeError
		w.mu.Unlock()
		if strict && err != nil {
			return err
		}
		return nil
	}
	done := make(chan error, 1)
	if !w.retired && !w.suspended {
		w.enqueueWriteLocked(done)
	} else if hasTimer && !w.retired {
		w.enqueueWriteLocked(done)
	} else {
		// Barrier no-op to drain in-flight tasks
		w.queue <- queueTask{
			fn:   func() error { return nil },
			done: done,
		}
	}
	w.mu.Unlock()

	err := <-done
	if strict {
		if err != nil {
			return err
		}
		w.mu.Lock()
		wErr := w.writeError
		w.mu.Unlock()
		return wErr
	}
	return nil
}

// Quiesce flushes pending writes and suspends future scheduled writes until Resume() or Retire().
func (w *SequentialJSONWriter) Quiesce() error {
	w.mu.Lock()
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	w.suspended = true
	done := make(chan error, 1)
	if !w.retired && !w.closed {
		w.enqueueWriteLocked(done)
	} else {
		done <- nil
	}
	w.mu.Unlock()
	return <-done
}

// Resume re-enables scheduled writes after a rolled-back retirement.
func (w *SequentialJSONWriter) Resume() {
	w.mu.Lock()
	w.suspended = false
	w.mu.Unlock()
}

// Retire permanently fences this writer against any further writes.
func (w *SequentialJSONWriter) Retire() {
	w.mu.Lock()
	w.retired = true
	w.suspended = true
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	w.mu.Unlock()
}

// Close flushes and stops the background worker goroutine.
func (w *SequentialJSONWriter) Close() {
	_ = w.Flush(false)
	w.mu.Lock()
	if !w.closed {
		w.closed = true
		if w.timer != nil {
			w.timer.Stop()
			w.timer = nil
		}
		close(w.queue)
	}
	w.mu.Unlock()
	w.wg.Wait()
}

// WriteAtomically writes bytes to a 0600 exclusive temp file in the target directory,
// fsyncs the descriptor, renames atomically over filePath, and best-effort fsyncs the parent directory.
func WriteAtomically(filePath string, content []byte, onDirSyncFailure func(error)) error {
	dir := filepath.Dir(filePath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	base := filepath.Base(filePath)
	tmpPath := filepath.Join(dir, fmt.Sprintf(".%s.%d.%s.tmp", base, os.Getpid(), uuid.NewString()))

	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	writeErr := func() error {
		if _, err := f.Write(content); err != nil {
			return err
		}
		if err := f.Sync(); err != nil {
			return err
		}
		return f.Close()
	}()
	if writeErr != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return writeErr
	}

	if err := os.Rename(tmpPath, filePath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}

	if dirFd, err := os.Open(dir); err == nil {
		if syncErr := dirFd.Sync(); syncErr != nil && onDirSyncFailure != nil {
			onDirSyncFailure(syncErr)
		}
		_ = dirFd.Close()
	} else if onDirSyncFailure != nil {
		onDirSyncFailure(err)
	}
	return nil
}

// SyncDir fsyncs a directory path and returns any error.
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
