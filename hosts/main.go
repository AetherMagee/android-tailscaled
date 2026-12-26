// Command ts-hosts syncs tailnet names into an existing systemless hosts mount.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	hostsPath = "/system/etc/hosts"
	modules   = "/data/adb/modules"
)

var unavailable = errors.New("enable Systemless Hosts and reboot to activate a writable hosts file")

func enabled(dir string) bool {
	for _, flag := range []string{"disable", "remove"} {
		if _, err := os.Stat(filepath.Join(dir, flag)); !os.IsNotExist(err) {
			return false
		}
	}
	return true
}

// NoMount redirects file opens without a mount or matching inode numbers.
// Only accept a single, global file rule. UID filters and other special
// rules add fields beyond "virtual" and "real".
func noMountSource(root, path string, cleanup bool) (string, error) {
	dir := filepath.Join(root, "nomount")
	active, err := filepath.EvalSymlinks(filepath.Join(root, "..", "metamodule"))
	if err != nil || active != dir || (!cleanup && !enabled(dir)) {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, filepath.Join(dir, "bin/nm"), "rule", "list", "--json").Output()
	if err != nil {
		return "", fmt.Errorf("query NoMount rules: %w", err)
	}
	var rules []map[string]any
	if err := json.Unmarshal(out, &rules); err != nil {
		return "", fmt.Errorf("decode NoMount rules: %w", err)
	}
	var source string
	for _, rule := range rules {
		if rule["virtual"] != path {
			continue
		}
		real, _ := rule["real"].(string)
		if source != "" || len(rule) != 2 || real == "" {
			return "", unavailable
		}
		source = real
	}
	return source, nil
}

// Magisk bind-mounts the module file. Some KernelSU/APatch providers mount
// /system/etc themselves with their module directory as the overlay upperdir.
func mounted(info string, path, source string, sameFile bool) bool {
	overlay := false
	for _, line := range strings.Split(info, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 10 {
			continue
		}
		switch fields[4] {
		case path:
			return sameFile
		case filepath.Dir(path):
			overlay = fields[len(fields)-3] == "overlay" &&
				slices.Contains(strings.Split(fields[len(fields)-1], ","), "upperdir="+filepath.Dir(source))
		}
	}
	return overlay
}

func openHosts(path, root, mountInfo string, cleanup bool) (*os.File, error) {
	info, err := os.ReadFile(mountInfo)
	if err != nil {
		return nil, err
	}
	current, err := os.Stat(path)
	if err != nil || !current.Mode().IsRegular() {
		return nil, unavailable
	}
	sources, err := filepath.Glob(root + "/*/system/etc/hosts")
	if err != nil {
		return nil, err
	}
	redirect, err := noMountSource(root, path, cleanup)
	if err != nil {
		return nil, err
	}
	for _, source := range sources {
		dir := strings.TrimSuffix(source, "/system/etc/hosts")
		if !cleanup && !enabled(dir) {
			continue
		}
		src, err := os.Lstat(source)
		if err != nil || !src.Mode().IsRegular() {
			continue
		}
		target, expected := path, current
		if redirect != "" {
			// Open only a known module file, never an arbitrary CLI-supplied path.
			if source != redirect {
				continue
			}
			if resolved, err := filepath.EvalSymlinks(source); err != nil || resolved != source {
				continue
			}
			target, expected = source, src
		} else if !mounted(string(info), path, source, os.SameFile(current, src)) {
			continue
		}
		// Never create, replace or remount the system file. Opening without
		// O_TRUNC tests write access even on a read-only mount as root.
		f, err := os.OpenFile(target, os.O_RDWR|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return nil, fmt.Errorf("systemless hosts is not writable: %w", err)
		}
		if st, err := f.Stat(); err == nil && os.SameFile(st, expected) {
			return f, nil
		}
		f.Close()
	}
	return nil, unavailable
}

type cache struct {
	file    os.FileInfo
	records []string
}

func unchanged(a, b os.FileInfo) bool {
	return a != nil && os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime() == b.ModTime()
}

func (c *cache) update(f *os.File, records []string) error {
	// Serialize cleanup and sync. Other hosts apps may ignore advisory locks.
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	before, err := f.Stat()
	if err != nil {
		return err
	}
	if unchanged(c.file, before) && slices.Equal(c.records, records) {
		return nil
	}
	old := make([]byte, before.Size())
	if _, err := io.ReadFull(f, old); err != nil {
		return err
	}
	next, err := merge(old, records)
	if err != nil {
		return err
	}
	if !bytes.Equal(old, next) {
		if now, err := f.Stat(); err != nil || !unchanged(before, now) {
			return errors.New("hosts changed during sync, retrying later")
		}
		// Keep the mounted inode and avoid rewriting large adblock lists.
		i := 0
		for i < len(old) && i < len(next) && old[i] == next[i] {
			i++
		}
		if _, err := f.WriteAt(next[i:], int64(i)); err != nil {
			return err
		}
		if len(next) < len(old) {
			if err := f.Truncate(int64(len(next))); err != nil {
				return err
			}
		}
		before, err = f.Stat()
		if err != nil {
			return err
		}
	}
	c.file, c.records = before, records
	return nil
}

func syncHosts(c *cache, records []string, cleanup bool) error {
	f, err := openHosts(hostsPath, modules, "/proc/self/mountinfo", cleanup)
	if err != nil {
		return err
	}
	defer f.Close()
	return c.update(f, records)
}

func readStatus(ctx context.Context, cli string) (status, error) {
	var s status
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, cli, "status", "--json").Output()
	if err != nil {
		return s, err
	}
	err = json.Unmarshal(out, &s)
	return s, err
}

func watch(cli string, pid int) {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	var c cache
	var lastError string
	for ctx.Err() == nil {
		if syscall.Kill(pid, 0) == syscall.ESRCH {
			if err := syncHosts(&c, nil, true); err != nil {
				log.Print(err)
			}
			return
		}
		s, err := readStatus(ctx, cli)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = syncHosts(&c, s.records(), false)
		}
		if err == nil {
			lastError = ""
		} else if err.Error() != lastError {
			log.Print(err)
			lastError = err.Error()
		}
		delay := 30 * time.Second
		if s.BackendState == "Starting" {
			delay = 3 * time.Second
		}
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
	}
}

func main() {
	log.SetPrefix("ts-hosts: ")
	log.SetFlags(0)
	switch {
	case len(os.Args) == 2 && os.Args[1] == "check":
		f, err := openHosts(hostsPath, modules, "/proc/self/mountinfo", false)
		if err != nil {
			log.Fatal(err)
		}
		f.Close()
	case len(os.Args) == 2 && os.Args[1] == "clean":
		if err := syncHosts(&cache{}, nil, true); err != nil {
			log.Fatal(err)
		}
	case len(os.Args) == 4 && os.Args[1] == "watch":
		pid, err := strconv.Atoi(os.Args[3])
		if err != nil || pid <= 1 {
			log.Fatal("invalid daemon pid")
		}
		watch(os.Args[2], pid)
	default:
		log.Fatal("usage: ts-hosts check | clean | watch CLI PID")
	}
}
