// Command nursery is a scale-to-zero reverse proxy for Docker containers.
package main

import (
	"fmt"
	"log"
	"net/http"
)

func main() {
	// http.HandleFunc registers a handler with the default ServeMux (Go's
	// router). The pattern "/" matches every path, so this catches everything.
	http.HandleFunc("/", handleHello)

	log.Println("nursery listening on :8080")

	// ListenAndServe blocks until the server stops, and it always returns a
	// non-nil error: the real failure, or http.ErrServerClosed on a clean stop.
	// So "if err != nil" here is not paranoia — the only question is which error.
	err := http.ListenAndServe(":8080", nil)
	if err != nil {
		log.Fatal(err) // log.Fatal prints the error and exits with status 1.
	}
}

// handleHello is an http.HandlerFunc: a plain function with this exact
// signature. w is the response to write, r is the incoming request (a pointer,
// because requests are large and shared, never copied).
func handleHello(w http.ResponseWriter, r *http.Request) {
	log.Printf("request host=%q path=%q", r.Host, r.URL.Path)

	// Headers must be set *before* the first write to the body; that first
	// write is what sends the status line and headers.
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")

	// fmt.Fprintf returns (n, err); we deliberately ignore the error here
	// because the only realistic failure is the client hanging up.
	fmt.Fprintf(w, "hello from nursery\n"+
		"host: %s\n"+
		"path: %s\n"+
		"request: %s\n", r.Host, r.URL.Path, r.URL.RequestURI())
}
