package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0700); err != nil {
		t.Fatal(err)
	}
}

func TestStatus(t *testing.T) {
	cli := filepath.Join(t.TempDir(), "tailscale")
	write(t, cli, `#!/bin/sh
[ "$*" = "status --json" ] || exit 1
cat <<'JSON'
{
  "BackendState": "Running",
  "CurrentTailnet": {"MagicDNSSuffix": "tail.ts.net"},
  "Self": {"DNSName": "phone.tail.ts.net.", "TailscaleIPs": ["100.64.0.1"]},
  "Peer": {
    "offline": {"InNetworkMap":true,"Online":false,"DNSName":"NAS.tail.ts.net.","TailscaleIPs":["100.64.0.2","fd7a:115c:a1e0::2"]},
    "foreign": {"InNetworkMap":true,"DNSName":"www.example.com.","TailscaleIPs":["100.64.0.3"]},
    "invalid": {"InNetworkMap":true,"DNSName":"bad\\nname.tail.ts.net.","TailscaleIPs":["100.64.0.4"]},
    "removed": {"InNetworkMap":false,"DNSName":"gone.tail.ts.net.","TailscaleIPs":["100.64.0.5"]}
  }
}
JSON
`)
	s, err := readStatus(context.Background(), cli)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"100.64.0.1 phone.tail.ts.net phone", "100.64.0.2 nas.tail.ts.net nas", "fd7a:115c:a1e0::2 nas.tail.ts.net nas"}
	if got := s.records(); !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for _, state := range []string{"NeedsLogin", "Stopped", "NoState"} {
		s.BackendState = state
		if len(s.records()) != 0 {
			t.Errorf("retained records in %s", state)
		}
	}
}

func TestMerge(t *testing.T) {
	records := []string{"100.64.0.2 nas.tail.ts.net nas", "100.64.0.3 pc.tail.ts.net pc"}
	for _, original := range []string{"", "127.0.0.1 localhost", "# comment\n127.0.0.1 localhost\n"} {
		got, err := merge([]byte(original), records)
		if err != nil || !strings.Contains(string(got), strings.Join(records, "\n")) {
			t.Fatalf("merge: %q, %v", got, err)
		}
		again, err := merge(got, records)
		if err != nil || !bytes.Equal(got, again) {
			t.Fatalf("repeat changed file: %q, %v", again, err)
		}
		clean, err := merge(got, nil)
		if err != nil || string(clean) != original {
			t.Fatalf("cleanup: %q, %v", clean, err)
		}
	}
	original := "10.0.0.1 router NAS # local\n0.0.0.0 pc.tail.ts.net\n"
	got, err := merge([]byte(original), records)
	if err != nil || !strings.Contains(string(got), "100.64.0.2 nas.tail.ts.net\n") || strings.Contains(string(got), "100.64.0.3") {
		t.Fatalf("conflict: %q, %v", got, err)
	}
	got, err = merge(append(got, "# user edit\n"...), nil)
	if err != nil || string(got) != original+"# user edit\n" {
		t.Fatalf("lost user edit: %q, %v", got, err)
	}
	for _, bad := range []string{string(begin), string(end), string(end) + string(begin), strings.Repeat(string(begin)+string(end), 2)} {
		if _, err := merge([]byte(bad), records); err == nil {
			t.Errorf("accepted malformed block %q", bad)
		}
	}
}

