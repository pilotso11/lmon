package db

import (
	"context"
	"log"
	"sync"
	"time"
)

// BufferedWriter provides non-blocking, buffered writes of monitor snapshots to a Store.
// Snapshots are pushed to a channel and flushed asynchronously. If the channel is full,
// writes are silently dropped to avoid blocking the monitoring loop.
type BufferedWriter struct {
	store         Store
	ch            chan []MonitorSnapshot
	wg            sync.WaitGroup
	writeInterval time.Duration
	lastWrite     time.Time
	mu            sync.Mutex
	closeOnce     sync.Once
	closed        bool // guarded by mu; prevents send on closed channel
}

// NewBufferedWriter creates a new BufferedWriter with the given buffer size and write interval.
// The writer starts a background goroutine that drains the channel and persists snapshots.
// writeInterval controls the minimum time between accepting writes (0 = accept every write).
func NewBufferedWriter(store Store, bufferSize int, writeInterval time.Duration) *BufferedWriter {
	w := &BufferedWriter{
		store:         store,
		ch:            make(chan []MonitorSnapshot, bufferSize),
		writeInterval: writeInterval,
	}
	w.wg.Add(1)
	go w.flushLoop()
	return w
}

// Write pushes snapshots to the channel in a non-blocking fashion.
// If the write interval has not elapsed since the last accepted write, the snapshots are dropped.
// If the channel is full or closed, the snapshots are silently dropped.
func (w *BufferedWriter) Write(snapshots []MonitorSnapshot) {
	// Hold the lock through the send so Close cannot close the channel between
	// the closed check and the send. The send never blocks, so neither does Close.
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	// Check write interval
	if w.writeInterval > 0 {
		if time.Since(w.lastWrite) < w.writeInterval {
			return
		}
		w.lastWrite = time.Now()
	}

	select {
	case w.ch <- snapshots:
	default:
		// Channel full, drop silently to avoid blocking monitoring
	}
}

// flushLoop drains the channel and writes batches to the store.
func (w *BufferedWriter) flushLoop() {
	defer w.wg.Done()
	for batch := range w.ch {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := w.store.SaveSnapshots(ctx, batch); err != nil {
			log.Printf("BufferedWriter: flush error: %v", err)
		}
		cancel()
	}
}

// Close marks the writer as closed, closes the channel, and waits for all
// pending writes to complete. Safe to call multiple times.
func (w *BufferedWriter) Close() {
	w.closeOnce.Do(func() {
		w.mu.Lock()
		w.closed = true
		w.mu.Unlock()
		close(w.ch)
	})
	w.wg.Wait()
}
