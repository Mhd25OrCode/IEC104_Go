# IEC 60870-5-104 Client — Architecture

Design notes for [`iec104_client/`](../iec104_client) (see also the root
[`README.md`](../README.md)).

- **Library:** [`otfabric/go-iec60870-5`](https://github.com/otfabric/go-iec60870-5)
  v0.10.0 (`iec104/client` transport, `asdu` codec), the same library MSL5 uses.
  Go 1.27.1, module `github.com/alfas/iec104-client`. `wendy512/go-iecp5` is no
  longer used anywhere in the code.
- **Transport:** this program is the **TCP client**. It dials MSL5 (IEC 104
  server, default port 2404) and reconnects forever.
- **Role:** on the application level the client is the *controlling* side: it
  sends `C_*` commands and receives MSL5's `M_*` monitoring frames.

## 1. Scope: six ASDU types

```text
  VK (this repo)                                     MSL5 (IEC 104 server)
      ── TCP connect / STARTDT act ─────────────────►
      ◄─ STARTDT con ────────────────────────────────
      ── C_SC_NA_1 / C_SE_TC_1 / C_BO_TA_1  COT 6 ──►
      ◄─ same types, COT 7 (confirmation) ───────────
      ◄─ M_SP_TB_1 / M_BO_TB_1 / M_ME_TF_1 ──────────   stored in the image by CA + IOA
```

| Type | ID | Direction | Library object |
| :-- | :-- | :-- | :-- |
| `C_SC_NA_1` | 45 | VK → MSL5 | `asdu.SingleCommand` (no time) |
| `C_SE_TC_1` | 63 | VK → MSL5 | `asdu.SetpointFloat` with `Time` |
| `C_BO_TA_1` | 64 | VK → MSL5 | `asdu.BitstringCommand` with `Time` |
| `M_SP_TB_1` | 30 | MSL5 → VK | `asdu.SinglePoint` |
| `M_BO_TB_1` | 33 | MSL5 → VK | `asdu.Bitstring32` |
| `M_ME_TF_1` | 36 | MSL5 → VK | `asdu.MeasuredFloat` |

Every other type (including all former `_NA_1` monitoring types, `C_DC`, `C_RC`,
`C_SE_NA/NB/NC`, `C_BO_NA`, interrogation, read, clock sync, test, reset) is
neither sent nor stored; received ones are only logged with `-log-frames`.

## 2. Files

| File | Responsibility |
| :-- | :-- |
| `main.go` | flags, `newClient()` wiring (options, state handler → sender Start/Stop), `connectLoop()` initial dialling, shutdown |
| `handler.go` | `station` (implements `client.Handler`): monitoring image keyed by CA + IOA, recorded confirmations, `CommandValue` (image → command value), type constants |
| `sender.go` | `sender`: command points, Start/Stop/Kick/Set, `sendAll`, `buildCommand`, send-error handling |
| `handler_test.go`, `loopback_test.go` | unit tests and loopback tests against an MSL5-like `server.Server` |

## 3. Session lifecycle

1. `client.New` with `WithHandler`, `WithReconnect` and `WithStateHandler`;
   `connectLoop` calls `Connect` until the first success (MSL5 may start later),
   after that the library reconnects with exponential backoff.
2. `WithAutoStart` (library default) sends STARTDT on every (re)connect.
3. The state handler starts the sender on `StateStarted` and stops it on any other
   state. `Start`/`Stop` are idempotent; `Stop` cancels the in-flight `Send`
   and waits for the loop.
4. Received ASDUs reach `station.HandleASDU` on the library's dispatcher
   goroutine; it never blocks and never sends.
5. `-log-frames` prints one `TX`/`RX` line per ASDU; `-verbose` adds the library
   log through a stdout `Logger`.

## 4. Encoding, decoding and CP56Time2a

* Wire layout is `asdu.IEC104` (COT 2, CA 2, IOA 3 bytes), the client default.
* The library picks the type ID from the object: a non-zero `Time` on
  `SetpointFloat` / `BitstringCommand` gives `C_SE_TC_1` / `C_BO_TA_1`.
  `buildCommand` checks the resulting type and rejects unsupported types and
  mismatching value types.
* Command time tags are `asdu.Now()` at build time (a command's time is when it
  was issued; the monitoring time is not replayed into commands).
* Monitoring time tags are stored as the decoded `asdu.Timestamp`, so the
  millisecond value and the IV / SU / substituted flags survive. A CP56Time2a
  that is out of range decodes to zero time with `Invalid` set.
* Sends use `Client.Send` (fire and forget) with a 5 s timeout, because the
  blocking `Client.Command` would stall the periodic cycle on a missing COT 7.
  Confirmations arrive via the handler and are only recorded.

## 5. Monitoring image, sender and concurrency

* `station.CommandValue` maps `M_SP_TB_1` → `C_SC_NA_1`, `M_ME_TF_1` →
  `C_SE_TC_1`, `M_BO_TB_1` → `C_BO_TA_1` for the same `-ca` + IOA. The lookup is
  read-only inside a round; a received frame never triggers a send, so MSL5's
  confirmations cannot create a loop.
* The sender's mutex is never held during `Send`; `sendAll` snapshots the points.
* A failed send aborts the round: not-connected/closed/not-started errors are
  silent, a full send window is logged at most every 10 s.

## 6. Common address policy

Outgoing commands use `-ca`. Incoming `M_*` frames are accepted for any CA and
stored under the CA they carry.

## 7. Testing approach

* Encode → decode round trips through `asdu.IEC104` give handlers exactly what
  they see in production, including CP56Time2a flags.
* The sender is tested with a fake `transport`; `loopback_test.go` runs the real
  `newClient` wiring against an MSL5-like `server.Server` on `127.0.0.1`:
  STARTDT, the three commands with CP56Time2a, COT 7, monitoring image, no
  command loop, resume after a server restart.
* `go test -race` needs cgo, which is not available on every development machine.

## 8. Packaging and deployment

| Path | Purpose |
| :-- | :-- |
| `build.sh` | `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w"` → `dist/iec104-client` |
| `deploy/iec104-client.service` | systemd unit: `User=iec104`, `ExecStart=/opt/iec104/iec104-client -msl5-host 127.0.0.1 -msl5-port 2404 -ca 1`, `Restart=always` |
| `deploy/install.sh`, `deploy/uninstall.sh` | install / remove user, binary and unit |
| `pull.sh` | token-authenticated `git fetch` + `--ff-only` merge on the Pi |

## 9. Open items / known compatibility notes

* **Not verified against a real MSL5.** The MSL5 repository is not part of this
  workspace; interoperability is covered by loopback tests against the same
  library's server only. Run the end-to-end steps in the README against the
  updated MSL5 (`iec-104-new`) before release.
* The IEC 104 timers (t0–t3, k, w) are the library defaults; MSL5's values were
  not compared.
* CP56Time2a is encoded/decoded in UTC (library default); MSL5 must use the same
  zone assumption for local-time interpretation.
* `docs/iec104_library_bug_report.md` and `VK_IEC104_MIGRATION.md` describe the
  superseded `wendy512/go-iecp5` contract and are kept as history only.
