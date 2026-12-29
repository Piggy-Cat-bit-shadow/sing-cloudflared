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

type upNextNotifyQUICStream struct {
	ctx    context.Context
	cancel context.CancelFunc
}

func (s *upNextNotifyQUICStream) Read([]byte) (int, error)         { return 0, io.EOF }
func (s *upNextNotifyQUICStream) Write(p []byte) (int, error)      { return len(p), nil }
func (s *upNextNotifyQUICStream) Context() context.Context         { return s.ctx }
func (s *upNextNotifyQUICStream) CancelRead(quic.StreamErrorCode)  {}
func (s *upNextNotifyQUICStream) CancelWrite(quic.StreamErrorCode) {}
func (s *upNextNotifyQUICStream) SetWriteDeadline(time.Time) error { return nil }
func (s *upNextNotifyQUICStream) Close() error                     { s.cancel(); return nil }

func TestUPNextHTTP2DataStreamNotifyCloseOnCancelAndClose(t *testing.T) {
	// Actual HTTP2DataStream producer: parent/request cancellation reaches the watcher.
	parent, cancelParent := context.WithCancel(context.Background())
	streamCtx, cancelStream := context.WithCancel(parent)
	t.Cleanup(cancelStream)
	reader := &upNextCloseTrackingReader{}
	stream := &HTTP2DataStream{ctx: streamCtx, cancel: cancelStream, reader: reader}
	notified := make(chan struct{}, 1)
	stream.NotifyClose(func() { notified <- struct{}{} })
	cancelParent()
	upNextWaitNotify(t, "HTTP2DataStream NotifyClose did not observe parent/request context cancellation", notified)

	// Explicit Close must cancel its derived stream context and close its reader.
	ctx, cancel := context.WithCancel(context.Background())
	ownReader := &upNextCloseTrackingReader{}
	own := &HTTP2DataStream{ctx: ctx, cancel: cancel, reader: ownReader}
	closedNotify := make(chan struct{}, 1)
	own.NotifyClose(func() { closedNotify <- struct{}{} })
	if err := own.Close(); err != nil {
		t.Fatal(err)
	}
	upNextWaitNotify(t, "HTTP2DataStream NotifyClose did not observe Close cancellation", closedNotify)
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
	notified := make(chan struct{}, 1)
	stream.NotifyClose(func() { notified <- struct{}{} })
	cancel()
	upNextWaitNotify(t, "QUIC streamReadWriteCloser NotifyClose did not observe stream context cancellation", notified)

	ctx2, cancel2 := context.WithCancel(context.Background())
	handle2 := &upNextNotifyQUICStream{ctx: ctx2, cancel: cancel2}
	stream2 := NewStreamReadWriteCloser(handle2)
	closedNotify := make(chan struct{}, 1)
	stream2.NotifyClose(func() { closedNotify <- struct{}{} })
	if err := stream2.Close(); err != nil {
		t.Fatal(err)
	}
	upNextWaitNotify(t, "QUIC streamReadWriteCloser NotifyClose did not observe Close", closedNotify)
}
