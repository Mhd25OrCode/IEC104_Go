package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/client"
)

func main() {
	msl5Host := flag.String("msl5-host", "127.0.0.1", "MSL5 IEC 104 server address to dial")
	msl5Port := flag.Int("msl5-port", 2404, "MSL5 IEC 104 server port")
	ca := flag.Uint("ca", 1, "Common Address of all outgoing commands")
	cmdInterval := flag.Duration("cmd-interval", 10*time.Second, "period of the command cycle (0 = only send-on-change)")
	cmdOnChange := flag.Bool("cmd-on-change", true, "send commands immediately (debounced) when a command value changes")
	reconnect := flag.Duration("reconnect", 2*time.Second, "delay between reconnect attempts")
	duration := flag.Duration("duration", 0, "run for this long, then exit (0 = until Ctrl+C)")
	logFrames := flag.Bool("log-frames", false, "log every ASDU sent to / received from MSL5 (TX/RX lines)")
	verbose := flag.Bool("verbose", false, "enable -log-frames plus the go-iec60870-5 library log (connection and decode diagnostics)")
	flag.Parse()

	if *ca == 0 || *ca > 0xFFFF {
		log.Fatalf("invalid -ca %d (want 1..65535)", *ca)
	}

	addr := net.JoinHostPort(*msl5Host, strconv.Itoa(*msl5Port))
	lg := logConfig{frames: *logFrames || *verbose, lib: *verbose}
	cli, snd, _, err := newClient(addr, asdu.CommonAddr(*ca), *cmdInterval, *cmdOnChange, *reconnect, lg)
	if err != nil {
		log.Fatal(err)
	}

	log.Printf("IEC 104 client dialling MSL5 at %s (CA %d, reconnect %v)", addr, *ca, *reconnect)

	ctx, cancel := context.WithCancel(context.Background())
	go connectLoop(ctx, cli, *reconnect)
	if *duration > 0 {
		go func() {
			time.Sleep(*duration)
			cancel()
		}()
	} else {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
		go func() {
			<-sig
			cancel()
		}()
	}
	<-ctx.Done()
	snd.Stop()
	_ = cli.Close()
	log.Println("client stopped")
}

// logConfig selects what the client prints. frames logs one TX/RX line per
// ASDU sent or received; lib additionally enables the go-iec60870-5 library
// log (connection events and frame decode errors).
type logConfig struct {
	frames bool
	lib    bool
}

// stdLogger adapts the library logger to stdout.
type stdLogger struct{}

func (stdLogger) Debugf(f string, a ...any) { fmt.Printf("[iec104] "+f+"\n", a...) }
func (stdLogger) Infof(f string, a ...any)  { fmt.Printf("[iec104] "+f+"\n", a...) }
func (stdLogger) Warnf(f string, a ...any)  { fmt.Printf("[iec104] "+f+"\n", a...) }
func (stdLogger) Errorf(f string, a ...any) { fmt.Printf("[iec104] "+f+"\n", a...) }

// newClient wires the IEC 104 client, the monitoring image and the command
// sender. Run connectLoop with the returned client to dial MSL5; once
// connected the library reconnects by itself.
func newClient(addr string, ca asdu.CommonAddr, interval time.Duration, onChange bool, reconnect time.Duration, lg logConfig) (*client.Client, *sender, *station, error) {
	st := newStation(lg.frames)
	// The sender needs the client and the state handler needs the sender.
	var snd *sender
	opts := []client.Option{
		client.WithHandler(st),
		client.WithReconnect(client.Reconnect{MinDelay: reconnect, MaxDelay: max(reconnect, 30*time.Second)}),
		// AutoStart sends STARTDT on connect; sends are possible once it is
		// confirmed, so the sender follows the Started state.
		client.WithStateHandler(func(state iec104.State, err error) {
			fmt.Printf("[client] %s\n", state)
			if snd == nil {
				return
			}
			if state == iec104.StateStarted {
				snd.Start()
			} else {
				snd.Stop()
			}
		}),
	}
	if lg.lib {
		var l iec60870.Logger = stdLogger{}
		opts = append(opts, client.WithLogger(l))
	}
	cli, err := client.New(addr, opts...)
	if err != nil {
		return nil, nil, nil, err
	}
	snd = newSender(cli, ca, defaultCommandPoints(), interval, onChange, lg.frames, st)
	return cli, snd, st, nil
}

// connectLoop dials until the first connection succeeds or ctx ends; the
// library's reconnect then keeps the session up.
func connectLoop(ctx context.Context, cli *client.Client, retry time.Duration) {
	for {
		err := cli.Connect(ctx)
		if err == nil || ctx.Err() != nil || errors.Is(err, iec104.ErrClosed) {
			return
		}
		fmt.Printf("[client] connect failed: %v\n", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(retry):
		}
	}
}