func TestProviderAndSync(t *testing.T) {
	dir := t.TempDir()
	root, path, info := dir+"/modules", dir+"/etc/hosts", dir+"/mountinfo"
	provider := root + "/some-provider"
	source := provider + "/system/etc/hosts"
	for _, file := range []string{source, path} {
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
	}
	const original = "127.0.0.1 localhost\n"
	write(t, source, original)
	if err := os.Link(source, path); err != nil {
		t.Fatal(err)
	}
	check := func(want bool, cleanup bool) {
		t.Helper()
		f, err := openHosts(path, root, info, cleanup)
		if f != nil {
			f.Close()
		}
		if (err == nil) != want || err != nil && !errors.Is(err, unavailable) {
			t.Fatalf("want available=%v, got %v", want, err)
		}
	}
	write(t, info, "")
	check(false, false)
	write(t, info, "87 29 8:1 /hosts "+path+" rw - ext4 /dev/dm-0 rw\n")
	check(true, false)
	var c cache
	apply := func(records ...string) string {
		t.Helper()
		f, err := openHosts(path, root, info, false)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := c.update(f, records); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	record := "100.64.0.2 nas.tail.ts.net nas"
	first := apply(record)
	if !strings.Contains(first, record) {
		t.Fatal(first)
	}
	if err := os.Chtimes(path, time.Unix(1, 0), time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	apply(record)
	apply(record)
	if c.file.ModTime().Unix() != 1 {
		t.Error("rewrote unchanged file")
	}
	write(t, source, original+"0.0.0.0 ads.example\n")
	if got := apply(record); !strings.Contains(got, record) || !strings.Contains(got, "ads.example") {
		t.Fatal(got)
	}
	if got := apply("100.64.0.5 pc.tail.ts.net pc"); strings.Contains(got, "nas") || !strings.Contains(got, "pc.tail") {
		t.Fatal(got)
	}
	if got := apply(); got != original+"0.0.0.0 ads.example\n" {
		t.Fatal(got)
	}
	if err := os.Rename(source, source+".old"); err != nil {
		t.Fatal(err)
	}
	write(t, source, original)
	check(false, false) // another mount owns hosts
	write(t, info, "87 29 0:47 / "+dir+"/etc rw - overlay KSU rw,lowerdir=/system/etc,upperdir="+filepath.Dir(source)+",workdir=/work\n")
	check(true, false)
	write(t, provider+"/disable", "")
	check(false, false)
	check(true, true)
}

func TestNoMount(t *testing.T) {
	dir := t.TempDir()
	root, path, info := dir+"/modules", dir+"/system/etc/hosts", dir+"/mountinfo"
	provider := root + "/bindhosts"
	source, nm := provider+"/system/etc/hosts", root+"/nomount/bin/nm"
	for _, file := range []string{path, source, nm} {
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write(t, info, "")
	write(t, path, "system file\n")
	write(t, source, "127.0.0.1 localhost\n")
	write(t, nm, `#!/bin/sh
[ "$*" = "rule list --json" ] || exit 1
cat "$0.json"
`)
	rule := `{"virtual":"` + path + `","real":"` + source + `"}`
	valid := `[{"virtual":"/other","whiteout":true},` + rule + `]`
	check := func(rules string, cleanup, want bool) {
		t.Helper()
		write(t, nm+".json", rules)
		f, err := openHosts(path, root, info, cleanup)
		if f != nil {
			defer f.Close()
			if f.Name() != source {
				t.Fatalf("opened %q instead of the backing file", f.Name())
			}
		}
		if (err == nil) != want {
			t.Fatalf("rules %s: want available=%v, got %v", rules, want, err)
		}
	}
	check(valid, false, false) // installed but inactive
	if err := os.Symlink(root+"/nomount", dir+"/metamodule"); err != nil {
		t.Fatal(err)
	}
	check(valid, false, true)
	for _, bad := range []string{
		"[]", "invalid", "[" + rule + "," + rule + "]",
		strings.Replace(valid, source, path, 1),
		strings.Replace(valid, path, "/other", 1),
		strings.Replace(valid, `"real":`, `"uid":1000,"real":`, 1),
	} {
		check(bad, false, false)
	}
	write(t, provider+"/disable", "")
	check(valid, false, false)
	check(valid, true, true)
	if err := os.Rename(source, source+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, source); err != nil {
		t.Fatal(err)
	}
	check(valid, true, false)
}
