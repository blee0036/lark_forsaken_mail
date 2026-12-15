package smtp

import (
	"errors"
	"net"
	"sync"
	"testing"
	"time"
)

// waitOrTimeout runs fn (expected to block on a wait-group) and fails if it does
// not return within d.
func waitOrTimeout(t *testing.T, d time.Duration, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		fn()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatal("wait did not return in time (hang)")
	}
}

func TestConnRegistryAddRemoveWaitZero(t *testing.T) {
	reg := newConnRegistry()
	a, _ := net.Pipe()
	b, _ := net.Pipe()
	defer a.Close()
	defer b.Close()

	if !reg.add(a) {
		t.Fatal("add(a) = false, want true")
	}
	if !reg.add(b) {
		t.Fatal("add(b) = false, want true")
	}

	// With two live connections, waitZero must block.
	blocked := make(chan struct{})
	go func() {
		reg.waitZero()
		close(blocked)
	}()
	select {
	case <-blocked:
		t.Fatal("waitZero returned while connections are live")
	case <-time.After(50 * time.Millisecond):
	}

	reg.remove(a)
	reg.remove(b)
	waitOrTimeout(t, time.Second, reg.waitZero)
}

func TestConnRegistryRemoveIdempotent(t *testing.T) {
	reg := newConnRegistry()
	a, _ := net.Pipe()
	defer a.Close()

	reg.add(a)
	reg.remove(a)
	// A second remove (e.g. hard-close raced with the connection goroutine) must
	// not double-decrement the wait group into a negative panic.
	reg.remove(a)
	waitOrTimeout(t, time.Second, reg.waitZero)
}

func TestConnRegistryAdmissionBarrier(t *testing.T) {
	reg := newConnRegistry()
	a, _ := net.Pipe()
	b, _ := net.Pipe()
	defer a.Close()
	defer b.Close()

	if !reg.add(a) {
		t.Fatal("add(a) before close = false, want true")
	}
	// Requirement 2.12: once admission is closed, a connection that was accepted
	// but not yet registered must be rejected.
	reg.closeAdmission()
	if reg.add(b) {
		t.Fatal("add(b) after closeAdmission = true, want false (rejected)")
	}

	// The rejected connection was never counted, so waitZero unblocks as soon as
	// the one live connection is removed.
	reg.remove(a)
	waitOrTimeout(t, time.Second, reg.waitZero)
}

func TestConnRegistryHardCloseClosesRawSockets(t *testing.T) {
	reg := newConnRegistry()
	client, server := net.Pipe()
	defer client.Close()

	if !reg.add(server) {
		t.Fatal("add = false, want true")
	}
	reg.hardClose()

	// hardClose closes the raw socket; a read on the peer must observe the close.
	client.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 1)
	if _, err := client.Read(buf); err == nil {
		t.Fatal("expected read error after hardClose closed the server side")
	}

	// hardClose does not remove; the connection goroutine ending does. Simulate
	// that here and confirm waitZero then unblocks.
	reg.remove(server)
	waitOrTimeout(t, time.Second, reg.waitZero)
}

func TestConnRegistryHardCloseThenAddRejected(t *testing.T) {
	reg := newConnRegistry()
	a, _ := net.Pipe()
	defer a.Close()

	reg.hardClose() // sets closed = true
	if reg.add(a) {
		t.Fatal("add after hardClose = true, want false")
	}
}

// TestConnRegistryHardCloseAddRace exercises concurrent add / remove / hardClose.
// Under CI's -race it detects data races; here it verifies the wait group stays
// balanced (waitZero never hangs and remove never panics).
func TestConnRegistryHardCloseAddRace(t *testing.T) {
	reg := newConnRegistry()

	const workers = 50
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, peer := net.Pipe()
			defer peer.Close()
			if reg.add(c) {
				// Simulate the go-smtp connection goroutine deregistering later.
				reg.remove(c)
			}
			_ = c.Close()
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		reg.hardClose()
	}()

	wg.Wait()
	waitOrTimeout(t, 2*time.Second, reg.waitZero)
}

