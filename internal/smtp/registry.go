package smtp

import (
	"net"
	"sync"
)

// connRegistry tracks every accepted underlying connection so shutdown can wait
// for the connection goroutines to drain and, if graceful shutdown times out,
// hard-close the raw sockets. It carries an independent admission gate that is
// closed on all shutdown paths before go-smtp's own Shutdown runs, eliminating
// the late-Add race described in requirement 2.12.
type connRegistry struct {
	mu     sync.Mutex
	closed bool
	conns  map[net.Conn]struct{}
	wg     sync.WaitGroup
}

func newConnRegistry() *connRegistry {
	return &connRegistry{conns: make(map[net.Conn]struct{})}
}

// closeAdmission marks the registry closed so no further connections are
// admitted. It is idempotent and is also invoked on the normal shutdown path
// (via Server.CloseAdmission), not only on hard-close.
func (r *connRegistry) closeAdmission() {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
}

// add registers c and increments the wait group. It returns false if admission
// is closed, in which case the caller must close the raw connection and refuse
// to hand it to go-smtp. Add and the closed check happen under the same lock so
// there is no window where a connection is admitted after closeAdmission
// returns.
func (r *connRegistry) add(c net.Conn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	r.conns[c] = struct{}{}
	r.wg.Add(1)
	return true
}

// remove deregisters c and decrements the wait group. It is a no-op if c is not
// present, so a double close (hard-close of the raw socket followed by the
// go-smtp connection goroutine calling trackedConn.Close) never double-counts.
func (r *connRegistry) remove(c net.Conn) {
	r.mu.Lock()
	if _, ok := r.conns[c]; ok {
		delete(r.conns, c)
		r.wg.Done()
	}
	r.mu.Unlock()
}

// hardClose closes admission, snapshots the live connections under the lock,
// then closes each raw socket outside the lock. It intentionally does not call
// remove: closing the socket unblocks the go-smtp connection goroutine, which
// exits and invokes trackedConn.Close -> remove. Removing here would deadlock
// against the lock held by callers or double-count the wait group. This is our
// own hard-close because go-smtp's Close is a no-op after Shutdown.
func (r *connRegistry) hardClose() {
	r.mu.Lock()
	r.closed = true
	snap := make([]net.Conn, 0, len(r.conns))
	for c := range r.conns {
		snap = append(snap, c)
	}
	r.mu.Unlock()

	for _, c := range snap {
		_ = c.Close()
	}
}

// waitZero blocks until every tracked connection has been removed.
func (r *connRegistry) waitZero() {
	r.wg.Wait()
}

// trackingListener wraps a net.Listener and registers every accepted connection
// with the registry. When admission is closed it rejects late connections by
// closing the raw socket and returning net.ErrClosed, which go-smtp treats as a
// listener-closed signal rather than a connection to serve (requirement 2.12).
type trackingListener struct {
	net.Listener
	reg *connRegistry
}

func (l *trackingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if !l.reg.add(c) {
		_ = c.Close()
		return nil, net.ErrClosed
	}
	return &trackedConn{Conn: c, reg: l.reg}, nil
}

// trackedConn is the connection handed to go-smtp. Its Close deregisters the
// underlying connection from the registry (so the connection goroutine ending
// decrements the wait group) and then closes the raw socket.
type trackedConn struct {
	net.Conn
	reg *connRegistry
}

func (t *trackedConn) Close() error {
	t.reg.remove(t.Conn)
	return t.Conn.Close()
}

// dataLifecycle is the admission gate and counter that spans an entire
// Session.Data call (requirement 2.11). Entering increments the counter only if
// admission is open; leaving decrements it; shutdown closes admission (so new
// DATA is refused with a retryable 451) and then waits for in-flight DATA to
// finish.
type dataLifecycle struct {
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

// enter reserves a DATA slot, returning false if admission is closed. The
// counter increment happens under the lock together with the closed check so no
// DATA is admitted after closeAdmission returns.
func (l *dataLifecycle) enter() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return false
	}
	l.wg.Add(1)
	return true
}

// leave releases a DATA slot previously reserved by a successful enter.
func (l *dataLifecycle) leave() {
	l.wg.Done()
}

// closeAdmission marks DATA admission closed. It is idempotent.
func (l *dataLifecycle) closeAdmission() {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
}

// waitZero blocks until all in-flight DATA calls have left.
func (l *dataLifecycle) waitZero() {
	l.wg.Wait()
}
