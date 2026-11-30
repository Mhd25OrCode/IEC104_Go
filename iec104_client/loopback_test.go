package main

import (
	"context"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/server"
)

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	fn()
	_ = w.Close()
	os.Stdout = old
	out, _ := io.ReadAll(r)
	return string(out)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// msl5LikeServer mimics MSL5: it accepts the three command types with COT 6,
// confirms them with COT 7 and refuses every other command type.
type msl5LikeServer struct {
	mu      sync.Mutex
	cmds    []*asdu.ASDU
	session *server.Session
	srv     *server.Server
}

func (h *msl5LikeServer) handle(s *server.Session, req *asdu.ASDU) {
	if req.Cause != asdu.CauseActivation {
		return
	}
	h.mu.Lock()
	h.cmds = append(h.cmds, req)
	h.mu.Unlock()
	_ = s.Confirm(req)
}

func (h *msl5LikeServer) reject(s *server.Session, req *asdu.ASDU) {
	_ = s.Reject(req, asdu.CauseUnknownType)
}

func (h *msl5LikeServer) total() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.cmds)
}

func (h *msl5LikeServer) last(typ asdu.TypeID) *asdu.ASDU {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := len(h.cmds) - 1; i >= 0; i-- {
		if h.cmds[i].Type == typ {
			return h.cmds[i]
		}
	}
	return nil
}

func (h *msl5LikeServer) current() *server.Session {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.session
}

func startMSL5LikeServer(t *testing.T, addr string) *msl5LikeServer {
	t.Helper()
	h := &msl5LikeServer{}
	mux := server.NewMux()
	mux.HandleFunc(cmdSingle, h.handle)
	mux.HandleFunc(cmdSetFloat, h.handle)
	mux.HandleFunc(cmdBitstr, h.handle)
	srv, err := server.New(mux, server.WithCommonAddrs(1),
		server.WithStateHandler(func(s *server.Session, state iec104.State, _ error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			if state == iec104.StateStarted {
				h.session = s
			}
		}))
	if err != nil {
		t.Fatal(err)
	}
	h.srv = srv
	var ln net.Listener
	for i := 0; i < 50; i++ {
		if ln, err = net.Listen("tcp", addr); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return h
}

func startClient(t *testing.T, addr string, interval time.Duration) (*sender, *station) {
	t.Helper()
	cli, snd, st, err := newClient(addr, 1, interval, false, 100*time.Millisecond, logConfig{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go connectLoop(ctx, cli, 100*time.Millisecond)
	t.Cleanup(func() {
		cancel()
		_ = cli.Close()
		snd.Stop()
	})
	return snd, st
}

// TestLoopbackAgainstRealServer runs the real client wiring against the
// library's server: STARTDT, one round of the three command types with
// CP56Time2a, monitoring frames into the image, command values taken from the
// image, no command loop after the COT 7 confirmations, and resume after the
// server restarts.
func TestLoopbackAgainstRealServer(t *testing.T) {
	addr := freeAddr(t)
	h := startMSL5LikeServer(t, addr)

	const interval = 300 * time.Millisecond
	_, st := startClient(t, addr, interval)

	points := len(defaultCommandPoints())
	waitFor(t, "first command round", func() bool { return h.total() >= points })
	for _, typ := range []asdu.TypeID{asdu.C_SC_NA_1, asdu.C_SE_TC_1, asdu.C_BO_TA_1} {
		if h.last(typ) == nil {
			t.Errorf("server never received %v", typ)
		}
	}
	if o, ok := h.last(asdu.C_SE_TC_1).First().(asdu.SetpointFloat); !ok || o.Time.IsZero() || o.Time.Invalid {
		t.Errorf("C_SE_TC_1 lacks a valid CP56Time2a: %+v", o)
	}

	waitFor(t, "session", func() bool { return h.current() != nil })
	for _, f := range monitoringFrames(1, ts) {
		if err := h.current().Send(context.Background(), f); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "monitoring image", func() bool { return len(st.Snapshot()) == 3 })
	if v := st.Snapshot()[pointKey{1, 302}]; !v.Time.Equal(ts) || v.Value != float32(12.5) {
		t.Errorf("image point %+v lost value or CP56Time2a", v)
	}
	waitFor(t, "confirmation recorded", func() bool {
		_, ok := st.Confirmation(pointKey{1, 100})
		return ok
	})
	waitFor(t, "command value from the monitoring image", func() bool {
		o, ok := h.last(asdu.C_BO_TA_1).First().(asdu.BitstringCommand)
		return ok && o.Value == 0xDEADBEEF
	})

	// Confirmations must not trigger extra commands: only whole rounds arrive.
	time.Sleep(3 * interval)
	if n := h.total(); n%points != 0 {
		t.Errorf("server received %d commands, want a multiple of %d (command loop?)", n, points)
	}

	_ = h.srv.Close()
	h2 := startMSL5LikeServer(t, addr)
	waitFor(t, "commands after reconnect", func() bool { return h2.total() >= points })
}

// TestNoCommandLoop: with a long period only the initial round is sent, even
// though the server confirms every command.
func TestNoCommandLoop(t *testing.T) {
	addr := freeAddr(t)
	h := startMSL5LikeServer(t, addr)
	startClient(t, addr, time.Hour)

	points := len(defaultCommandPoints())
	waitFor(t, "initial round", func() bool { return h.total() >= points })
	time.Sleep(time.Second)
	if got := h.total(); got != points {
		t.Fatalf("server received %d commands, want exactly %d", got, points)
	}
}