func TestTrackingListenerRejectsLateConn(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer inner.Close()

	reg := newConnRegistry()
	tl := &trackingListener{Listener: inner, reg: reg}
	reg.closeAdmission() // admission closed before any Accept

	// Drive a client connection so Accept has something to return.
	dialErr := make(chan error, 1)
	go func() {
		c, err := net.Dial("tcp", inner.Addr().String())
		if err != nil {
			dialErr <- err
			return
		}
		// The server side will reject+close; keep our end until the test ends.
		defer c.Close()
		dialErr <- nil
		time.Sleep(200 * time.Millisecond)
	}()

	c, err := tl.Accept()
	if !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Accept after closeAdmission err = %v, want net.ErrClosed", err)
	}
	if c != nil {
		c.Close()
		t.Fatal("Accept returned a non-nil conn for a rejected late connection")
	}
	if derr := <-dialErr; derr != nil {
		t.Fatalf("dial: %v", derr)
	}
	// Nothing was admitted, so the connection wait group is already at zero.
	waitOrTimeout(t, time.Second, reg.waitZero)
}

func TestTrackingListenerAdmitsAndTrackedCloseDeregisters(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer inner.Close()

	reg := newConnRegistry()
	tl := &trackingListener{Listener: inner, reg: reg}

	go func() {
		c, err := net.Dial("tcp", inner.Addr().String())
		if err == nil {
			defer c.Close()
			time.Sleep(100 * time.Millisecond)
		}
	}()

	c, err := tl.Accept()
	if err != nil {
		t.Fatalf("Accept: %v", err)
	}
	if _, ok := c.(*trackedConn); !ok {
		t.Fatalf("Accept returned %T, want *trackedConn", c)
	}

	// Closing the tracked connection must deregister it from the registry.
	if err := c.Close(); err != nil {
		// net close may return an error on an already-closing peer; ignore value.
		_ = err
	}
	waitOrTimeout(t, time.Second, reg.waitZero)
}

// --- dataLifecycle ---

func TestDataLifecycleEnterLeaveWaitZero(t *testing.T) {
	lc := &dataLifecycle{}
	if !lc.enter() {
		t.Fatal("enter = false on open lifecycle")
	}

	blocked := make(chan struct{})
	go func() {
		lc.waitZero()
		close(blocked)
	}()
	select {
	case <-blocked:
		t.Fatal("waitZero returned while a DATA call is in flight")
	case <-time.After(50 * time.Millisecond):
	}

	lc.leave()
	waitOrTimeout(t, time.Second, lc.waitZero)
}

func TestDataLifecycleClosedRefusesEnter(t *testing.T) {
	lc := &dataLifecycle{}
	lc.closeAdmission()
	if lc.enter() {
		t.Fatal("enter = true after closeAdmission, want false")
	}
	// Nothing entered, so waitZero returns immediately.
	waitOrTimeout(t, time.Second, lc.waitZero)
}

func TestDataLifecycleInFlightBlocksWaitThenReleases(t *testing.T) {
	lc := &dataLifecycle{}
	if !lc.enter() {
		t.Fatal("enter = false")
	}
	// Close admission while a call is in flight: waitZero must still block until
	// the in-flight call leaves (requirement 2.11).
	lc.closeAdmission()

	blocked := make(chan struct{})
	go func() {
		lc.waitZero()
		close(blocked)
	}()
	select {
	case <-blocked:
		t.Fatal("waitZero returned before in-flight DATA left")
	case <-time.After(50 * time.Millisecond):
	}
	lc.leave()
	waitOrTimeout(t, time.Second, lc.waitZero)
}

// hookListener wraps a net.Listener and runs hook exactly once, AFTER the inner
// Accept has produced a raw connection but BEFORE the caller (trackingListener)
// gets a chance to register it. It lets a test deterministically open the exact
// race window described in requirement 2.12: "raw Accept done, add not yet run".
type hookListener struct {
	net.Listener
	once sync.Once
	hook func()
}

