# internal/netstack — our copy of `tun/netstack` from amneziawg-go

| | |
|---|---|
| Library | `github.com/amnezia-vpn/amneziawg-go/v3` |
| Version | `v3.1.20260828` (the one in `go.mod`) |
| Source package | `tun/netstack` (file `tun.go`; the `examples` directory is not copied) |
| License | MIT; `LICENSE` next to it is a copy of the library's license; the SPDX header in `tun.go` is kept |
| Used by | `internal/awg` (instead of the library package) |

## Why

In the original, `Close` closes the `incomingPacket` channel, while gVisor calls
`WriteNotify` (a send on that channel) from its own goroutines **without a
lock**: `channel.queue.Write` copies the list of handlers under `RLock` and
calls them after `RUnlock`, so `RemoveNotify` in `Close` does not guarantee
that a `WriteNotify` call is not running right now. A goroutine waiting in
`tun.incomingPacket <- view` (the device reader is busy or already stopped)
gets `panic: send on closed channel` — in a goroutine we do not own, where
`recover` cannot help, so the whole process crashes (all tunnels of the
instance at once). It happens when a tunnel is closed under traffic: key
change, DNS/MTU change, upstream removal, shutdown.

Reproduction — the tests next to it (`go test -race ./internal/netstack`):

- `TestWriteNotifyDuringClose` — packets without a reader, then `Close`: with
  the library package it fails with `panic: send on closed channel` in
  `netstack.(*netTun).WriteNotify` (tun.go:166) on every run;
- `TestPairCloseUnderLoad` — two real AmneziaWG devices with netstack in one
  process (UDP over loopback), TCP streams in both directions and UDP,
  `Close` in the middle of the transfer, 10 rounds: with the library package
  — a panic or a `DATA RACE` (the write in `Close` against `chansend` in
  `WriteNotify`) in 6 of 7 `-race` runs; with the copy — passes.

To run the tests against the original: in `pair_test.go` and `tun_test.go`
replace the import `github.com/ifZenElse-team/watari/internal/netstack`
with `github.com/amnezia-vpn/amneziawg-go/v3/tun/netstack` (in a separate
temporary package directory) and run `go test -race`.

## Differences from the original (everything that was changed)

Changes are marked in the code with an `egress:` comment. In short:

1. A new field `closed chan struct{}` (and `closeOnce`); `incomingPacket` is
   **never closed** any more.
2. `WriteNotify`: `select { case incomingPacket <- view: case <-closed: view.Release() }` —
   after close the packet is dropped instead of panicking.
3. `Read`: waits for `incomingPacket` or `closed`; on `closed` returns
   `os.ErrClosed` (as it did on a closed channel before).
4. `Close`: first `close(closed)` (wakes waiting `Read` and `WriteNotify`),
   then the previous stack shutdown; a repeated `Close` does nothing.
5. A provenance comment at the top of the file.

The full diff (`diff -u` of the original and the copy):

```diff
--- a/tun/netstack/tun.go (amneziawg-go v3.1.20260828)
+++ b/internal/netstack/tun.go
@@ -3,6 +3,10 @@
  * Copyright (C) 2017-2025 WireGuard LLC. All Rights Reserved.
  */
 
+// A copy of package github.com/amnezia-vpn/amneziawg-go/v3/tun/netstack,
+// version v3.1.20260828 (MIT license, see LICENSE next to it), with a fix
+// for a race on close: see UPSTREAM.md. Changes are marked "egress:".
+
 package netstack
 
 import (
@@ -19,6 +23,7 @@
 	"regexp"
 	"strconv"
 	"strings"
+	"sync"
 	"syscall"
 	"time"
 
@@ -45,6 +50,8 @@
 	events         chan tun.Event
 	notifyHandle   *channel.NotificationHandle
 	incomingPacket chan *buffer.View
+	closed         chan struct{} // egress: closed in Close; incomingPacket is never closed
+	closeOnce      sync.Once     // egress: Close may be called more than once
 	mtu            int
 	dnsServers     []netip.Addr
 	hasV4, hasV6   bool
@@ -63,6 +70,7 @@
 		stack:          stack.New(opts),
 		events:         make(chan tun.Event, 10),
 		incomingPacket: make(chan *buffer.View),
+		closed:         make(chan struct{}),
 		dnsServers:     dnsServers,
 		mtu:            mtu,
 	}
@@ -121,8 +129,11 @@
 }
 
 func (tun *netTun) Read(buf [][]byte, sizes []int, offset int) (int, error) {
-	view, ok := <-tun.incomingPacket
-	if !ok {
+	// egress: closing is signalled by the closed channel, not by closing incomingPacket.
+	var view *buffer.View
+	select {
+	case view = <-tun.incomingPacket:
+	case <-tun.closed:
 		return 0, os.ErrClosed
 	}
 
@@ -163,23 +174,32 @@
 	view := pkt.ToView()
 	pkt.DecRef()
 
-	tun.incomingPacket <- view
+	// egress: gVisor calls WriteNotify from its own goroutines without a lock
+	// (the list of handlers is copied before the call), so a call may arrive
+	// during and after Close. A send on a closed channel would panic in a
+	// goroutine we do not own; instead, after close the packet is dropped.
+	select {
+	case tun.incomingPacket <- view:
+	case <-tun.closed:
+		view.Release()
+	}
 }
 
 func (tun *netTun) Close() error {
-	tun.stack.RemoveNIC(1)
-	tun.stack.Close()
-	tun.ep.RemoveNotify(tun.notifyHandle)
-	tun.ep.Close()
-
-	if tun.events != nil {
-		close(tun.events)
-	}
-
-	if tun.incomingPacket != nil {
-		close(tun.incomingPacket)
-	}
+	// egress: closed is closed first: it wakes both Read and a WriteNotify
+	// stuck in a send (otherwise stopping the stack could wait for it);
+	// incomingPacket is not closed at all. A repeated Close does nothing.
+	tun.closeOnce.Do(func() {
+		close(tun.closed)
+		tun.stack.RemoveNIC(1)
+		tun.stack.Close()
+		tun.ep.RemoveNotify(tun.notifyHandle)
+		tun.ep.Close()
 
+		if tun.events != nil {
+			close(tun.events)
+		}
+	})
 	return nil
 }
 
```

