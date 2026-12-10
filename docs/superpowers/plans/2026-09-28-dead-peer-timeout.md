# Dead Peer Timeout Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Let either side bound how long an unresponsive peer may hold a connection, with one duration that drives both TCP keepalive and `TCP_USER_TIMEOUT`.

**Architecture:** A small internal package derives a keepalive schedule from one budget and sets the Linux user-timeout sockopt behind a build tag. The client applies both through `net.Dialer`; the server applies them to each accepted `*net.TCPConn`. Absent the option, both sides behave exactly as they do today.

**Tech Stack:** Go 1.26, `net.KeepAliveConfig` (Go 1.23+), `golang.org/x/sys/unix` (already an indirect dependency, promoted to direct).

**Spec:** `docs/superpowers/specs/2026-09-28-dead-peer-timeout-design.md`

## Global Constraints

- **ONE commit for the whole change**, with normal dating (no date override). Tasks end with a full-suite run, NOT a commit. Only Task 6 commits, once.
- **`docs/superpowers/` is never committed.** Spec and plan stay untracked. The final commit stages explicit paths — never `git add -A`.
- Every task ends green: `gofmt -l .` silent, `go build ./...`, `go vet ./...`, `go test ./...` all pass. The tree builds at every task boundary.
- The race suite passes before the commit: `go test -race ./...`.
- **Default off.** Without the option, the client still builds `net.Dialer{KeepAlive: keepalivePeriod}` and the server still calls `SetKeepAlive(true)` / `SetKeepAlivePeriod(keepalivePeriod)` — unchanged.
- `keepalivePeriod = 30 * time.Second` stays in both packages as the default idle period.
- Derived schedule, exactly: `TCP_USER_TIMEOUT = D`, keepalive `Enable: true`, `Idle: D/2`, `Interval: D/8`, `Count: 4`.
- Minimum `D` is `8 * time.Millisecond`; below that `D/8` rounds to zero, which `net.KeepAliveConfig` reads as "system default" rather than as what was asked.
- Must compile where `TCP_USER_TIMEOUT` does not exist: no non-Linux file may name the constant.
- Client sockopt failure fails the dial; server sockopt failure is ignored, like the existing `_ = tcp.SetKeepAlive(true)`.
- Commit message in this repo's voice: imperative subject, prose body explaining why, no bullet lists, ending `Co-Authored-By: Claude Opus 5 <noreply@anthropic.com>`.

## Review Focus

Input classes the spec implies that no happy-path test would catch. Each has a test assigned.

1. **`D` below the 8ms floor** must be refused on both sides rather than silently producing a zero interval the kernel reads as "use the default". (Tasks 1, 3, 4)
2. **`D` not divisible by 8** — e.g. 90s, whose eighth is 11.25s — must still produce a whole, sane schedule and must not round `Interval` to zero. (Task 1)
3. **The option absent** must leave both sides byte-for-byte as they are today; a regression here silently changes the liveness of every existing deployment. Pinned on Linux by reading `TCP_KEEPIDLE` back off a default dial and expecting 30 seconds — asserting the dial merely succeeds would not catch someone "simplifying" the default branch away. (Tasks 3, 4)
4. **A non-TCP connection** reaching the server's accept path must not panic when the sockopt call is added. This one is guarded by construction rather than by a test: `tune` is reachable only from inside the existing `if tcp, ok := conn.(*net.TCPConn)`, and manufacturing a non-TCP conn from a TCP listener to prove it is not worth the machinery. Noted so the next reader knows it was considered. (Task 4)
5. **A healthy connection with a short budget** must still sync normally — the option must bound unresponsiveness, not silence. (Task 5)

---

### Task 1: The derived schedule

**Files:**
- Create: `internal/tcpkeep/tcpkeep.go`
- Test: `internal/tcpkeep/tcpkeep_test.go`

**Interfaces:**
- Consumes: nothing.
- Produces:
  - `const tcpkeep.MinTimeout = 8 * time.Millisecond`
  - `func tcpkeep.Config(d time.Duration) net.KeepAliveConfig`
  - `func tcpkeep.Validate(d time.Duration) error`

- [ ] **Step 1: Write the failing test**

Create `internal/tcpkeep/tcpkeep_test.go`:

