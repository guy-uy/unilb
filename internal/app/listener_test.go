package app

import (
	"errors"
	"net"
	"testing"
	"time"
)

// Once a newer server takes over a port, the old one gets no new
// connection, even one it was already waiting for; it still stops cleanly
// when shut down.
func TestRetiredViewTakesNoConnections(t *testing.T) {
	s, err := listenShared("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	old := s.view()
	oldGot := make(chan net.Conn, 100)
	oldDone := make(chan error, 1)
	go func() {
		for {
			c, err := old.Accept()
			if err != nil {
				oldDone <- err
				return
			}
			oldGot <- c
		}
	}()
	next := s.view()
	time.Sleep(20 * time.Millisecond) // old is now waiting in Accept
	old.retire()

	for range 20 {
		c, err := net.Dial("tcp", s.ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		got, err := next.Accept()
		if err != nil {
			t.Fatal(err)
		}
		got.Close()
	}
	select {
	case <-oldGot:
		t.Fatal("the retired server took a new connection")
	case err := <-oldDone:
		t.Fatalf("a retired server's Accept must wait for Close, returned %v", err)
	default:
	}
	old.Close()
	select {
	case err := <-oldDone:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("after Close: %v, want net.ErrClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("Close didn't end the retired server's Accept")
	}
}
