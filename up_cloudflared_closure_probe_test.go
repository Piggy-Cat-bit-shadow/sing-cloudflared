package cloudflared

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

// upClosureProbeStream is a fake tunnel stream with an observable close
// notification, matching the capability exposed by the canonical transport
// stream types. Its read side can reach clean EOF (peer half-close) while its
// write side remains available for an origin response.
type upClosureProbeStream struct {
	reqR  *io.PipeReader
	reqW  *io.PipeWriter
	respR *io.PipeReader
	respW *io.PipeWriter

	mu      sync.Mutex
	closed  bool
	onClose []func()
}

func newUPClosureProbeStream() *upClosureProbeStream {
	reqR, reqW := io.Pipe()
	respR, respW := io.Pipe()
	return &upClosureProbeStream{reqR: reqR, reqW: reqW, respR: respR, respW: respW}
}

func (s *upClosureProbeStream) Read(p []byte) (int, error)  { return s.reqR.Read(p) }
func (s *upClosureProbeStream) Write(p []byte) (int, error) { return s.respW.Write(p) }

func (s *upClosureProbeStream) NotifyClose(callback func()) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		callback()
		return
	}
	s.onClose = append(s.onClose, callback)
	s.mu.Unlock()
}

func (s *upClosureProbeStream) Close() error {
	var callbacks []func()
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		callbacks = append(callbacks, s.onClose...)
		s.onClose = nil
	}
	s.mu.Unlock()
	_ = s.reqR.Close()
	_ = s.respW.Close()
	for _, callback := range callbacks {
		callback()
	}
	return nil
}

// Probe: the tunnel peer half-closes its request direction, then the local
// TCP origin sends its response. A relay must half-close origin's write side
// but must not tear the origin connection down while the tunnel remains open
// for this response. Base streamConn hides the tunnel's NotifyClose capability,
// so sing's CopyConn treats it as non-duplex and closes both sides immediately
// after the read EOF. Canonical streamConn.Upstream exposes NotifyClose and
// waits for actual tunnel closure, so the origin tail survives.
func TestUPCloudflaredHalfClosePreservesOriginTail(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	const request = "request-before-half-close"
	const tail = "origin-tail-after-tunnel-read-EOF"
	sawEOF := make(chan error, 1)
	allowReply := make(chan struct{})
	originWrite := make(chan error, 1)
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			sawEOF <- acceptErr
			return
		}
		defer conn.Close()
		buf := make([]byte, 128)
		var received []byte
		for {
			n, readErr := conn.Read(buf)
			received = append(received, buf[:n]...)
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				sawEOF <- readErr
				return
			}
		}
		if string(received) != request {
			sawEOF <- fmt.Errorf("origin request=%q", received)
			return
		}
		sawEOF <- nil
		<-allowReply
		_, writeErr := conn.Write([]byte(tail))
		originWrite <- writeErr
	}()

	serviceInstance := newSpecialServiceWithHandler(t, N.SystemDialer)
	tunnel := newUPClosureProbeStream()
	defer tunnel.Close()
	respWriter := &fakeConnectResponseWriter{done: make(chan struct{})}
	handlerDone := make(chan struct{})
	go func() {
		serviceInstance.handleTCPStream(context.Background(), tunnel, respWriter, M.ParseSocksaddr(listener.Addr().String()))
		close(handlerDone)
	}()
	select {
	case <-respWriter.done:
	case <-time.After(2 * time.Second):
		t.Fatal("connect response timeout")
	}
	if respWriter.err != nil {
		t.Fatal(respWriter.err)
	}
	if _, err = tunnel.reqW.Write([]byte(request)); err != nil {
		t.Fatal(err)
	}
	if err = tunnel.reqW.Close(); err != nil { // half-close tunnel->origin; tunnel still writable
		t.Fatal(err)
	}
	select {
	case err = <-sawEOF:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("origin did not observe relay CloseWrite after tunnel read EOF")
	}

	// With the base wrapper, the relay closes as soon as it sees read EOF; it
	// should instead wait for an actual NotifyClose from the still-writable tunnel.
	select {
	case <-handlerDone:
		t.Fatal("premature relay close after tunnel half-close: origin response direction was torn down before reply")
	case <-time.After(150 * time.Millisecond):
	}

	close(allowReply)
	select {
	case err = <-originWrite:
		if err != nil {
			t.Fatalf("origin response write failed after tunnel half-close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("origin write blocked")
	}
	gotCh := make(chan []byte, 1)
	errCh := make(chan error, 1)
	go func() {
		got, readErr := io.ReadAll(tunnel.respR)
		if readErr != nil {
			errCh <- readErr
			return
		}
		gotCh <- got
	}()
	select {
	case got := <-gotCh:
		if string(got) != tail {
			t.Fatalf("origin tail=%q want %q", got, tail)
		}
	case err = <-errCh:
		t.Fatal(err)
	case <-time.After(2 * time.Second):
		t.Fatal("origin tail did not reach tunnel")
	}
	select {
	case <-handlerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not finish after origin close")
	}
}
