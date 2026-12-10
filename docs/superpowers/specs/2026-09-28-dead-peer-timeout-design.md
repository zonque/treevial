# Noticing a dead peer

Design spec, 2026-09-28. Deliberately uncommitted — a working document, not part
of the repository.

## What this is for

A treevial connection is quiet by design: the server pushes when it has
something to say, which may be hours after the last byte. That is what the
README's "Connections do not die" section argues for, and it stays true.

What is missing is the other half: when a peer actually *does* die — the host
vanishes, the link goes away, the process is killed without closing — nothing
notices promptly. Today the client sets only a 30-second keepalive idle period
with the kernel's default probe schedule, and no user timeout at all, so a peer
that disappears mid-push can hold the connection for the retransmit default,
on the order of fifteen minutes.

This adds one option per side that bounds that.

## What it is not

- **Not a deadline.** A healthy quiet connection is never torn down. This bounds
  *unresponsiveness*, not silence.
- **Not reconnection.** The library notices and hangs up; deciding to redial is
  the application's business. That path already exists: `consume` returns, the
  updates channel closes, and `Client.Err` says why.
- **Not on by default.** Absent the option, behaviour is exactly what it is
  today.
- **Not a new dependency in practice.** `golang.org/x/sys` is already in the
  module graph, pulled in indirectly by go-git; this promotes it to direct.

## The knob

One option per side, the same meaning on both: how long a peer may be
unresponsive before the connection is given up on.

```go
client.Dial(ctx, addr, client.WithDeadPeerTimeout(90*time.Second))
server.New(provider, server.WithDeadPeerTimeout(90*time.Second))
```

The existing `keepalivePeriod = 30 * time.Second` in each package stays, as the
default idle period used when the option is absent. Without the option the
client still builds `net.Dialer{KeepAlive: keepalivePeriod}` and the server
still calls `SetKeepAlive`/`SetKeepAlivePeriod`, byte for byte as now.

## The derived schedule

From one budget `D`:

| | value |
|---|---|
| keepalive `Enable` | `true` |
| keepalive `Idle` | `D/2`, rounded up to a whole second |
| keepalive `Interval` | `D/8`, rounded up to a whole second, at least 1s |
| keepalive `Count` | `4` |
| `TCP_USER_TIMEOUT` | `Idle + 4 × Interval` |

**Corrected after review.** An earlier version of this spec set
`TCP_USER_TIMEOUT = D` and computed the schedule in nanoseconds, claiming the
kernel's `(D − Idle) / Interval` would land on 4. It does not: Go rounds the
keepalive durations *up to whole seconds* before the setsockopt while the user
timeout truncates to milliseconds, so for any `D` whose eighth is not a whole
number of seconds the two disagree. Measured: `D` = 90s gave the kernel
`idle=45s, interval=12s, timeout=90000ms` and therefore **3** probes, not 4.
Computing in whole seconds and deriving the timeout from the schedule makes
the agreement exact by construction.

This is not an arbitrary carve-up. On Linux `TCP_USER_TIMEOUT` overrides the
keepalive probe count, recomputing it as `(user_timeout − idle) / interval`,
which here is `(D − D/2) / (D/8)` = **4** — exactly the explicit `Count`. The
two mechanisms therefore agree rather than fight, and a platform with the user
timeout and one without converge on the same answer: an unresponsive peer is
given up on after about `D`.

Deriving both from one number also makes unrepresentable the known footgun
where a user timeout set below the keepalive idle period collapses the computed
probe count to zero and kills connections unexpectedly.

