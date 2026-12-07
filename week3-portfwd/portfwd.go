package main 

import (
	"io"
	"log"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Usage: go run portfwd.go 8080 10.0.0.2:80
// Listens on the host 8080 and forwards every connection to 10.0.0.2:80

var active int64 //number of connections currently being proxied 

func main() {
	if len(os.Args) != 3 {
		log.Fatalf("usage: %s <listen-port> <target-host:port>", os.Args[0])
	}
	listenAddr := ":" + os.Args[1]
	target := os.Args[2]
	
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("forwarding %s -> %s", listenAddr, target)

	for {
		// Accept blocks until a client connects 
		client, err := ln.Accept()
		if err != nil {
			log.Printf("accept: %v", err)
			continue
		}
		// One goroutine per conncection, so a slow client won't block others 
		go handle(client, target)
	}

}

func handle(client net.Conn, target string) {
	defer client.Close()

	n := atomic.AddInt64(&active, 1)
	defer atomic.AddInt64(&active, -1)
	log.Printf("+ %s connected (active: %d)", client.RemoteAddr(), n)

	backend, err := net.DialTimeout("tcp", target, 5*time.Second)
	if err != nil {
		log.Printf("dial %s failed: %v", target, err)
		return 
	}
	defer backend.Close()

	//Data flows both ways at once, so we need two copy loops
	var wg sync.WaitGroup
	wg.Add(2)
	go forward(&wg, backend, client) //client -> backend (the request)
	go forward(&wg, client, backend) //backend -> client (the response)
	wg.Wait()
	
	log.Printf("- %s closed", client.RemoteAddr())
}

//foward copies bytes from src to dst until src is finished 
func forward(wg *sync.WaitGroup, dst, src net.Conn) {
	defer wg.Done()

	// io.copy loops read -> write with a 32 KB buffer and blocks until src reports EOF or an error 
	n, err := io.Copy(dst, src)
	log.Printf("copied %d bytes %s -> %s", n, src.RemoteAddr(), dst.RemoteAddr())

	if err!= nil {
		//Something broke mid-stream: close both sides so the other goroutine doesn't hang 
		dst.Close()
		src.Close()
		return
	}

	// src sent EOF. Pass that on with a half:close: dst can still send it's reply back, but knows no more data is coming
	if tc, ok := dst.(*net.TCPConn); ok {
		tc.CloseWrite()
	}
}