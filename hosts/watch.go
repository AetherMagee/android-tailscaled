package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"slices"
	"syscall"
	"time"
)

// Only use the daemon's Unix socket, including for the long-lived IPN stream.
func localAPI(socket string) *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "unix", socket)
		},
		ResponseHeaderTimeout: 10 * time.Second,
		DisableKeepAlives:     true,
	}
}

func get(ctx context.Context, api *http.Transport, path string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", "http://local-tailscaled.sock/localapi/v0/"+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := api.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("%s: %s", path, resp.Status)
	}
	return resp.Body, nil
}

func readRecords(ctx context.Context, api *http.Transport) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	body, err := get(ctx, api, "status")
	if err != nil {
		return nil, err
	}
	defer body.Close()
	var s status
	if err := json.NewDecoder(body).Decode(&s); err != nil {
		return nil, err
	}
	return s.records(), nil
}

// Coalesce bursts while a snapshot is being read. The next refresh always
// reads current state, so no individual delta needs to be replayed.
func notify(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func watchIPN(ctx context.Context, api *http.Transport, changed chan<- struct{}) error {
	// ipn.NotifyInitialState seeds each connection after registration.
	// NotifyPeerPatches keeps online, last-seen and endpoint updates out of
	// PeersChanged. None of those narrow patches affect our records.
	const mask = 1<<1 | 1<<15
	body, err := get(ctx, api, fmt.Sprintf("watch-ipn-bus?mask=%d", mask))
	if err != nil {
		return err
	}
	defer body.Close()
	dec := json.NewDecoder(body)
	for {
		var n struct {
			State        *int
			SelfChange   *struct{}
			PeersChanged []struct{}
			PeersRemoved []int64
		}
		if err := dec.Decode(&n); err != nil {
			return err
		}
		if n.State != nil || n.SelfChange != nil || len(n.PeersChanged)+len(n.PeersRemoved) > 0 {
			notify(changed)
		}
	}
}

func watchFile(events *os.File, changed chan<- struct{}) error {
	// All events concern the same file. A single stat also reconciles
	// multiple writes or an overflow of the inotify queue.
	var buf [4096]byte
	for {
		if _, err := events.Read(buf[:]); err != nil {
			return err
		}
		notify(changed)
	}
}

func (open provider) session(ctx context.Context, api *http.Transport) error {
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		return err
	}
	events := os.NewFile(uintptr(fd), "inotify")
	defer events.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ipn, disk := make(chan struct{}, 1), make(chan struct{}, 1)
	failed := make(chan error, 2)
	go func() { failed <- watchIPN(ctx, api, ipn) }()
	go func() { failed <- watchFile(events, disk) }()

	var c cache
	var path string
	wd := -1
	for {
		records := c.records
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-failed:
			return err
		case <-ipn:
			records, err = readRecords(ctx, api)
			if err != nil {
				return err
			}
			if c.file != nil && slices.Equal(records, c.records) {
				continue
			}
		case <-disk:
			if st, err := os.Stat(path); err == nil && unchanged(c.file, st) {
				continue // includes our own writes
			}
		}

		f, err := open(false)
		if err != nil {
			return err
		}
		// Watch the verified backing file before updating it. Wait for
		// writers to close, and re-arm if the provider replaces the inode.
		path = f.Name()
		const mask = syscall.IN_CLOSE_WRITE | syscall.IN_MOVE_SELF | syscall.IN_DELETE_SELF | syscall.IN_ATTRIB
		next, err := syscall.InotifyAddWatch(fd, path, mask)
		if err == nil {
			if wd != -1 && wd != next {
				syscall.InotifyRmWatch(fd, uint32(wd))
			}
			wd = next
			err = c.update(f, records)
		}
		f.Close()
		if err != nil {
			return err
		}
	}
}

func (open provider) watch(ctx context.Context, socket string, pid int) {
	api := localAPI(socket)
	delay := time.Second
	var lastError string
	for ctx.Err() == nil {
		if syscall.Kill(pid, 0) == syscall.ESRCH {
			if err := open.clean(); err != nil {
				log.Print(err)
			}
			return
		}
		start := time.Now()
		err := open.session(ctx, api)
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) >= time.Minute {
			delay, lastError = time.Second, ""
		}
		if err.Error() != lastError {
			log.Print(err)
			lastError = err.Error()
		}
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
		delay = min(2*delay, time.Minute)
	}
}
