package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
)

const (
	kickDebounce = 100 * time.Millisecond
	warnInterval = 10 * time.Second
	sendTimeout  = 5 * time.Second
)

var (
	warnMu   sync.Mutex
	lastWarn time.Time
)

// logSendError reports a failed send. Not-connected / closed / not-started
// errors are expected around reconnects and are dropped silently; a full send
// window (timeout) is reported at most once per warnInterval.
func logSendError(what string, err error) {
	switch {
	case errors.Is(err, context.Canceled),
		errors.Is(err, iec104.ErrNotConnected),
		errors.Is(err, iec104.ErrNotStarted),
		errors.Is(err, iec104.ErrClosed),
		errors.Is(err, iec104.ErrConnectionLost):
		return
	case errors.Is(err, context.DeadlineExceeded):
		warnMu.Lock()
		due := time.Since(lastWarn) >= warnInterval
		if due {
			lastWarn = time.Now()
		}
		warnMu.Unlock()
		if due {
			fmt.Printf("[client] warning: send window full, %s dropped\n", what)
		}
	default:
		fmt.Printf("[client] %s send failed: %v\n", what, err)
	}
}

// commandPoint is one configured outgoing command. Value must match the type:
// bool (C_SC_NA_1), float32 (C_SE_TC_1), uint32 (C_BO_TA_1).
type commandPoint struct {
	Type  asdu.TypeID
	IOA   asdu.IOA
	Value any
}

// defaultCommandPoints covers the three command types MSL5 accepts.
func defaultCommandPoints() []commandPoint {
	return []commandPoint{
		{cmdSingle, 100, false},
		{cmdSetFloat, 302, float32(0)},
		{cmdBitstr, 400, uint32(0)},
	}
}

// transport is the part of *client.Client the sender needs.
type transport interface {
	Send(ctx context.Context, a *asdu.ASDU) error
}

// sender sends the configured commands to MSL5 (COT Activation) while the
// session is active.
type sender struct {
	conn      transport
	ca        asdu.CommonAddr
	interval  time.Duration
	onChange  bool
	logFrames bool
	image     *station // optional process image: last M_* value per CA + IOA

	mu     sync.Mutex // guards points, cancel, done
	points []commandPoint
	cancel context.CancelFunc // nil = stopped
	done   chan struct{}
	kick   chan struct{}
}

func newSender(conn transport, ca asdu.CommonAddr, points []commandPoint, interval time.Duration, onChange, logFrames bool, image *station) *sender {
	return &sender{
		conn:      conn,
		ca:        ca,
		points:    append([]commandPoint(nil), points...),
		interval:  interval,
		onChange:  onChange,
		logFrames: logFrames,
		image:     image,
		kick:      make(chan struct{}, 1),
	}
}

// Set changes the value of a configured point and, if send-on-change is
// enabled, requests a debounced send. It reports whether the point exists.
func (s *sender) Set(ioa asdu.IOA, v any) bool {
	s.mu.Lock()
	found := false
	for i := range s.points {
		if s.points[i].IOA == ioa {
			s.points[i].Value = v
			found = true
		}
	}
	s.mu.Unlock()
	if found && s.onChange {
		s.Kick()
	}
	return found
}

// Start begins sending; it is a no-op while already running.
func (s *sender) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.done = make(chan struct{})
	go s.loop(ctx, s.done)
}

// Stop ends sending and waits for the loop to exit; it is a no-op while stopped.
func (s *sender) Stop() {
	s.mu.Lock()
	cancel, done := s.cancel, s.done
	s.cancel, s.done = nil, nil
	s.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	<-done
}

// Kick requests a debounced send of all commands; it never blocks.
func (s *sender) Kick() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

func (s *sender) loop(ctx context.Context, done chan struct{}) {
	defer close(done)
	// Drop a stale kick from an earlier session: with a period the round below
	// covers it; without one, send-on-change starts from the next change.
	select {
	case <-s.kick:
	default:
	}

	var tick <-chan time.Time
	if s.interval > 0 {
		s.sendAll(ctx)
		t := time.NewTicker(s.interval)
		defer t.Stop()
		tick = t.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
			s.sendAll(ctx)
		case <-s.kick:
			select {
			case <-ctx.Done():
				return
			case <-time.After(kickDebounce):
			}
			s.sendAll(ctx)
		}
	}
}

// sendAll sends one command per point. The points are snapshotted first; the
// mutex is never held while sending. Each value comes from the monitoring image
// when MSL5 reported one for the same CA + IOA. A failed send aborts the round.
func (s *sender) sendAll(ctx context.Context) {
	s.mu.Lock()
	points := append([]commandPoint(nil), s.points...)
	s.mu.Unlock()

	for _, p := range points {
		p.Value = s.commandValue(p)
		a, err := buildCommand(s.ca, p)
		if err != nil {
			s.logf("command %v IOA=%d rejected by builder: %v\n", p.Type, p.IOA, err)
			continue
		}
		sctx, cancel := context.WithTimeout(ctx, sendTimeout)
		err = s.conn.Send(sctx, a)
		cancel()
		if err != nil {
			logSendError(p.Type.String(), err)
			return
		}
		s.logf("TX %v %v CA=%d IOA=%d value=%v\n", p.Type, a.Cause, s.ca, p.IOA, p.Value)
	}
}

// commandValue returns the value to send for p: the last monitoring value
// received from MSL5 for the same CA + IOA when it maps onto the command type,
// otherwise the configured value. Received frames never trigger a send; the
// next round picks the new value up.
func (s *sender) commandValue(p commandPoint) any {
	if s.image != nil {
		if v, ok := s.image.CommandValue(s.ca, p.IOA, p.Type); ok {
			return v
		}
	}
	return p.Value
}

func (s *sender) logf(format string, args ...any) {
	if s.logFrames {
		fmt.Printf("[client] "+format, args...)
	}
}

// buildCommand builds a fresh ASDU for p with COT Activation. C_SE_TC_1 and
// C_BO_TA_1 carry a CP56Time2a taken at build time; the library selects the
// time-tagged type from the non-zero Time.
func buildCommand(ca asdu.CommonAddr, p commandPoint) (*asdu.ASDU, error) {
	var obj asdu.InformationObject
	switch p.Type {
	case cmdSingle:
		v, ok := p.Value.(bool)
		if !ok {
			return nil, fmt.Errorf("value %T, want bool", p.Value)
		}
		obj = asdu.SingleCommand{IOA: p.IOA, Value: v}
	case cmdSetFloat:
		v, ok := p.Value.(float32)
		if !ok {
			return nil, fmt.Errorf("value %T, want float32", p.Value)
		}
		obj = asdu.SetpointFloat{IOA: p.IOA, Value: v, Time: asdu.Now()}
	case cmdBitstr:
		v, ok := p.Value.(uint32)
		if !ok {
			return nil, fmt.Errorf("value %T, want uint32", p.Value)
		}
		obj = asdu.BitstringCommand{IOA: p.IOA, Value: v, Time: asdu.Now()}
	default:
		return nil, fmt.Errorf("unsupported command type %v", p.Type)
	}
	a := asdu.New(asdu.CauseActivation, ca, obj)
	if a.Type != p.Type {
		return nil, fmt.Errorf("built %v, want %v", a.Type, p.Type)
	}
	return a, nil
}
