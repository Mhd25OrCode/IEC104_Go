package main

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
)

// wire round-trips a through the IEC 104 encoding, as MSL5 would send it.
func wire(t *testing.T, a *asdu.ASDU) *asdu.ASDU {
	t.Helper()
	raw, err := a.Encode(asdu.IEC104)
	if err != nil {
		t.Fatalf("encode %v: %v", a, err)
	}
	got, err := asdu.Decode(raw, asdu.IEC104)
	if err != nil {
		t.Fatalf("decode %v: %v", a, err)
	}
	return got
}

var ts = time.Date(2026, 11, 30, 12, 34, 56, 789e6, time.UTC)

func monitoringFrames(ca asdu.CommonAddr, t time.Time) []*asdu.ASDU {
	return []*asdu.ASDU{
		asdu.New(asdu.CauseSpontaneous, ca, asdu.SinglePoint{IOA: 100, Value: true, Time: asdu.At(t)}),
		asdu.New(asdu.CauseSpontaneous, ca, asdu.MeasuredFloat{IOA: 302, Value: 12.5, Quality: asdu.Quality(0x10), Time: asdu.At(t)}),
		asdu.New(asdu.CauseSpontaneous, ca, asdu.Bitstring32{IOA: 400, Value: 0xDEADBEEF, Time: asdu.At(t)}),
	}
}

func TestMonitoringTypesAndCP56Preserved(t *testing.T) {
	st := newStation(false)
	frames := monitoringFrames(7, ts)
	want := []asdu.TypeID{monSingle, monFloat, monBitstr}
	for i, f := range frames {
		if f.Type != want[i] {
			t.Fatalf("frame %d type %v, want %v", i, f.Type, want[i])
		}
		st.HandleASDU(wire(t, f))
	}
	img := st.Snapshot()
	if len(img) != 3 {
		t.Fatalf("image has %d points, want 3", len(img))
	}
	for k, wantVal := range map[pointKey]any{{7, 100}: true, {7, 302}: float32(12.5), {7, 400}: uint32(0xDEADBEEF)} {
		v, ok := img[k]
		if !ok || v.Value != wantVal {
			t.Errorf("%v = %+v, want value %v", k, v, wantVal)
		}
		if !v.Time.Equal(ts) || v.Time.Invalid {
			t.Errorf("%v time %v invalid=%t, want %v", k, v.Time, v.Time.Invalid, ts)
		}
	}
	if q := img[pointKey{7, 302}].Quality; q != 0x10 {
		t.Errorf("quality %#x, want 0x10", uint8(q))
	}
}

func TestInvalidTimeFlagPreserved(t *testing.T) {
	st := newStation(false)
	f := asdu.New(asdu.CauseSpontaneous, 1, asdu.SinglePoint{IOA: 5, Value: true, Time: asdu.Timestamp{Time: ts, Invalid: true, SummerTime: true}})
	st.HandleASDU(wire(t, f))
	v := st.Snapshot()[pointKey{1, 5}]
	if !v.Time.Invalid || !v.Time.SummerTime || !v.Time.Equal(ts) {
		t.Errorf("time flags lost: %+v", v.Time)
	}
}

func TestUnsupportedTypesAreIgnored(t *testing.T) {
	st := newStation(false)
	for _, f := range []*asdu.ASDU{
		{Type: asdu.M_SP_NA_1, Cause: asdu.CauseSpontaneous, CommonAddr: 1, Objects: []asdu.InformationObject{asdu.SinglePoint{IOA: 1, Value: true}}},
		{Type: asdu.M_ME_NC_1, Cause: asdu.CauseSpontaneous, CommonAddr: 1, Objects: []asdu.InformationObject{asdu.MeasuredFloat{IOA: 2, Value: 1}}},
		asdu.New(asdu.CauseActivationCon, 1, asdu.SetpointScaled{IOA: 3, Value: 1}),
		asdu.New(asdu.CauseActivationCon, 1, asdu.DoubleCommand{IOA: 4}),
	} {
		st.HandleASDU(f)
	}
	if n := len(st.Snapshot()); n != 0 {
		t.Errorf("image has %d points from unsupported types", n)
	}
	if _, ok := st.Confirmation(pointKey{1, 3}); ok {
		t.Error("unsupported command type recorded as confirmation")
	}
}

