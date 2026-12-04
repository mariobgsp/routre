package main

import (
	"flag"
	"log"
	"net/http"

	"github.com/mariobgsp/routre/internal/mock"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:19999", "listen address")
	fail := flag.Int("fail", 0, "status to fail with (0 = disabled)")
	stream := flag.Bool("stream", false, "always stream SSE")
	delay := flag.Duration("delay", 0, "per-response delay")
	port := flag.String("port", "", "shorthand for -addr 127.0.0.1:<port>")
	flag.Parse()
	if *port != "" {
		*addr = "127.0.0.1:" + *port
	}
	m, err := mock.NewAt("standalone", *addr)
	if err != nil {
		log.Fatalf("mock: %v", err)
	}
	m.SetFail(*fail)
	m.SetStream(*stream)
	m.Delay = *delay
	log.Printf("mock upstream listening on %s", m.URL())
	if err := http.ListenAndServe("127.0.0.1:19998", nil); err != nil {
		log.Fatalf("admin listener: %v", err)
	}
}