func (l *hookListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.once.Do(func() {
		if l.hook != nil {
			l.hook()
		}
	})
	return c, nil
}

// TestTrackingListenerCloseAdmissionRaceRejectsAndClosesLateConn drives the
// requirement 2.12 normal-path barrier at the precise moment it matters: a raw
// connection has been accepted, but admission is closed (as Server.CloseAdmission
// does, before inner.Shutdown) before the trackingListener registers it. The
// late connection MUST be rejected with a listener-closed signal (net.ErrClosed),
// its raw socket MUST be closed (so the peer observes the close and it is not
// leaked), and because it was never admitted, waitZero must not have anything to
// wait on — i.e. neither the connection lifecycle nor a subsequent
// WaitConnectionsZero can let it slip through.
func TestTrackingListenerCloseAdmissionRaceRejectsAndClosesLateConn(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer inner.Close()

	reg := newConnRegistry()
	// closeAdmission fires between inner.Accept and reg.add, reproducing the
	// registry-side effect of Server.CloseAdmission landing in that window.
	hl := &hookListener{Listener: inner, hook: reg.closeAdmission}
	tl := &trackingListener{Listener: hl, reg: reg}

	peerClosed := make(chan struct{})
	dialErr := make(chan error, 1)
	go func() {
		c, err := net.Dial("tcp", inner.Addr().String())
		if err != nil {
			dialErr <- err
			return
		}
		defer c.Close()
		dialErr <- nil
		// The server side is expected to reject and close us; a read must then
		// observe EOF/error, proving the late conn was actually closed.
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 1)
		if _, rerr := c.Read(buf); rerr != nil {
			close(peerClosed)
		}
	}()

	c, err := tl.Accept()
	if !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Accept in the close-admission race err = %v, want net.ErrClosed", err)
	}
	if c != nil {
		c.Close()
		t.Fatal("Accept returned a non-nil conn; a late connection leaked past the barrier")
	}
	if derr := <-dialErr; derr != nil {
		t.Fatalf("dial: %v", derr)
	}

	select {
	case <-peerClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("late connection was rejected but its raw socket was not closed (leak)")
	}

	// Nothing was admitted, so the connection wait group is already at zero and
	// WaitConnectionsZero cannot be blocked by (or let through) the rejected conn.
	waitOrTimeout(t, time.Second, reg.waitZero)
}

// TestRegistryHardCloseVsTrackedCloseConcurrent runs hardClose concurrently with
// the trackedConn.Close path (the go-smtp connection goroutine ending) for many
// connections at once. This is the "closeAll vs tracked Close" concurrency case
// from requirement 2.12: the double close (hardClose closes the raw socket;
// trackedConn.Close removes from the registry and closes the socket again) must
// never deadlock, never drive the wait group negative, and must leave the
// registry drained with no leaked connection. Written to be race-correct so CI's
// Linux `-race` run exercises the shared-state accesses; locally it validates the
// balance and liveness.
func TestRegistryHardCloseVsTrackedCloseConcurrent(t *testing.T) {
	reg := newConnRegistry()

	const n = 50
	tracked := make([]*trackedConn, 0, n)
	peers := make([]net.Conn, 0, n)
	for i := 0; i < n; i++ {
		srv, peer := net.Pipe()
		peers = append(peers, peer)
		if !reg.add(srv) {
			t.Fatalf("add %d = false, want true", i)
		}
		tracked = append(tracked, &trackedConn{Conn: srv, reg: reg})
	}
	defer func() {
		for _, p := range peers {
			_ = p.Close()
		}
	}()

	var wg sync.WaitGroup
	// One goroutine hard-closes every tracked raw socket...
	wg.Add(1)
	go func() {
		defer wg.Done()
		reg.hardClose()
	}()
	// ...while each connection goroutine independently deregisters via
	// trackedConn.Close, racing the hard-close on the same sockets.
	for _, tc := range tracked {
		wg.Add(1)
		go func(c *trackedConn) {
			defer wg.Done()
			_ = c.Close()
		}(tc)
	}
	wg.Wait()

	// remove is idempotent, so every connection is counted down exactly once and
	// the registry drains promptly (no deadlock, no leaked connection).
	waitOrTimeout(t, 2*time.Second, reg.waitZero)
}

