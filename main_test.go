package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"locale/internal/web"
)

// freeAddr finds a port nobody listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return addr
}

// Told to stop, the server lets a request under way finish, then stops its
// own work, and only then returns, so the database is closed last.
func TestServeStopsInOrder(t *testing.T) {
	addr := freeAddr(t)
	started := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		time.Sleep(300 * time.Millisecond)
		io.WriteString(w, "done")
	})
	ctx, cancel := context.WithCancel(context.Background())
	var order []string
	served := make(chan error, 1)
	go func() {
		served <- serve(ctx, web.HTTPServer(addr, h), func() { order = append(order, "work stopped") })
	}()

	// wait for the server to listen, then send a slow request
	var resp *http.Response
	answered := make(chan error, 1)
	go func() {
		var err error
		for i := 0; i < 50; i++ {
			if resp, err = http.Get("http://" + addr + "/"); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		answered <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the request never reached the server")
	}
	cancel() // the stop arrives while the request is under way

	if err := <-answered; err != nil {
		t.Fatalf("the request under way was cut off: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "done" {
		t.Errorf("the request under way got %q", body)
	}
	select {
	case err := <-served:
		if err != nil {
			t.Errorf("serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return")
	}
	if len(order) != 1 {
		t.Errorf("the server's own work was stopped %d times", len(order))
	}
	if _, err := http.Get("http://" + addr + "/"); err == nil {
		t.Errorf("the server still answers after stopping")
	}
}

// A port that is taken is an error, and the server's own work is stopped too.
func TestServeReportsAPortInUse(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	stopped := false
	err = serve(context.Background(), web.HTTPServer(l.Addr().String(), http.NotFoundHandler()), func() { stopped = true })
	if err == nil || !stopped {
		t.Errorf("serve on a taken port: %v, work stopped: %v", err, stopped)
	}
}