```go
package tcpkeep_test

import (
	"testing"
	"time"

	"github.com/zonque/treevial/internal/tcpkeep"
)

func TestConfigDividesTheBudget(t *testing.T) {
	for _, tc := range []struct {
		d        time.Duration
		idle     time.Duration
		interval time.Duration
	}{
		{80 * time.Second, 40 * time.Second, 10 * time.Second},
		{90 * time.Second, 45 * time.Second, 11250 * time.Millisecond},
		{8 * time.Millisecond, 4 * time.Millisecond, time.Millisecond},
	} {
		t.Run(tc.d.String(), func(t *testing.T) {
			got := tcpkeep.Config(tc.d)

			if !got.Enable {
				t.Error("Enable = false, want true: the other fields do nothing without it")
			}
			if got.Idle != tc.idle {
				t.Errorf("Idle = %v, want %v", got.Idle, tc.idle)
			}
			if got.Interval != tc.interval {
				t.Errorf("Interval = %v, want %v", got.Interval, tc.interval)
			}
			if got.Count != 4 {
				t.Errorf("Count = %d, want 4", got.Count)
			}
		})
	}
}

// The schedule is only coherent because Linux's own recalculation of the probe
// count from the user timeout — (D - idle) / interval — lands on the same 4.
// If that stops being true the two mechanisms disagree and the platforms
// diverge, so it is pinned here rather than left as a comment.
func TestTheKernelsProbeCountAgreesWithOurs(t *testing.T) {
	for _, d := range []time.Duration{
		8 * time.Millisecond,
		time.Second,
		90 * time.Second,
		10 * time.Minute,
	} {
		cfg := tcpkeep.Config(d)

		if got := (d - cfg.Idle) / cfg.Interval; got != time.Duration(cfg.Count) {
			t.Errorf("d=%v: kernel would compute %d probes, we asked for %d", d, got, cfg.Count)
		}
	}
}

// Below the floor the derived interval rounds to zero, which a
// net.KeepAliveConfig reads as "use the system default" — the option would
// then quietly not do what it was asked.
func TestValidateRefusesABudgetTooSmallToDivide(t *testing.T) {
	for _, tc := range []struct {
		d  time.Duration
		ok bool
	}{
		{0, false},
		{-time.Second, false},
		{time.Millisecond, false},
		{7 * time.Millisecond, false},
		{tcpkeep.MinTimeout, true},
		{90 * time.Second, true},
	} {
		t.Run(tc.d.String(), func(t *testing.T) {
			err := tcpkeep.Validate(tc.d)

			if tc.ok && err != nil {
				t.Errorf("Validate(%v) = %v, want nil", tc.d, err)
			}
			if !tc.ok && err == nil {
				t.Errorf("Validate(%v) = nil, want an error", tc.d)
			}
		})
	}
}

// Whatever Validate accepts, Config must divide into a usable schedule — a
// zero interval or idle would be worse than a refusal.
func TestEveryAcceptedBudgetDividesUsably(t *testing.T) {
	for d := tcpkeep.MinTimeout; d < time.Minute; d += 3 * time.Millisecond {
		if tcpkeep.Validate(d) != nil {
			continue
		}

		cfg := tcpkeep.Config(d)
		if cfg.Idle <= 0 || cfg.Interval <= 0 {
			t.Fatalf("d=%v gave Idle=%v Interval=%v", d, cfg.Idle, cfg.Interval)
		}
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/tcpkeep/`
Expected: FAIL — the package does not exist yet.

- [ ] **Step 3: Write minimal implementation**

Create `internal/tcpkeep/tcpkeep.go`:

