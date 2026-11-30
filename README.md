# IEC 60870-5-104 Client, Go

A minimal IEC 60870-5-104 ("IEC 104") client written in Go on
[`otfabric/go-iec60870-5`](https://github.com/otfabric/go-iec60870-5) v0.10.0
(`iec104/client` transport + `asdu` codec), the same library MSL5 uses.

**MSL5 is the IEC 104 server** and listens on a port; **this program is the TCP
client that dials MSL5**, sends STARTDT, **sends control commands `C_*`** (COT 6,
three types, see below) and **receives the monitoring frames `M_*`** MSL5 sends
(COT 3), keeping them in a monitoring image keyed by CA + IOA. The client never
sends `M_*`, never answers confirmations (COT 7/10) and never answers general
interrogation, counter interrogation, read, clock sync, test or reset requests;
such frames are ignored (logged with `-log-frames`).

**Supported ASDU types (exactly six; everything else is ignored):**

| Direction | Type | Meaning |
| :-- | :-- | :-- |
| VK → MSL5 | `C_SC_NA_1` (45) | single command |
| VK → MSL5 | `C_SE_TC_1` (63) | float setpoint with CP56Time2a |
| VK → MSL5 | `C_BO_TA_1` (64) | 32-bit bitstring command with CP56Time2a |
| MSL5 → VK | `M_SP_TB_1` (30) | single point with CP56Time2a |
| MSL5 → VK | `M_BO_TB_1` (33) | 32-bit bitstring with CP56Time2a |
| MSL5 → VK | `M_ME_TF_1` (36) | float measurement with CP56Time2a |

Run exactly **one** instance per MSL5: MSL5 keeps one session ("newest wins"), so
two instances kick each other out through auto-reconnect.

## Layout

```
iec104_client/        IEC 104 client
  main.go             flags, newClient() wiring (auto STARTDT, state handler), connectLoop, shutdown
  handler.go          station (client.Handler): monitoring image (M_*), confirmations (COT 7/10)
  sender.go           command sender: C_* with COT 6, periodic + send-on-change, buildCommand()
  handler_test.go     unit tests (encode/decode round trips, image, sender with a fake transport)
  loopback_test.go    client against a real library server on 127.0.0.1
build.sh              cross-build a static linux/arm64 binary into dist/ (CGO off)
pull.sh               token-authenticated fast-forward pull from GitHub (Raspberry Pi)
deploy/               systemd unit iec104-client.service + install.sh / uninstall.sh
docs/                 architecture.md, iec104_library_bug_report.md (historical)
```

See [`docs/architecture.md`](docs/architecture.md) for the design.

## Build & run

```powershell
cd iec104_client
go build ./...        # writes .\iec104-client.exe
go test ./...         # unit + loopback tests (loopback binds 127.0.0.1 on a free port)

# dial MSL5 on the same machine, run until Ctrl+C (or pass -duration 60s)
.\iec104-client.exe -msl5-host 127.0.0.1 -msl5-port 2404 -ca 1

# same, with one line per ASDU sent to / received from MSL5 (TX/RX)
.\iec104-client.exe -msl5-host 192.168.1.10 -ca 1 -log-frames

# same, with the library's connection log
.\iec104-client.exe -msl5-host 192.168.1.10 -ca 1 -verbose
```

| Flag | Default | Meaning |
| :-- | :-- | :-- |
| `-msl5-host` | `127.0.0.1` | MSL5 address to dial |
| `-msl5-port` | `2404` | MSL5 IEC 104 port |
| `-ca` | `1` | Common Address of all outgoing commands (incoming `M_*` are keyed by their own CA) |
| `-cmd-interval` | `10s` | period of the command cycle; `0` = only send-on-change (nothing is sent on connect) |
| `-cmd-on-change` | `true` | send the commands immediately (debounced 100 ms) when a command value changes |
| `-reconnect` | `2s` | initial dial retry / reconnect delay (the library backs off up to 30 s) |
| `-duration` | `0` | run this long, then exit (`0` = until Ctrl+C / SIGTERM) |
| `-log-frames` | `false` | log one line per ASDU sent to / received from MSL5 (`TX`/`RX`) |
| `-verbose` | `false` | enable `-log-frames` plus the go-iec60870-5 library log |

The client keeps dialling until MSL5 is reachable and the library then
reconnects by itself, so MSL5 may start later or restart. Wire parameters are the
library default `asdu.IEC104` (COT 2 bytes, CA 2 bytes, IOA 3 bytes); `TESTFR`
is answered by the library.

## Commands sent (VK → MSL5)

The sender holds one command point per type. Every frame is built fresh, one
information object per ASDU (`SQ=0`), always with **COT 6**, CA = `-ca`:

| IOA | Type | Value type | Time tag |
| :-- | :-- | :-- | :-- |
| 100 | `C_SC_NA_1` | bool (execute, not select) | none |
| 302 | `C_SE_TC_1` | float32 | CP56Time2a, taken when the frame is built |
| 400 | `C_BO_TA_1` | uint32 | CP56Time2a, taken when the frame is built |

The value in this table is only the fallback. As soon as MSL5 has reported the
point, a monitoring frame for the **same CA (`-ca`) + IOA** supplies the value:

| Incoming `M_*` | Feeds |
| :-- | :-- |
| `M_SP_TB_1` (bool) | `C_SC_NA_1` |
| `M_ME_TF_1` (float32) | `C_SE_TC_1` |
| `M_BO_TB_1` (uint32) | `C_BO_TA_1` |

A received frame never triggers a send by itself; the next round carries the
updated value (the `TX` log line shows it). Commands are sent only while data
transfer is started: every `-cmd-interval`, and ≤ 100 ms after a value changed.
Send errors caused by reconnects are dropped silently, a full send window is
logged at most every 10 s.

## Monitoring received (MSL5 → VK)

`M_SP_TB_1`, `M_BO_TB_1` and `M_ME_TF_1` (including several objects per ASDU) are
stored in the monitoring image keyed by the frame's CA + IOA with value,
quality and the **CP56Time2a exactly as received** (`asdu.Timestamp`, including
the IV, SU and substituted flags; `station.Snapshot()`). All other types,
including the former `M_SP_NA_1`, `M_DP_NA_1`, `M_ME_NB_1`, `M_ME_NC_1` and
`M_IT_NA_1`, are only logged with `-log-frames`.

COT 7 / COT 10 frames of the three command types are recorded as confirmations
and neither executed nor answered, so MSL5's mirror can never re-arm the sender.

```text
[client] TX C_SC_NA_1 activation ca=1 ... CA=1 IOA=100 value=false
[client] RX M_ME_TF_1 CA=1 IOA=302 value=12.5 qds=0x00 time=2026-11-30T12:34:56.789Z iv=false
```

## Tests

`go test ./...` in `iec104_client/`:

| Test | Checks |
| :-- | :-- |
| `TestMonitoringTypesAndCP56Preserved`, `TestInvalidTimeFlagPreserved` | the three `M_*_T*` types survive an encode/decode round trip with value, quality, CP56Time2a and IV/SU flags |
| `TestUnsupportedTypesAreIgnored`, `TestConfirmationIsRecordedNotExecuted` | other types never enter the image; COT 6 is ignored, COT 7 recorded |
| `TestCommandValueMapping` | commands take the matching monitoring type for the same CA + IOA only |
| `TestBuildCommandTypesAndTime`, `TestBuildCommandRejectsBadInput`, `TestDefaultCommandPointsAreSupported` | type IDs 45/63/64 on the wire, COT 6, CP56Time2a on 63/64; every other type or a wrong value type is rejected |
| `TestSenderUsesImageValuesAndStopsCleanly`, `TestSendOnChange`, `TestSendErrorAbortsRoundWithoutPanic` | sender rounds, image values, send-on-change, Start/Stop |
| `TestFrameLogGating` | no TX/RX output at default verbosity |
| `TestLoopbackAgainstRealServer`, `TestNoCommandLoop` | real client against an MSL5-like library server: STARTDT, commands + COT 7, monitoring image with CP56Time2a, no loop, resume after server restart |

## Key implementation points

* **STARTDT comes from this side**: the library sends it on connect
  (`WithAutoStart`, default). The sender starts when the state handler reports
  `Started` and stops on any other state.
* **Fire-and-forget commands**: `Client.Send` is used instead of the blocking
  `Client.Command`, so the periodic cycle never waits for a confirmation; COT 7
  arrives through the handler and is recorded.
* **Time-tagged types are chosen by the library**: a non-zero `Time` on
  `SetpointFloat` / `BitstringCommand` yields `C_SE_TC_1` / `C_BO_TA_1`;
  `buildCommand` verifies the resulting type ID.
* **Command values follow the monitoring image**: `sender.commandValue` asks
  `station.CommandValue` before every send. Read-only lookup, never an
  RX-triggered send.

## End-to-end with MSL5

1. Enable the MSL5 server: `PUT <api>/api/iec104/server` with
   `{"enabled":true,"ipAddress":"0.0.0.0","port":2404}` (state `listening`).
2. Create an IN row (MSL5 → `M_*`, e.g. `M_ME_TF_1`, CA 1, IOA 302) and an OUT
   row (VK → `C_*`, e.g. `C_SC_NA_1`, CA 1, IOA 100) with linked channels.
3. Start `iec104-client -msl5-host <msl5-ip> -msl5-port 2404 -ca 1 -cmd-interval 10s -log-frames`.

Expected: MSL5 reports `connected`, then `active`; the client log shows the IN
row's `M_*` values; the OUT row shows the `C_*` frame with COT 7 and the linked
channel changes. This end-to-end run against a real MSL5 has **not** been done
for this migration (see `docs/architecture.md`, "Open items").

## Pull / update (`pull.sh`)

`pull.sh` pulls the latest changes from `github.com/Mhd25OrCode/IEC104_Go` into
the working copy on the Pi. The remote is HTTPS, so a GitHub **Personal Access
Token (PAT)** is required and read from a **local file that never leaves the Pi**
(nothing token-related is ever pushed to GitHub):

```bash
# one-time setup on the Pi (token is not echoed and not written to bash history)
umask 077
read -rsp 'GitHub PAT: ' TOK; printf '%s\n' "$TOK" > "$HOME/.iec104-git-token"; unset TOK
chmod 600 "$HOME/.iec104-git-token"
```

The file holds the token on a single line, with no `Bearer` prefix and no quotes
(CR/LF and surrounding whitespace are trimmed). A fine-grained token with
`Contents: Read-only` on this one repository is enough.

```bash
./pull.sh                       # token from $HOME/.iec104-git-token, branch main
./pull.sh --token-file /root/.pat
./pull.sh --branch main --dry-run
./pull.sh --stash               # keep local edits in a git stash, then pull
./pull.sh --force               # discard local edits to tracked files, then pull
./pull.sh --clone               # bootstrap an unpacked copy into a git working copy
```

Token resolution order: `--token-file <path>` → `$IEC104_GIT_TOKEN_FILE` →
`$HOME/.iec104-git-token`. The token is never written to `.git/config` (the fetch
uses an explicit `https://x-access-token:<PAT>@…` URL and then
`git merge --ff-only FETCH_HEAD`), it is redacted from all output, and the script
refuses to touch a dirty tree unless `--stash`/`--force` is given.
`.iec104-git-token` (and `*-git-token`) are listed in `.gitignore`. Since `dist/`
and `logs/` are gitignored, pulling never clobbers build artifacts or captured
logs. A non-fast-forward upstream stops the script instead of silently resetting
the tree; `--force` only discards *your own* local edits.

## Raspberry Pi CM4 / CM5 (Debian trixie, arm64) build & deploy

The deployment target is a Raspberry Pi Compute Module 4 or 5 running a
**64-bit arm64 OS** — Debian GNU/Linux 13 (trixie) arm64 for the CM5, and
Raspberry Pi OS 64-bit (Bookworm) or Debian arm64 for the CM4 — with systemd.
The CM4 is Cortex-A72 (ARMv8-A, AArch64), so the `GOARCH=arm64` binary from
`build.sh` is natively supported; a 32-bit (armhf) OS is not supported and fails
with `Exec format error` (verify with `uname -m`, which must print `aarch64`).

The client runs on the same board as MSL5. It does not listen on any port: it
dials MSL5, which owns `2404` (default `-msl5-host 127.0.0.1 -msl5-port 2404`).

### Prerequisites

Go **1.27.1** (the version pinned in `iec104_client/go.mod`) must be available.
Debian 13 ships Go 1.24, which is too old, so either:

```bash
# option A - official arm64 toolchain (recommended)
#   download from https://go.dev/dl/ and unpack to /usr/local/go
export PATH=/usr/local/go/bin:$PATH
go version    # go1.27.1 linux/arm64
```

```bash
# option B - keep Debian's Go and let it fetch the pinned toolchain on first
# build (GOTOOLCHAIN=auto is the default since Go 1.21; needs internet)
```

### Build

```bash
./build.sh
```

Builds a static arm64 ELF binary (CGO disabled, no runtime deps):

```text
dist/iec104-client
```

`file dist/iec104-client` should report `ELF 64-bit LSB executable, ARM aarch64`.
The same script works as a cross-build from Windows/WSL when a Go 1.27.1
toolchain is present.

> If the scripts lost their executable bit (e.g. copied from Windows or a ZIP),
> run `chmod +x build.sh deploy/*.sh` first.

### Install as a systemd service

```bash
sudo ./deploy/install.sh
```

The installer creates an `iec104` system user, copies the binary to
`/opt/iec104/`, installs `deploy/iec104-client.service` into
`/etc/systemd/system/`, then runs `daemon-reload` and `enable --now`. It also
removes the legacy outstation-server unit and binary (`iec104-server.service`,
`/opt/iec104/iec104-server`) left behind by older deployments of this
repository, so nothing competes for the MSL5 session.

```bash
systemctl status iec104-client
journalctl -u iec104-client -f
```

The unit runs with `Restart=always` as the non-root `iec104` user (it only makes
outgoing connections). The library reconnects by itself; the unit is the safety net.

### Smoke test (binary directly, no systemd)

```bash
./dist/iec104-client -msl5-host 127.0.0.1 -msl5-port 2404 -ca 1 -log-frames -duration 20s &
# MSL5 (or any IEC 104 server) must be listening on that port
```

### Uninstall

```bash
sudo ./deploy/uninstall.sh
```

Stops and disables the unit (plus the legacy server unit), removes the unit
files and deletes `/opt/iec104/`.

## Documentation

* [`docs/architecture.md`](docs/architecture.md) — file responsibilities,
  session lifecycle, encoding/CP56Time2a, concurrency, testing, open items.
* [`docs/iec104_library_bug_report.md`](docs/iec104_library_bug_report.md) —
  historical: defects of the former `wendy512/go-iecp5` library (no longer used).