// TestDataLifecycleConcurrentEnterLeaveClose hammers the DATA admission gate with
// concurrent enter/leave calls while admission is being closed (requirement
// 2.11). Every successful enter is matched by a leave, so waitZero must return
// once the workers finish regardless of how enter races closeAdmission, and the
// counter must never go negative. Race-correct for CI's `-race`; locally it
// checks balance and liveness.
func TestDataLifecycleConcurrentEnterLeaveClose(t *testing.T) {
	lc := &dataLifecycle{}

	const workers = 64
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if lc.enter() {
				// Simulate a short in-flight DATA call.
				lc.leave()
			}
		}()
	}
	// Concurrently slam the admission gate shut.
	wg.Add(1)
	go func() {
		defer wg.Done()
		lc.closeAdmission()
	}()

	wg.Wait()
	waitOrTimeout(t, 2*time.Second, lc.waitZero)

	// After everything drained, admission is closed and further enters are refused.
	if lc.enter() {
		t.Fatal("enter = true after closeAdmission and drain, want false")
	}
}

// addrConn is a net.Conn with a chosen remote address, for the per-IP caps.
type addrConn struct {
	net.Conn
	remote net.Addr
}

func (c addrConn) RemoteAddr() net.Addr { return c.remote }

func newAddrConn(t *testing.T, ip string, port int) addrConn {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	return addrConn{Conn: a, remote: &net.TCPAddr{IP: net.ParseIP(ip), Port: port}}
}

func TestRegistryConnectionCaps(t *testing.T) {
	reg := newLimitedConnRegistry(3, 2)

	a1 := newAddrConn(t, "192.0.2.1", 1001)
	a2 := newAddrConn(t, "192.0.2.1", 1002)
	a3 := newAddrConn(t, "192.0.2.1", 1003)
	b1 := newAddrConn(t, "198.51.100.7", 2001)
	c1 := newAddrConn(t, "203.0.113.9", 3001)

	if got := reg.admit(a1); got != admitOK {
		t.Fatalf("admit a1 = %v, want admitOK", got)
	}
	if got := reg.admit(a2); got != admitOK {
		t.Fatalf("admit a2 = %v, want admitOK", got)
	}
	if got := reg.admit(a3); got != admitOverLimit {
		t.Fatalf("admit a3 (third from one IP, per-IP cap 2) = %v, want admitOverLimit", got)
	}
	if got := reg.admit(b1); got != admitOK {
		t.Fatalf("admit b1 (another IP) = %v, want admitOK", got)
	}
	if got := reg.admit(c1); got != admitOverLimit {
		t.Fatalf("admit c1 (fourth overall, total cap 3) = %v, want admitOverLimit", got)
	}

	reg.remove(a1)
	if got := reg.admit(a3); got != admitOK {
		t.Fatalf("admit a3 after a1 left = %v, want admitOK", got)
	}
	reg.remove(b1)
	reg.remove(b1) // double remove must not free a second slot
	if got := reg.admit(c1); got != admitOK {
		t.Fatalf("admit c1 after b1 left = %v, want admitOK", got)
	}
	if n := len(reg.perIP); n != 2 {
		t.Errorf("perIP tracks %d IP(s), want 2 (b1's entry deleted at zero)", n)
	}

	reg.closeAdmission()
	if got := reg.admit(b1); got != admitClosed {
		t.Fatalf("admit after closeAdmission = %v, want admitClosed", got)
	}
}

func TestRegistryZeroCapsAreUnlimited(t *testing.T) {
	reg := newConnRegistry()
	for i := 0; i < 50; i++ {
		if got := reg.admit(newAddrConn(t, "192.0.2.1", 1000+i)); got != admitOK {
			t.Fatalf("admit #%d with no caps = %v, want admitOK", i+1, got)
		}
	}
}