```go
// Package tcpkeep turns one budget — how long a peer may be unresponsive
// before its connection is given up on — into the socket settings that
// enforce it.
//
// Both halves of treevial need this and neither imports the other, which is
// why it lives here rather than in client or server.
package tcpkeep

import (
	"fmt"
	"net"
	"time"
)

// probes is how many keepalive probes go unanswered before the connection is
// given up on. It is 4 because the schedule below spends half the budget
// waiting and the other half probing, and because Linux recomputes this same
// number from the user timeout — see Config.
const probes = 4

// MinTimeout is the smallest budget that divides into a usable schedule.
// Below it the probe interval — an eighth of the budget — rounds to zero, and
// a net.KeepAliveConfig reads a zero interval as "use the system default"
// rather than as what was asked for.
const MinTimeout = 8 * time.Millisecond

// Validate reports whether d is a budget that can be enforced.
func Validate(d time.Duration) error {
	if d < MinTimeout {
		return fmt.Errorf("a dead-peer timeout of %v is below the %v minimum", d, MinTimeout)
	}

	return nil
}

// Config turns a budget into a keepalive schedule: wait half of it, then probe
// four times across the other half.
//
// The halves are not arbitrary. Where TCP_USER_TIMEOUT is also set, Linux
// overrides the configured probe count with its own, computed as
// (user timeout - idle) / interval — which for these values is (d - d/2) /
// (d/8), or 4. So the two mechanisms agree, and a platform that has the user
// timeout reaches the same verdict as one that does not.
func Config(d time.Duration) net.KeepAliveConfig {
	return net.KeepAliveConfig{
		Enable:   true,
		Idle:     d / 2,
		Interval: d / 8,
		Count:    probes,
	}
}
```

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/tcpkeep/ -v`
Expected: PASS, all four tests.

- [ ] **Step 5: Verify the tree is green (no commit)**

Run: `gofmt -l . && go build ./... && go vet ./... && go test ./...`
Expected: no gofmt output, all packages ok.

---

### Task 2: The user-timeout sockopt, behind a build tag

**Files:**
- Create: `internal/tcpkeep/usertimeout_linux.go`
- Create: `internal/tcpkeep/usertimeout_other.go`
- Create: `internal/tcpkeep/usertimeout_linux_test.go`
- Modify: `go.mod` (promote `golang.org/x/sys` to a direct require)

**Interfaces:**
- Consumes: `tcpkeep.Config` (Task 1).
- Produces: `func tcpkeep.SetUserTimeout(c syscall.RawConn, d time.Duration) error`

- [ ] **Step 1: Write the failing test**

Create `internal/tcpkeep/usertimeout_linux_test.go`:

```go
//go:build linux

package tcpkeep_test

import (
	"net"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/zonque/treevial/internal/tcpkeep"
)

// Reading the options back is the point: it proves the kernel was told, rather
// than proving the code ran without erroring.
func TestSetUserTimeoutReachesTheKernel(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer lis.Close()

	conn, err := net.Dial("tcp", lis.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	raw, err := conn.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatalf("SyscallConn: %v", err)
	}

	if err := tcpkeep.SetUserTimeout(raw, 90*time.Second); err != nil {
		t.Fatalf("SetUserTimeout: %v", err)
	}

	var (
		got     int
		readErr error
	)

	if err := raw.Control(func(fd uintptr) {
		got, readErr = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT)
	}); err != nil {
		t.Fatalf("Control: %v", err)
	}
	if readErr != nil {
		t.Fatalf("GetsockoptInt: %v", readErr)
	}

	if want := 90_000; got != want {
		t.Errorf("TCP_USER_TIMEOUT = %d ms, want %d", got, want)
	}
}

