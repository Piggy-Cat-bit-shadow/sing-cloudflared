package transport

import (
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/quic-go"
)

type upNextCloseTrackingReader struct {
	closed atomic.Bool
}

func (r *upNextCloseTrackingReader) Read([]byte) (int, error) { return 0, io.EOF }
func (r *upNextCloseTrackingReader) Close() error             { r.closed.Store(true); return nil }

func upNextWaitNotify(t *testing.T, what string, notified <-chan struct{}) {
	t.Helper()
	select {
	case <-notified:
	case <-time.After(time.Second):
		t.Fatal(what)
	}
}

// upNextNotifyRecorder counts every callback without blocking in the callback.
// A quietly buffered channel alone could hide an extra callback, so assertions
// inspect the atomic count and also wait a short quiet period after cancellation.
type upNextNotifyRecorder struct {
	count    atomic.Int32
	notified chan struct{}
}

func newUPNextNotifyRecorder() *upNextNotifyRecorder {
	return &upNextNotifyRecorder{notified: make(chan struct{}, 1)}
}

func (r *upNextNotifyRecorder) callback() {
	r.count.Add(1)
	select {
	case r.notified <- struct{}{}:
	default:
	}
}

func upNextAssertExactlyOnce(t *testing.T, what string, recorder *upNextNotifyRecorder) {
	t.Helper()
	upNextWaitNotify(t, what+" was not notified", recorder.notified)
	time.Sleep(50 * time.Millisecond)
	if got := recorder.count.Load(); got != 1 {
		t.Fatalf("%s notification count=%d, want exactly 1", what, got)
	}
}

type upNextNotifyQUICStream struct {
	ctx    context.Context
	cancel context.CancelFunc
}

func (s *upNextNotifyQUICStream) Read([]byte) (int, error)        { return 0, io.EOF }
func (s *upNextNotifyQUICStream) Write(p []byte) (int, error)     { return len(p), nil }
func (s *upNextNotifyQUICStream) Context() context.Context        { return s.ctx }
func (s *upNextNotifyQUICStream) CancelRead(quic.StreamErrorCode) {}
func (s *upNextNotifyQUICStream) CancelWrite(quic.StreamErrorCode) {
}
func (s *upNextNotifyQUICStream) SetWriteDeadline(time.Time) error { return nil }
func (s *upNextNotifyQUICStream) Close() error                     { s.cancel(); return nil }

func TestUPNextHTTP2DataStreamNotifyCloseOnCancelAndClose(t *testing.T) {
	// Actual HTTP2DataStream producer: parent/request cancellation reaches the watcher exactly once.
	parent, cancelParent := context.WithCancel(context.Background())
	streamCtx, cancelStream := context.WithCancel(parent)
	t.Cleanup(cancelStream)
	reader := &upNextCloseTrackingReader{}
	stream := &HTTP2DataStream{ctx: streamCtx, cancel: cancelStream, reader: reader}
	recorder := newUPNextNotifyRecorder()
	stream.NotifyClose(recorder.callback)
	cancelParent()
	upNextAssertExactlyOnce(t, "HTTP2DataStream parent cancellation", recorder)
	cancelStream() // repeated cancellation remains idempotent for the watcher.
	if got := recorder.count.Load(); got != 1 {
		t.Fatalf("HTTP2DataStream repeated cancellation notification count=%d, want 1", got)
	}

	// Explicit Close cancels its derived context and closes its reader; repeated Close is idempotent.
	ctx, cancel := context.WithCancel(context.Background())
	ownReader := &upNextCloseTrackingReader{}
	own := &HTTP2DataStream{ctx: ctx, cancel: cancel, reader: ownReader}
	closedRecorder := newUPNextNotifyRecorder()
	own.NotifyClose(closedRecorder.callback)
	if err := own.Close(); err != nil {
		t.Fatal(err)
	}
	if err := own.Close(); err != nil {
		t.Fatal(err)
	}
	upNextAssertExactlyOnce(t, "HTTP2DataStream Close", closedRecorder)
	if !ownReader.closed.Load() {
		t.Fatal("HTTP2DataStream Close did not close reader")
	}
	select {
	case <-ctx.Done():
	default:
		t.Fatal("HTTP2DataStream Close did not cancel its stream context")
	}
}

func TestUPNextQUICStreamReadWriteCloserNotifyCloseOnCancelAndClose(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	handle := &upNextNotifyQUICStream{ctx: ctx, cancel: cancel}
	stream := NewStreamReadWriteCloser(handle)
	recorder := newUPNextNotifyRecorder()
	stream.NotifyClose(recorder.callback)
	cancel()
	upNextAssertExactlyOnce(t, "QUIC streamReadWriteCloser context cancellation", recorder)
	cancel() // repeated cancellation remains idempotent for the watcher.
	if got := recorder.count.Load(); got != 1 {
		t.Fatalf("QUIC streamReadWriteCloser repeated cancellation notification count=%d, want 1", got)
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	handle2 := &upNextNotifyQUICStream{ctx: ctx2, cancel: cancel2}
	stream2 := NewStreamReadWriteCloser(handle2)
	closedRecorder := newUPNextNotifyRecorder()
	stream2.NotifyClose(closedRecorder.callback)
	if err := stream2.Close(); err != nil {
		t.Fatal(err)
	}
	if err := stream2.Close(); err != nil {
		t.Fatal(err)
	}
	upNextAssertExactlyOnce(t, "QUIC streamReadWriteCloser Close", closedRecorder)
}