**Minimum.** `D` must be at least **8 seconds**. `Interval` is `D/8` and the
kernel keeps it in whole seconds, so below that the interval cannot be
expressed at all — it would be rounded up to a second and the schedule would
overshoot the budget rather than honour it. (An earlier version set this floor
at 8ms, derived from `Interval` rounding to zero in nanoseconds. That was the
right reasoning about the wrong units: the binding constraint is the kernel's
second, not Go's nanosecond.)

**Maximum.** `TCP_USER_TIMEOUT` is set as int32 milliseconds, so `D` is capped
a little under twenty-five days — minus the few seconds the rounding can add
to the derived timeout. Above it, `Validate` refuses rather than letting the
sockopt silently wrap.

## What each side covers

Keepalive probes only an **idle** connection. So:

- **Idle death** — peer vanishes while nothing is in flight — is bounded by the
  keepalive schedule, on every platform.
- **Mid-push death** — peer vanishes with unacknowledged data — is bounded only
  by `TCP_USER_TIMEOUT`, so only where that exists.

On a platform without it the option still helps, but not in the case that
matters most during a push. This is documented, not hidden. macOS
(`TCP_RXT_CONNDROPTIME`) and Windows (`TCP_MAXRT`) have analogues that a later
file can add without touching the API.

## Code

A small internal package, because `client` and `server` do not import each
other:

```go
// internal/tcpkeep
func Config(d time.Duration) net.KeepAliveConfig
func SetUserTimeout(c syscall.RawConn, d time.Duration) error
```

`SetUserTimeout` is the build-tag split: `usertimeout_linux.go` sets
`unix.TCP_USER_TIMEOUT` (milliseconds, int); `usertimeout_other.go` returns nil
and does nothing, so no non-Linux build ever names the constant.

Applying it differs by side, because only one of them dials:

- **client** — `Dialer.KeepAliveConfig` for the schedule and `Dialer.Control`
  for the sockopt, both set before connect.
- **server** — per accepted `*net.TCPConn`: `SetKeepAliveConfig`, then
  `SyscallConn().Control`. Replaces the current `SetKeepAlive` /
  `SetKeepAlivePeriod` pair when the option is set.

`client.Option` does not return an error today and `server.Option` does, so
validation lands differently: the client checks in `Dial` alongside the existing
`WithHistory` check, the server inside the option.

**A failing sockopt is handled differently on each side, deliberately.** On the
client a `Dialer.Control` error fails the dial: the caller asked for a liveness
bound, `Dial` already returns an error, and silently not applying what was asked
for is worse than refusing. On the server it is ignored, exactly as the existing
`_ = tcp.SetKeepAlive(true)` already ignores its own: a connection whose
liveness could not be tuned is still a usable connection, and the server has
nowhere to report the failure to — the client it would concern has not
registered yet. In practice neither fires: `TCP_USER_TIMEOUT` has existed since
Linux 2.6.37.

## Tests

- `internal/tcpkeep`: a table test pinning the `D/2`, `D/8`, `4` mapping,
  including that it reproduces the kernel's `(D − idle) / interval` = 4; and
  that the floor refuses anything under 8ms.
- `internal/tcpkeep`, Linux only (`//go:build linux`): dial a real listener with
  the timeout set, then **read the options back** with `GetsockoptInt` —
  `TCP_USER_TIMEOUT`, `TCP_KEEPIDLE`, `TCP_KEEPINTVL`, `TCP_KEEPCNT` — proving
  they reached the kernel rather than that the code ran.
- `client`: `Dial` refuses a sub-floor timeout.
- `server`: `New` refuses a sub-floor timeout.
- `internal/e2e`: a client and a server both configured with a short budget
  still sync normally — the option must not break a healthy connection.

Detecting an actually-dead peer is not unit-testable without dropping packets,
so it is not tested here; the sockopt read-back is the evidence that the kernel
was told.

## Docs

- README: extend "Connections do not die" — it currently states the 30-second
  keepalive as a fact, and must now describe the option, the default-off
  stance, and the idle-versus-mid-push platform split.
- Package docs for `client` and `server`.
- `examples/consumer` fence gains both options.

## Risks

- The floor is arithmetic; a caller can still choose a `D` short enough to
  reap healthy-but-slow peers. Documented, not prevented.
- Server-side reaping changes when `Release` runs for a dead subscriber — which
  is the point, but it means a provider that never saw `Release` for a vanished
  client now will.
