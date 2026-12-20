package app

import (
	"errors"
	"net"
	"sync"
	"time"
)

// sharedListener lets two servers take turns on one port. During a config
// reload the new server starts taking connections while the old one
// finishes the requests it has: the port never closes, so nobody who
// connects in between is turned away.
//
// One goroutine accepts connections and hands each to whichever server
// asks next, through a channel. Each server gets a "view": closing a view
// (which http.Server.Shutdown does) stops that server only.
type sharedListener struct {
	addr  string // as configured, to tell whether a reload can keep it
	ln    net.Listener
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func listenShared(addr string) (*sharedListener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	s := &sharedListener{addr: addr, ln: ln, conns: make(chan net.Conn), done: make(chan struct{})}
	go s.acceptLoop()
	return s, nil
}

func (s *sharedListener) acceptLoop() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(10 * time.Millisecond) // e.g. too many open files: retry soon
			continue
		}
		select {
		case s.conns <- c:
		case <-s.done:
			c.Close()
			return
		}
	}
}

// Close closes the port itself.
func (s *sharedListener) Close() {
	s.once.Do(func() {
		close(s.done)
		s.ln.Close()
	})
}

// view returns a listener for one server.
func (s *sharedListener) view() *view {
	return &view{s: s, closed: make(chan struct{}), retired: make(chan struct{})}
}

type view struct {
	s       *sharedListener
	closed  chan struct{}
	retired chan struct{} // a newer server took over: take no new connections
	once    sync.Once
	reOnce  sync.Once
}

func (v *view) Accept() (net.Conn, error) {
	for {
		select {
		case <-v.closed: // closed views never take another connection
			return nil, net.ErrClosed
		case <-v.retired:
			// Wait for Shutdown to close us: returning an error now would
			// look like a crash to the server.
			select {
			case <-v.closed:
			case <-v.s.done:
			}
			return nil, net.ErrClosed
		default:
		}
		select {
		case c := <-v.s.conns:
			select {
			case <-v.retired:
				// Retired while taking it: hand it to the newer server.
				go func() {
					select {
					case v.s.conns <- c:
					case <-v.s.done:
						c.Close()
					}
				}()
				continue
			default:
				return c, nil
			}
		case <-v.retired:
			continue
		case <-v.closed:
			return nil, net.ErrClosed
		case <-v.s.done:
			return nil, net.ErrClosed
		}
	}
}

func (v *view) Close() error {
	v.once.Do(func() { close(v.closed) })
	return nil
}

// retire stops the view taking new connections; the server keeps the ones
// it has until it shuts down.
func (v *view) retire() { v.reOnce.Do(func() { close(v.retired) }) }

func (v *view) Addr() net.Addr { return v.s.ln.Addr() }
