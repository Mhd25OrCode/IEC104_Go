package main

import (
	"fmt"
	"sync"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
)

// The only ASDU types VK speaks, matching MSL5.
const (
	cmdSingle   = asdu.C_SC_NA_1 // 45
	cmdSetFloat = asdu.C_SE_TC_1 // 63, CP56Time2a
	cmdBitstr   = asdu.C_BO_TA_1 // 64, CP56Time2a
	monSingle   = asdu.M_SP_TB_1 // 30, CP56Time2a
	monBitstr   = asdu.M_BO_TB_1 // 33, CP56Time2a
	monFloat    = asdu.M_ME_TF_1 // 36, CP56Time2a
)

// pointKey identifies a monitored point; MSL5 rows carry their own CA/IOA.
type pointKey struct {
	CA  asdu.CommonAddr
	IOA asdu.IOA
}

// monitoringValue is the last M_* value received from MSL5 for a point.
type monitoringValue struct {
	Type    asdu.TypeID
	Value   any // bool | float32 | uint32
	Quality asdu.Quality
	Time    asdu.Timestamp // CP56Time2a with its IV/SU/GEN flags as received
	At      time.Time      // receive time
}

// confirmation records the last COT 7 / COT 10 seen for a command point.
type confirmation struct {
	Cause asdu.Cause
	At    time.Time
}

// station holds what the client learns from MSL5: the monitoring image
// (M_* frames) and command confirmations. It is read-only data; nothing
// received here ever triggers an outgoing frame.
type station struct {
	mu            sync.Mutex
	monitoring    map[pointKey]monitoringValue
	confirmations map[pointKey]confirmation
	logFrames     bool
}

func newStation(logFrames bool) *station {
	return &station{
		monitoring:    make(map[pointKey]monitoringValue),
		confirmations: make(map[pointKey]confirmation),
		logFrames:     logFrames,
	}
}

func (st *station) logf(format string, args ...any) {
	if st.logFrames {
		fmt.Printf("[client] "+format, args...)
	}
}

// Snapshot returns a copy of the monitoring image.
func (st *station) Snapshot() map[pointKey]monitoringValue {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make(map[pointKey]monitoringValue, len(st.monitoring))
	for k, v := range st.monitoring {
		out[k] = v
	}
	return out
}

// Confirmation returns the last confirmation recorded for a point.
func (st *station) Confirmation(k pointKey) (confirmation, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	c, ok := st.confirmations[k]
	return c, ok
}

// CommandValue returns the outgoing value of a command point of type t from the
// last monitoring frame received for the same CA + IOA. Only the matching
// monitoring type is reported (C_SC_NA_1 <- M_SP_TB_1, C_SE_TC_1 <- M_ME_TF_1,
// C_BO_TA_1 <- M_BO_TB_1). The image is only read: a received frame never
// triggers an outgoing frame, the value is used by the next send round.
func (st *station) CommandValue(ca asdu.CommonAddr, ioa asdu.IOA, t asdu.TypeID) (any, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	v, ok := st.monitoring[pointKey{ca, ioa}]
	if !ok {
		return nil, false
	}
	switch {
	case t == cmdSingle && v.Type == monSingle:
		b, ok := v.Value.(bool)
		return b, ok
	case t == cmdSetFloat && v.Type == monFloat:
		f, ok := v.Value.(float32)
		return f, ok
	case t == cmdBitstr && v.Type == monBitstr:
		u, ok := v.Value.(uint32)
		return u, ok
	}
	return nil, false
}

// HandleASDU implements client.Handler. Monitoring frames update the image;
// COT 7/10 of our command types are recorded as confirmations; everything
// else (including every unsupported type) is only logged with -log-frames.
// It never sends anything.
func (st *station) HandleASDU(a *asdu.ASDU) {
	switch a.Type {
	case monSingle, monBitstr, monFloat:
		st.recordMonitoring(a)
	case cmdSingle, cmdSetFloat, cmdBitstr:
		st.recordCommandFrame(a)
	default:
		st.logf("RX unsupported ASDU ignored: %v\n", a)
	}
}

func (st *station) recordMonitoring(a *asdu.ASDU) {
	for _, o := range a.Objects {
		var v monitoringValue
		var ioa asdu.IOA
		switch obj := o.(type) {
		case asdu.SinglePoint:
			ioa, v = obj.IOA, monitoringValue{Value: obj.Value, Quality: obj.Quality, Time: obj.Time}
		case asdu.Bitstring32:
			ioa, v = obj.IOA, monitoringValue{Value: obj.Value, Quality: obj.Quality, Time: obj.Time}
		case asdu.MeasuredFloat:
			ioa, v = obj.IOA, monitoringValue{Value: obj.Value, Quality: obj.Quality, Time: obj.Time}
		default:
			st.logf("RX %v: unexpected object %T ignored\n", a, o)
			continue
		}
		v.Type = a.Type
		st.put(a, ioa, v)
	}
}

func (st *station) put(a *asdu.ASDU, ioa asdu.IOA, v monitoringValue) {
	v.At = time.Now()
	st.mu.Lock()
	st.monitoring[pointKey{a.CommonAddr, ioa}] = v
	st.mu.Unlock()
	st.logf("RX %v %v CA=%d IOA=%d value=%v qds=0x%02X time=%s iv=%t\n", v.Type, a.Cause, a.CommonAddr, ioa,
		v.Value, uint8(v.Quality), v.Time.Format(time.RFC3339Nano), v.Time.Invalid)
}

// recordCommandFrame handles a received C_* frame. VK is the controlling
// station: only confirmations (COT 7/10) are expected and they are recorded,
// never executed or answered. Anything else, including COT 6, is ignored,
// because executing an echoed command would create a command loop.
func (st *station) recordCommandFrame(a *asdu.ASDU) {
	if a.Cause != asdu.CauseActivationCon && a.Cause != asdu.CauseActivationTerm {
		st.logf("RX ignored command frame: %v\n", a)
		return
	}
	for _, o := range a.Objects {
		st.mu.Lock()
		st.confirmations[pointKey{a.CommonAddr, o.Address()}] = confirmation{Cause: a.Cause, At: time.Now()}
		st.mu.Unlock()
		st.logf("RX confirmation: %v IOA=%d negative=%t\n", a, o.Address(), a.Negative)
	}
}