func TestConfirmationIsRecordedNotExecuted(t *testing.T) {
	st := newStation(false)
	cmd := asdu.New(asdu.CauseActivation, 1, asdu.SingleCommand{IOA: 100, Value: true})
	st.HandleASDU(wire(t, cmd))
	if _, ok := st.Confirmation(pointKey{1, 100}); ok {
		t.Fatal("COT 6 must be ignored")
	}
	st.HandleASDU(wire(t, cmd.Reply(asdu.CauseActivationCon, false)))
	if c, ok := st.Confirmation(pointKey{1, 100}); !ok || c.Cause != asdu.CauseActivationCon {
		t.Errorf("confirmation = %+v, %v", c, ok)
	}
	if len(st.Snapshot()) != 0 {
		t.Error("a command frame must not enter the monitoring image")
	}
}

func TestCommandValueMapping(t *testing.T) {
	st := newStation(false)
	for _, f := range monitoringFrames(1, ts) {
		st.HandleASDU(wire(t, f))
	}
	for _, tc := range []struct {
		typ  asdu.TypeID
		ioa  asdu.IOA
		want any
	}{
		{cmdSingle, 100, true},
		{cmdSetFloat, 302, float32(12.5)},
		{cmdBitstr, 400, uint32(0xDEADBEEF)},
	} {
		if v, ok := st.CommandValue(1, tc.ioa, tc.typ); !ok || v != tc.want {
			t.Errorf("%v IOA %d = %v, %v; want %v", tc.typ, tc.ioa, v, ok, tc.want)
		}
	}
	if _, ok := st.CommandValue(1, 302, cmdBitstr); ok {
		t.Error("float measurement must not feed a bitstring command")
	}
	if _, ok := st.CommandValue(2, 100, cmdSingle); ok {
		t.Error("other CA must not match")
	}
}

func TestBuildCommandTypesAndTime(t *testing.T) {
	before := time.Now().Add(-time.Second)
	for _, tc := range []struct {
		p    commandPoint
		typ  asdu.TypeID
		timd bool
	}{
		{commandPoint{cmdSingle, 100, true}, asdu.C_SC_NA_1, false},
		{commandPoint{cmdSetFloat, 302, float32(-3.25)}, asdu.C_SE_TC_1, true},
		{commandPoint{cmdBitstr, 400, uint32(0x01020304)}, asdu.C_BO_TA_1, true},
	} {
		a, err := buildCommand(1, tc.p)
		if err != nil {
			t.Fatal(err)
		}
		got := wire(t, a)
		if got.Type != tc.typ || got.Cause != asdu.CauseActivation || got.Len() != 1 {
			t.Fatalf("%v: got %v", tc.typ, got)
		}
		switch o := got.First().(type) {
		case asdu.SingleCommand:
			if o.Value != true || o.IOA != 100 || o.Select {
				t.Errorf("%+v", o)
			}
		case asdu.SetpointFloat:
			if o.Value != -3.25 || o.IOA != 302 || o.Time.Invalid || o.Time.Before(before) {
				t.Errorf("%+v", o)
			}
		case asdu.BitstringCommand:
			if o.Value != 0x01020304 || o.IOA != 400 || o.Time.Invalid || o.Time.Before(before) {
				t.Errorf("%+v", o)
			}
		default:
			t.Fatalf("unexpected object %T", o)
		}
	}
}

func TestBuildCommandRejectsBadInput(t *testing.T) {
	for _, p := range []commandPoint{
		{cmdSingle, 1, float32(1)},
		{cmdSetFloat, 1, true},
		{cmdBitstr, 1, int16(1)},
		{asdu.C_SE_NC_1, 1, float32(1)},
		{asdu.C_DC_NA_1, 1, uint8(1)},
	} {
		if _, err := buildCommand(1, p); err == nil {
			t.Errorf("%v with %T accepted", p.Type, p.Value)
		}
	}
}

