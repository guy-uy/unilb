// Command testbackend is a tiny fake web server used to test the load balancer.
//
// Run several copies on different ports, for example:
//
//	go run ./cmd/testbackend -port 9001 -name server-1
//	go run ./cmd/testbackend -port 9002 -name server-2
//
// Each one answers "Hello from <name>" so you can see which backend
// the load balancer picked.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"time"
)

func main() {
	// flag reads command-line options like -port 9001.
	// Each call returns a pointer, which is why we use *port later to read it.
	port := flag.Int("port", 9001, "port to listen on")
	name := flag.String("name", "server", "name shown in responses")
	delay := flag.Duration("delay", 0, "artificial delay per request, e.g. 200ms (simulates a slow machine)")
	flag.Parse()

	// A ServeMux maps URL paths to handler functions.
	mux := http.NewServeMux()

	// The health endpoint: the load balancer calls this to ask "are you alive?".
	// Answering 200 OK means yes.
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprintln(w, "ok")
	})

	// Every other path lands here.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(*delay)
		fmt.Fprintf(w, "Hello from %s (path: %s)\n", *name, r.URL.Path)
	})

	addr := fmt.Sprintf(":%d", *port)
	log.Printf("%s listening on %s", *name, addr)

	// ListenAndServe blocks forever, serving requests.
	// It only returns if something goes wrong (e.g. the port is already in use).
	log.Fatal(http.ListenAndServe(addr, mux))
}