## The guard (`upstream_test.go`)

- `TestUpstreamPackageUnchanged` finds the source package of the library
  version in `go.mod` (`go list -m`, the module cache), computes a fingerprint
  of its files (sha256 over lines "name\x00sha256(content)" for all `*.go`
  except `_test.go`, in alphabetical order) and compares it with the recorded
  `upstreamVersion` and `upstreamHash`. If the library was updated and the
  package changed, the test fails: "package … changed in the library, check
  the copy: internal/netstack/UPSTREAM.md". If the source is missing: in CI
  (`CI` is set) the test fails, locally it is skipped with a warning.
- `TestCopyMatchesRecordedDiff` — the fingerprint of our copy of `tun.go`
  (`copyHash`): a change to the copy without updating this description does
  not go unnoticed.

If the version in `go.mod` changed but the package in it is the same, the test
fails too (on the version): it is enough to update `upstreamVersion` here and
in the test.

## How to update when the library is updated

1. `go get github.com/amnezia-vpn/amneziawg-go/v3@<version> && go mod tidy`.
2. `go test ./internal/netstack` — the guard tells whether the package changed.
3. Not changed — update `upstreamVersion` (the test and the table above), done.
4. Changed:
   - check whether the race is fixed in the original (the sign is below) — if
     so, delete the copy (see "How to go back to the library package");
   - otherwise copy the new `tun.go` over `internal/netstack/tun.go`, re-apply
     the changes from "Differences" (they are short; the places are marked
     `egress:` in the old copy), and compare the new `diff -u` with the
     previous one by meaning;
   - update `upstreamVersion`, `upstreamHash` (the test prints the actual
     one) and `copyHash` (`shasum -a 256 internal/netstack/tun.go`) in the
     test, and the table and the diff here;
   - run `go test -race -count=3 ./internal/netstack ./internal/awg`.

## When the copy can be deleted

The sign of a fix in the original (`tun/netstack/tun.go` of a new version):
`Close` **no longer does** `close(tun.incomingPacket)` **and** the send in
`WriteNotify` is protected against close (a `select` with a close signal, a
lock shared with `Close`, or otherwise so that a send during or after `Close`
is impossible). The guard hints at the first half itself: if the new `tun.go`
has no line `close(tun.incomingPacket)`, the test message says "it looks
like the race was fixed".

Check before deleting: switch `pair_test.go` and `tun_test.go` to the library
package (the import, as in "Why") and run `go test -race -count=5` — it must
pass.

### How to go back to the library package

1. In `internal/awg/tunnel.go` change the import `.../internal/netstack` to
   `github.com/amnezia-vpn/amneziawg-go/v3/tun/netstack`.
2. Move the tests `pair_test.go`, `tun_test.go` to `internal/awg` (on the
   library package) — they remain a useful check.
3. Delete the `internal/netstack` directory and its exclusion from
   `.golangci.yml`; update docs/reference.md (section "Our copy of netstack").