func TestDefaultCommandPointsAreSupported(t *testing.T) {
	pts := defaultCommandPoints()
	if len(pts) != 3 {
		t.Fatalf("%d default points, want 3", len(pts))
	}
	for _, p := range pts {
		if _, err := buildCommand(1, p); err != nil {
			t.Errorf("%v: %v", p.Type, err)
		}
	}
}

// fakeTransport records sent ASDUs.
type fakeTransport struct {
	mu   sync.Mutex
	sent []*asdu.ASDU
	err  error
}

func (f *fakeTransport) Send(_ context.Context, a *asdu.ASDU) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.sent = append(f.sent, a)
	return nil
}

func (f *fakeTransport) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

func (f *fakeTransport) last(typ asdu.TypeID) *asdu.ASDU {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.sent) - 1; i >= 0; i-- {
		if f.sent[i].Type == typ {
			return f.sent[i]
		}
	}
	return nil
}

func TestSenderUsesImageValuesAndStopsCleanly(t *testing.T) {
	st := newStation(false)
	for _, f := range monitoringFrames(1, ts) {
		st.HandleASDU(wire(t, f))
	}
	ft := &fakeTransport{}
	s := newSender(ft, 1, defaultCommandPoints(), time.Hour, false, false, st)
	s.Start()
	s.Start() // idempotent
	waitFor(t, "first round", func() bool { return ft.count() >= 3 })
	s.Stop()
	s.Stop()
	if n := ft.count(); n != 3 {
		t.Fatalf("sent %d, want exactly one round of 3", n)
	}
	if o, _ := ft.last(cmdSingle).First().(asdu.SingleCommand); !o.Value {
		t.Error("C_SC_NA_1 did not take the M_SP_TB_1 value")
	}
	if o, _ := ft.last(cmdSetFloat).First().(asdu.SetpointFloat); o.Value != 12.5 {
		t.Errorf("C_SE_TC_1 value %v, want 12.5", o.Value)
	}
	if o, _ := ft.last(cmdBitstr).First().(asdu.BitstringCommand); o.Value != 0xDEADBEEF {
		t.Errorf("C_BO_TA_1 value %#x", o.Value)
	}
}

func TestSendOnChange(t *testing.T) {
	ft := &fakeTransport{}
	s := newSender(ft, 1, defaultCommandPoints(), 0, true, false, nil)
	s.Start()
	defer s.Stop()
	time.Sleep(3 * kickDebounce)
	if ft.count() != 0 {
		t.Fatal("send-on-change must not send before a change")
	}
	if !s.Set(400, uint32(9)) || s.Set(999, uint32(1)) {
		t.Fatal("Set must report whether the point exists")
	}
	waitFor(t, "change round", func() bool { return ft.count() >= 3 })
	if o, _ := ft.last(cmdBitstr).First().(asdu.BitstringCommand); o.Value != 9 {
		t.Errorf("value %d, want 9", o.Value)
	}
}

func TestSendErrorAbortsRoundWithoutPanic(t *testing.T) {
	ft := &fakeTransport{err: context.DeadlineExceeded}
	s := newSender(ft, 1, defaultCommandPoints(), time.Hour, false, false, nil)
	s.Start()
	time.Sleep(100 * time.Millisecond)
	s.Stop()
}

func TestFrameLogGating(t *testing.T) {
	f := wire(t, monitoringFrames(1, ts)[0])
	quiet := captureStdout(t, func() { newStation(false).HandleASDU(f) })
	if quiet != "" {
		t.Errorf("logging disabled but got %q", quiet)
	}
	loud := captureStdout(t, func() { newStation(true).HandleASDU(f) })
	if !strings.Contains(loud, "M_SP_TB_1") || !strings.Contains(loud, "2026-11-30T12:34:56.789") {
		t.Errorf("log line misses type or time: %q", loud)
	}
}