// The keepalive half goes through the standard library, so this checks the
// schedule Config produces survives being applied — the three values the
// kernel actually keeps.
func TestTheKeepaliveScheduleReachesTheKernel(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer lis.Close()

	conn, err := net.Dial("tcp", lis.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	tcp := conn.(*net.TCPConn)

	if err := tcp.SetKeepAliveConfig(tcpkeep.Config(80 * time.Second)); err != nil {
		t.Fatalf("SetKeepAliveConfig: %v", err)
	}

	raw, err := tcp.SyscallConn()
	if err != nil {
		t.Fatalf("SyscallConn: %v", err)
	}

	read := func(opt int) int {
		t.Helper()

		var (
			v   int
			rerr error
		)

		if err := raw.Control(func(fd uintptr) {
			v, rerr = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, opt)
		}); err != nil {
			t.Fatalf("Control: %v", err)
		}
		if rerr != nil {
			t.Fatalf("GetsockoptInt(%d): %v", opt, rerr)
		}

		return v
	}

	if got, want := read(unix.TCP_KEEPIDLE), 40; got != want {
		t.Errorf("TCP_KEEPIDLE = %d s, want %d", got, want)
	}
	if got, want := read(unix.TCP_KEEPINTVL), 10; got != want {
		t.Errorf("TCP_KEEPINTVL = %d s, want %d", got, want)
	}
	if got, want := read(unix.TCP_KEEPCNT), 4; got != want {
		t.Errorf("TCP_KEEPCNT = %d, want %d", got, want)
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/tcpkeep/`
Expected: FAIL to compile — `undefined: tcpkeep.SetUserTimeout`.

- [ ] **Step 3: Write minimal implementation**

Create `internal/tcpkeep/usertimeout_linux.go`:

```go
//go:build linux

package tcpkeep

import (
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// SetUserTimeout bounds how long transmitted data may go unacknowledged before
// the connection is given up on.
//
// This is the half keepalive cannot do: probes are only sent on an idle
// connection, so a peer that vanishes mid-push is invisible to them. Without
// this, such a connection waits out the kernel's retransmit default instead.
func SetUserTimeout(c syscall.RawConn, d time.Duration) error {
	var opErr error

	if err := c.Control(func(fd uintptr) {
		opErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT,
			int(d.Milliseconds()))
	}); err != nil {
		return err
	}

	return opErr
}
```

Create `internal/tcpkeep/usertimeout_other.go`:

```go
//go:build !linux

package tcpkeep

import (
	"syscall"
	"time"
)

// SetUserTimeout does nothing here, because TCP_USER_TIMEOUT is Linux's.
//
// The keepalive schedule still applies, so an idle connection to a peer that
// has gone away is still given up on within the budget. What is lost is the
// other case: a peer that vanishes mid-push, with data unacknowledged, waits
// out the kernel's retransmit default instead. macOS has TCP_RXT_CONNDROPTIME
// and Windows TCP_MAXRT; either could be added as another file of this name
// without changing a caller.
func SetUserTimeout(syscall.RawConn, time.Duration) error {
	return nil
}
```

- [ ] **Step 4: Promote the dependency**

Run: `go get golang.org/x/sys && go mod tidy`
Expected: `golang.org/x/sys` moves out of the `// indirect` block in `go.mod`. No new module is downloaded — it is already in the graph at v0.48.0.

- [ ] **Step 5: Run tests to verify they pass**

Run: `go test ./internal/tcpkeep/ -v`
Expected: PASS. On Linux that is six tests; elsewhere the two sockopt tests do not build and the four from Task 1 run.

- [ ] **Step 6: Verify the non-Linux build compiles**

Run: `GOOS=darwin go build ./... && GOOS=windows go build ./... && GOOS=darwin go vet ./internal/tcpkeep/`
Expected: no output. This is the constraint the two-file split exists for; if `usertimeout_other.go` named `unix.TCP_USER_TIMEOUT` it would fail here.

- [ ] **Step 7: Verify the tree is green (no commit)**

Run: `gofmt -l . && go build ./... && go vet ./... && go test ./...`
Expected: all ok.

---

### Task 3: The client option

**Files:**
- Modify: `client/client.go`
- Test: `client/client_test.go` (create)

**Interfaces:**
- Consumes: `tcpkeep.Config`, `tcpkeep.Validate`, `tcpkeep.SetUserTimeout` (Tasks 1, 2).
- Produces: `func client.WithDeadPeerTimeout(d time.Duration) Option`

- [ ] **Step 1: Write the failing test**

Create `client/client_test.go`:

```go
package client_test

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/zonque/treevial"
	"github.com/zonque/treevial/client"
)

// listener accepts and ignores, which is enough: these tests are about what
// Dial does to the socket, not about the protocol.
func listener(t *testing.T) string {
	t.Helper()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { lis.Close() })

	go func() {
		for {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { conn.Close() })
		}
	}()

	return lis.Addr().String()
}

func TestDialRefusesATimeoutTooSmallToEnforce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	c, err := client.Dial(ctx, listener(t), client.WithDeadPeerTimeout(time.Millisecond))
	if err == nil {
		c.Close()
		t.Fatal("Dial accepted a one-millisecond dead-peer timeout")
	}

	if got := treevial.CodeOf(err); got != treevial.CodeInvalid {
		t.Errorf("code = %s, want %s", got, treevial.CodeInvalid)
	}
	if !strings.Contains(err.Error(), "dead-peer timeout") {
		t.Errorf("error %q does not say what was wrong", err)
	}
}

func TestDialAcceptsAUsableTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	c, err := client.Dial(ctx, listener(t), client.WithDeadPeerTimeout(90*time.Second))
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()
}

// The option is opt-in: without it a client dials exactly as it always has.
func TestDialWithoutTheOptionStillWorks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	c, err := client.Dial(ctx, listener(t))
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./client/`
Expected: FAIL to compile — `undefined: client.WithDeadPeerTimeout`.

- [ ] **Step 3: Write minimal implementation**

In `client/client.go`, add the field to `Client`, next to `history` and `sweeping`:

```go
	// deadPeer is how long a peer may be unresponsive before the
	// connection is given up on, or zero to leave that to the system.
	deadPeer time.Duration
```

Add the option after `WithHistory`:

```go
// WithDeadPeerTimeout bounds how long a peer may be unresponsive before the
// connection to it is given up on.
//
// A treevial connection is quiet by design — the server pushes when it has
// something to say, which may be hours after the last byte — so nothing here
// puts a deadline on silence. This bounds the other thing: a peer that has
// actually gone, whose host vanished or whose process was killed without
// closing. Without it such a connection can be held for the system's own
// retransmit default, which is measured in minutes.
//
// One duration drives both mechanisms that can notice. Keepalive probes start
// halfway through the budget and run four times across the rest of it, and
// where TCP_USER_TIMEOUT exists it bounds unacknowledged data by the whole of
// it. Those are different failures: probes only go out on an idle connection,
// so a peer that dies mid-push is caught by the user timeout alone — and
// therefore, today, only on Linux. See [github.com/zonque/treevial/internal/tcpkeep].
//
// When the connection does go, it ends the way any other ending does: the
// update channel closes and [Client.Err] says why. Deciding whether to dial
// again is the application's business, not this package's.
//
// Left unset, nothing changes: the connection keeps the plain 30-second
// keepalive it has always had, and outlives a long outage.
func WithDeadPeerTimeout(d time.Duration) Option {
	return func(c *Client) { c.deadPeer = d }
}
```

In `Dial`, validate alongside the existing `sweeping` check:

```go
	if c.deadPeer != 0 {
		if err := tcpkeep.Validate(c.deadPeer); err != nil {
			return nil, treevial.Errorf(treevial.CodeInvalid, "%v", err)
		}
	}
```

and replace the dialer construction:

```go
	// Unset, this is the plain keepalive the connection has always had.
	dialer := net.Dialer{KeepAlive: keepalivePeriod}

	if c.deadPeer != 0 {
		dialer = net.Dialer{
			KeepAliveConfig: tcpkeep.Config(c.deadPeer),
			Control: func(_, _ string, rc syscall.RawConn) error {
				return tcpkeep.SetUserTimeout(rc, c.deadPeer)
			},
		}
	}
```

Add `"syscall"` and `"github.com/zonque/treevial/internal/tcpkeep"` to the imports.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./client/ -v`
Expected: PASS, three tests.

- [ ] **Step 5: Pin the default path on Linux**

The promise that an unset option changes nothing is the one a later
"simplification" would silently break, and a test that only checks `Dial`
returns no error would not notice. Reading the socket back does.

This needs to reach `Client.conn`, so it is an internal test. Create
`client/dial_linux_test.go`:

```go
//go:build linux

package client

import (
	"context"
	"net"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Without the option a connection must keep the plain 30-second keepalive it
// has always had. Asserting Dial merely succeeds would not catch the default
// branch being dropped.
func TestADialWithNoOptionKeepsTheOldKeepalive(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer lis.Close()

	go func() {
		conn, err := lis.Accept()
		if err != nil {
			return
		}
		t.Cleanup(func() { conn.Close() })
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	c, err := Dial(ctx, lis.Addr().String())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()

	raw, err := c.conn.Raw()
	if err != nil {
		t.Fatalf("Raw: %v", err)
	}

	var (
		idle    int
		readErr error
	)

	if err := raw.Control(func(fd uintptr) {
		idle, readErr = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_KEEPIDLE)
	}); err != nil {
		t.Fatalf("Control: %v", err)
	}
	if readErr != nil {
		t.Fatalf("GetsockoptInt: %v", readErr)
	}

	if want := int(keepalivePeriod.Seconds()); idle != want {
		t.Errorf("TCP_KEEPIDLE = %d s, want the unchanged %d", idle, want)
	}
}
```

This needs a way to reach the socket from `Client`. Add to `internal/wire`:

```go
// Raw exposes the underlying connection's file descriptor, so that a test can
// read back the socket options that were set on it.
func (c *Conn) Raw() (syscall.RawConn, error) {
	sc, ok := c.rw.(syscall.Conn)
	if !ok {
		return nil, fmt.Errorf("wire: %T is not a syscall.Conn", c.rw)
	}

	return sc.SyscallConn()
}
```

adding `"syscall"` to that file's imports. It is a real accessor rather than
test-only scaffolding: a caller holding a `Conn` has no other way to reach the
socket beneath it.

- [ ] **Step 6: Run the Linux test**

Run: `go test ./client/ -run KeepsTheOldKeepalive -v`
Expected: PASS, `TCP_KEEPIDLE = 30`.

- [ ] **Step 7: Verify the tree is green (no commit)**

Run: `gofmt -l . && go build ./... && go vet ./... && go test ./...`
Expected: all ok.

---

### Task 4: The server option

**Files:**
- Modify: `server/server.go`
- Test: `server/server_test.go` (exists; add to it)

**Interfaces:**
- Consumes: `tcpkeep.Config`, `tcpkeep.Validate`, `tcpkeep.SetUserTimeout` (Tasks 1, 2); `server.Option` (already exists).
- Produces: `func server.WithDeadPeerTimeout(d time.Duration) Option`

- [ ] **Step 1: Write the failing test**

Append to `server/server_test.go`:

```go
func TestNewRefusesADeadPeerTimeoutTooSmallToEnforce(t *testing.T) {
	srv, err := server.New(stubProvider{}, server.WithDeadPeerTimeout(time.Millisecond))
	if err == nil {
		t.Fatal("New accepted a one-millisecond dead-peer timeout")
	}
	if srv != nil {
		t.Error("New returned a server alongside an error")
	}
	if got := treevial.CodeOf(err); got != treevial.CodeInvalid {
		t.Errorf("code = %s, want %s", got, treevial.CodeInvalid)
	}
}

func TestNewAcceptsAUsableDeadPeerTimeout(t *testing.T) {
	if _, err := server.New(stubProvider{}, server.WithDeadPeerTimeout(90*time.Second)); err != nil {
		t.Fatalf("New: %v", err)
	}
}

// Zero means unset, not "a timeout of nothing", so it must not be refused the
// way a too-small one is.
func TestAServerNeedNoDeadPeerTimeout(t *testing.T) {
	if _, err := server.New(stubProvider{}); err != nil {
		t.Fatalf("New: %v", err)
	}
}
```

Add `"time"` to that file's imports.

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./server/`
Expected: FAIL to compile — `undefined: server.WithDeadPeerTimeout`.

- [ ] **Step 3: Write minimal implementation**

In `server/server.go`, add the field next to `id`:

```go
	// deadPeer is how long a subscriber may be unresponsive before its
	// connection is given up on, or zero to leave that to the system. Set
	// once before Serve, so it needs no lock.
	deadPeer time.Duration
```

Add the option after `WithID`:

```go
// WithDeadPeerTimeout bounds how long a subscriber may be unresponsive before
// its connection is given up on.
//
// A subscriber that vanishes without closing — its host gone, its process
// killed — otherwise keeps everything it held. It stays in [Server.Subscribers]
// as though it were still following, its ref is never the last one's to leave,
// so [Provider.Release] never runs and the objects behind that ref are never
// handed back. Bounding the connection is what lets all of that be reclaimed.
//
// One duration drives both mechanisms that can notice: keepalive probes start
// halfway through the budget and run four times across the rest, and where
// TCP_USER_TIMEOUT exists it bounds unacknowledged data by the whole of it.
// A subscriber that dies mid-push is caught by the second alone, and so today
// only on Linux.
//
// Left unset, nothing changes: connections keep the plain 30-second keepalive
// they have always had, and a quiet subscriber is never disturbed.
func WithDeadPeerTimeout(d time.Duration) Option {
	return func(s *Server) error {
		if err := tcpkeep.Validate(d); err != nil {
			return treevial.Errorf(treevial.CodeInvalid, "%v", err)
		}

		s.deadPeer = d

		return nil
	}
}
```

In `Serve`, replace the keepalive block:

```go
		if tcp, ok := conn.(*net.TCPConn); ok {
			s.tune(tcp)
		}
```

and add the method:

```go
// tune sets how long this connection may go unanswered before it is given up
// on. Failures are ignored, as they already were: a connection whose liveness
// could not be tuned is still a usable connection, and there is nobody to tell
// — the client it would concern has not registered yet.
func (s *Server) tune(conn *net.TCPConn) {
	if s.deadPeer == 0 {
		_ = conn.SetKeepAlive(true)
		_ = conn.SetKeepAlivePeriod(keepalivePeriod)

		return
	}

	_ = conn.SetKeepAliveConfig(tcpkeep.Config(s.deadPeer))

	if raw, err := conn.SyscallConn(); err == nil {
		_ = tcpkeep.SetUserTimeout(raw, s.deadPeer)
	}
}
```

Add `"github.com/zonque/treevial/internal/tcpkeep"` to the imports.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./server/ -v`
Expected: PASS, six tests — the three new ones and the three from the server-ID work.

- [ ] **Step 5: Verify the tree is green (no commit)**

Run: `gofmt -l . && go build ./... && go vet ./... && go test ./...`
Expected: all ok.

---

### Task 5: Both sides together, and the fence

**Files:**
- Test: `internal/e2e/deadpeer_test.go` (create)
- Modify: `examples/consumer/clientside/clientside.go`, `examples/consumer/serverside/serverside.go`

**Interfaces:**
- Consumes: `client.WithDeadPeerTimeout` (Task 3), `server.WithDeadPeerTimeout` (Task 4).
- Produces: nothing other code depends on.

- [ ] **Step 1: Write the failing test**

Create `internal/e2e/deadpeer_test.go`:

```go
package e2e

import (
	"context"
	"testing"
	"time"

	"github.com/zonque/treevial/client"
	"github.com/zonque/treevial/server"
)

// The option bounds unresponsiveness, not silence, so a healthy pair must sync
// exactly as it would without it — including across a second push, which is the
// one a too-eager timeout would cut short.
func TestAShortBudgetDoesNotDisturbAHealthyConnection(t *testing.T) {
	provider := newTestProvider()

	srv, err := server.New(provider, server.WithDeadPeerTimeout(2*time.Second))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	h := &harness{server: srv, provider: provider, addr: serve(t, srv)}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cli, err := client.Dial(ctx, h.addr, client.WithDeadPeerTimeout(2*time.Second))
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { cli.Close() })

	updates, err := cli.Subscribe(ctx, refA)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	first := nextUpdate(t, updates)
	if first.ObjectCount == 0 {
		t.Fatal("the first push carried nothing")
	}

	// Long enough that the keepalive schedule has run several times over.
	time.Sleep(3 * time.Second)

	next := h.provider.retune(t, refA, 9000)
	if err := h.server.SetHead(refA, next); err != nil {
		t.Fatalf("SetHead: %v", err)
	}

	second := followTo(t, updates, next)
	if second.Hash != next {
		t.Errorf("second push reached %s, want %s", second.Hash, next)
	}

	if err := cli.Err(); err != nil {
		t.Errorf("the connection reported %v after sitting idle", err)
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/e2e/ -run ShortBudget`
Expected: FAIL to compile if Tasks 3 and 4 are incomplete; otherwise PASS. If it passes here, that is the expected outcome — this test guards against a regression rather than driving new code, and its value is the failure it would catch later.

- [ ] **Step 3: Add both options to the compile fence**

In `examples/consumer/clientside/clientside.go`, add to the option block:

```go
	_ func(time.Duration) client.Option = client.WithDeadPeerTimeout
```

In `examples/consumer/serverside/serverside.go`, add next to `server.WithID`:

```go
	_ func(time.Duration) server.Option = server.WithDeadPeerTimeout
```

Add `"time"` to both files' imports.

- [ ] **Step 4: Run the fence and the suite**

Run: `go test ./internal/e2e/ -run ShortBudget -v && (cd examples/consumer && go build ./...)`
Expected: PASS, and the consumer module builds.

- [ ] **Step 5: Verify the tree is green (no commit)**

Run: `gofmt -l . && go build ./... && go vet ./... && go test ./...`
Expected: all ok.

---

### Task 6: Documentation, and the single commit

**Files:**
- Modify: `README.md`
- Modify: `client/client.go`, `server/server.go` (package docs)

**Interfaces:**
- Consumes: everything above.
- Produces: the commit.

- [ ] **Step 1: Rewrite the README's liveness section**

The section "## Connections do not die" currently asserts the 30-second
keepalive as a fixed fact. It stays true by default, but must now describe the
option. Replace its second paragraph and add after it:

````markdown
That is the whole of it: there is nothing in a TCP connection that counts down
while it is quiet, and nothing that punishes a peer for talking. A subscription
ends when one side closes the connection, and not before.

### Unless the peer is gone

A peer that closes is noticed at once. A peer that *vanishes* — host gone,
process killed, cable pulled — is not, because nothing distinguishes it from a
peer with nothing to say. Left to the system such a connection can be held for
the retransmit default, minutes away.

`WithDeadPeerTimeout` bounds that, on either side:

```go
conn, err := client.Dial(ctx, addr, client.WithDeadPeerTimeout(90*time.Second))
srv, err := server.New(provider{}, server.WithDeadPeerTimeout(90*time.Second))
```

One duration, because the two mechanisms that can notice are complementary
rather than independent. Keepalive probes begin halfway through the budget and
run four times across the rest; `TCP_USER_TIMEOUT`, where it exists, bounds
unacknowledged data by the whole of it. Linux recomputes the probe count from
the user timeout as `(budget − idle) / interval`, which for these values is the
same four — so the two agree rather than fight, and a platform with the user
timeout reaches the same verdict as one without.

The split that platform makes is worth knowing. Probes only go out on an *idle*
connection, so a peer that dies **mid-push**, with data unacknowledged, is
caught by the user timeout alone — and that is Linux's. Elsewhere the option
still bounds an idle peer; it does not bound that one.

On the server this is what lets a vanished subscriber be reclaimed at all:
until its connection ends it stays in `Subscribers`, its ref never has a last
subscriber to leave, and `Release` never runs.

When the connection does go it ends like any other ending — the update channel
closes and `Client.Err` says why. Reconnecting is the application's business;
treevial does not redial.

Unset, nothing changes: the plain 30-second keepalive, and a connection that
outlives a long outage.
````

- [ ] **Step 2: Update the two package docs**

In `client/client.go`'s package comment, after the paragraph about no deadline
being set, add:

```go
// A peer that vanishes rather than closing is a different matter, and
// [WithDeadPeerTimeout] is how long one may do so before its connection is
// given up on.
```

In `server/server.go`'s package comment, add the same thought from the other
side:

```go
// A subscriber that vanishes rather than disconnecting holds everything it had
// — a place in [Server.Subscribers], and a ref that can never be released.
// [WithDeadPeerTimeout] bounds how long it may.
```

- [ ] **Step 3: Run everything, including the race detector and both GOOS builds**

Run:

```bash
gofmt -l .
go build ./...
go vet ./...
go test -count=1 ./...
go test -race -count=1 ./...
GOOS=darwin go build ./... && GOOS=windows go build ./...
(cd examples/consumer && go build ./... && go vet ./... && go mod tidy && git diff --quiet go.mod go.sum)
```

Expected: no gofmt output, everything ok, both cross-builds silent, consumer
module still tidy.

- [ ] **Step 4: Confirm nothing under docs/superpowers is staged**

Run: `git status --short`
Expected: `docs/` shows as untracked (`??`) and stays that way.

- [ ] **Step 5: Commit, once, with explicit paths and normal dating**

```bash
git add go.mod go.sum \
        internal/tcpkeep/tcpkeep.go internal/tcpkeep/tcpkeep_test.go \
        internal/tcpkeep/usertimeout_linux.go internal/tcpkeep/usertimeout_other.go \
        internal/tcpkeep/usertimeout_linux_test.go \
        internal/wire/wire.go \
        client/client.go client/client_test.go client/dial_linux_test.go \
        server/server.go server/server_test.go \
        internal/e2e/deadpeer_test.go \
        examples/consumer/clientside/clientside.go examples/consumer/serverside/serverside.go \
        README.md

git status --short   # verify docs/ is NOT staged
```

Then commit with this message:

```
Notice a peer that is gone rather than quiet

Nothing here ever put a deadline on a quiet connection, and nothing
does now: the server pushes when it has something to say, which may be
hours after the last byte, and tearing that down would be the wrong
answer to a connection working exactly as intended.

The other case had no answer at all. A peer that vanishes — host gone,
process killed, cable pulled — looks precisely like one with nothing to
say, and left to the system such a connection is held for the
retransmit default, minutes away. On the server that is worse than
untidy: the subscriber stays in Subscribers as though it were still
following, so its ref never has a last subscriber to leave, Release
never runs, and the objects behind that ref are never handed back.

WithDeadPeerTimeout bounds it, on either side, with one duration rather
than a set of knobs. The two mechanisms that can notice are
complementary, not independent: keepalive probes start halfway through
the budget and run four times across the rest, while TCP_USER_TIMEOUT
bounds unacknowledged data by the whole of it. Linux recomputes the
probe count from the user timeout as (budget - idle) / interval, which
for these values is the same four the schedule asks for — so the two
agree rather than fight, and a platform that has the user timeout
reaches the same verdict as one that does not. Deriving both from one
number also makes unrepresentable the footgun where a user timeout set
below the keepalive idle collapses the computed probe count to zero.

Probes only go out on an idle connection, so a peer that dies mid-push
is caught by the user timeout alone, and that is Linux's. Elsewhere the
option still bounds an idle peer and not that one; the build splits in
two files so no other platform ever names the constant. golang.org/x/sys
was already in the graph by way of go-git, so it is promoted rather than
added.

The floor is arithmetic, not taste: the probe interval is an eighth of
the budget, and an interval that rounds to zero is read as "use the
system default" rather than as what was asked for, so anything under
eight milliseconds is refused. Small enough for a test, large enough to
mean something.

Unset, every connection behaves exactly as it did.

Co-Authored-By: Claude Opus 5 <noreply@anthropic.com>
```

- [ ] **Step 6: Verify the commit is what was intended**

Run: `git show --stat HEAD && git status --short`
Expected: 17 files in the commit, no `docs/` anywhere in it, and `docs/` still
listed as untracked.
