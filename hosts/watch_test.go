package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func TestWatch(t *testing.T) {
	dir := t.TempDir()
	socket, path := dir+"/sock", dir+"/hosts"
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan string, 1)
	var snapshot atomic.Value
	var reads, opens atomic.Int32
	setPeer := func(name string) {
		snapshot.Store(fmt.Sprintf(`{"BackendState":"Running","CurrentTailnet":{"MagicDNSSuffix":"tail.ts.net"},
			"Peer":{"key":{"InNetworkMap":true,"DNSName":"%s.tail.ts.net.","TailscaleIPs":["100.64.0.2"]}}}`, name))
	}
	setPeer("nas")
	mux := http.NewServeMux()
	mux.HandleFunc("/localapi/v0/watch-ipn-bus", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "mask=32770" {
			t.Errorf("unexpected IPN mask %q", r.URL.RawQuery)
		}
		fmt.Fprintln(w, `{"State":0}`)
		w.(http.Flusher).Flush()
		for {
			select {
			case <-r.Context().Done():
				return
			case event := <-events:
				if event == "" {
					return // simulate a dropped stream
				}
				fmt.Fprintln(w, event)
				w.(http.Flusher).Flush()
			}
		}
	})
	mux.HandleFunc("/localapi/v0/status", func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		io.WriteString(w, snapshot.Load().(string))
	})
	server := &http.Server{Handler: mux}
	go server.Serve(listener)
	defer server.Close()

	base := "127.0.0.1 localhost\n"
	write(t, path, base)
	var open provider = func(cleanup bool) (*os.File, error) {
		opens.Add(1)
		return os.OpenFile(path, os.O_RDWR, 0)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		open.watch(ctx, socket, os.Getpid())
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("watch did not stop")
		}
	}()

	wait := func(name string) {
		t.Helper()
		want := base
		if name != "" {
			want += "\n" + string(begin) + "100.64.0.2 " + name + ".tail.ts.net " + name + "\n" + string(end)
		}
		deadline := time.Now().Add(4 * time.Second)
		for {
			got, err := os.ReadFile(path)
			if err == nil && string(got) == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("want %q, got %q (%v)", want, got, err)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	wait("nas")
	events <- `{"PeerChangedPatch":[{"Online":true}],"Engine":{}}`
	time.Sleep(100 * time.Millisecond)
	if reads.Load() != 1 || opens.Load() != 1 {
		t.Fatalf("unnecessary refresh: %d status reads, %d file opens", reads.Load(), opens.Load())
	}

	setPeer("new")
	events <- `{"PeersChanged":[{"ID":1}]}`
	wait("new")
	base = "# replaced\n"
	write(t, path+".new", base)
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
	wait("new")
	base = "# rewritten\n"
	write(t, path, base)
	wait("new")
	if reads.Load() != 2 {
		t.Fatalf("file updates triggered status requests: %d", reads.Load())
	}
	snapshot.Store(`{"BackendState":"Running","CurrentTailnet":{"MagicDNSSuffix":"tail.ts.net"}}`)
	events <- `{"PeersRemoved":[1]}`
	wait("")
	setPeer("back")
	events <- ""
	wait("back")
	snapshot.Store(`{"BackendState":"Stopped"}`)
	events <- `{"State":2}`
	wait("")
}

func TestDaemonExit(t *testing.T) {
	path := t.TempDir() + "/hosts"
	const base = "127.0.0.1 localhost\n"
	write(t, path, base+"\n"+string(begin)+"100.64.0.1 nas\n"+string(end))
	var open provider = func(cleanup bool) (*os.File, error) {
		if !cleanup {
			t.Fatal("expected cleanup")
		}
		return os.OpenFile(path, os.O_RDWR, 0)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	// This is above Linux's maximum PID, so the daemon is known to be absent.
	open.watch(ctx, "", 1<<30)
	if got, err := os.ReadFile(path); err != nil || string(got) != base {
		t.Fatalf("cleanup after daemon exit: %q, %v", got, err)
	}
}
