package main

import (
	"bytes"
	"errors"
	"net/netip"
	"regexp"
	"slices"
	"strings"
)

// Only use names and addresses assigned by Tailscale, never reported OS hostnames.
type node struct {
	DNSName      string
	TailscaleIPs []netip.Addr
	InNetworkMap bool
}

type status struct {
	BackendState   string
	CurrentTailnet struct{ MagicDNSSuffix string }
	Self           node
	Peer           map[string]node
}

var label = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func (s status) records() []string {
	suffix := strings.ToLower(strings.TrimSuffix(s.CurrentTailnet.MagicDNSSuffix, "."))
	if s.BackendState != "Running" || suffix == "" {
		return nil
	}
	for _, part := range strings.Split(suffix, ".") {
		if !label.MatchString(part) {
			return nil
		}
	}
	var lines []string
	add := func(n node) {
		name := strings.ToLower(strings.TrimSuffix(n.DNSName, "."))
		short, domain, ok := strings.Cut(name, ".")
		if !ok || domain != suffix || len(name) > 253 || !label.MatchString(short) {
			return
		}
		for _, ip := range n.TailscaleIPs {
			if ip.IsGlobalUnicast() && ip.Zone() == "" {
				lines = append(lines, ip.String()+" "+name+" "+short)
			}
		}
	}
	add(s.Self)
	for _, p := range s.Peer {
		if p.InNetworkMap {
			add(p)
		}
	}
	slices.Sort(lines)
	return slices.Compact(lines)
}

var (
	begin = []byte("# BEGIN android-tailscaled\n")
	end   = []byte("# END android-tailscaled\n")
)

// Replace only our block. Refuse ambiguous markers rather than risk losing user entries.
func merge(data []byte, records []string) ([]byte, error) {
	i, j := bytes.Index(data, begin), bytes.Index(data, end)
	if i >= 0 || j >= 0 {
		if i < 0 || j < i || (i > 0 && data[i-1] != '\n') || data[j-1] != '\n' ||
			bytes.Count(data, begin) != 1 || bytes.Count(data, end) != 1 {
			return nil, errors.New("malformed android-tailscaled hosts block")
		}
		after := data[j+len(end):]
		// We add a separator even if the original file lacks a final newline.
		if i > 0 && (len(after) == 0 || i > 1 && data[i-2] == '\n') {
			i--
		}
		data = append(data[:i:i], after...)
	}
	if len(records) == 0 {
		return data, nil
	}

	// Only track tailnet names. Adblock lists can have millions of aliases.
	taken := make(map[string]bool)
	for _, record := range records {
		fields := strings.Fields(record)
		taken[fields[1]], taken[fields[2]] = false, false
	}
	taken["localhost"] = true
	for line := range bytes.Lines(data) {
		line, _, _ = bytes.Cut(line, []byte("#"))
		first := true
		for field := range bytes.FieldsSeq(line) {
			if first {
				first = false
				continue
			}
			name := strings.ToLower(string(field))
			if _, ok := taken[name]; ok {
				taken[name] = true
			}
		}
	}
	var block bytes.Buffer
	for _, record := range records {
		fields := strings.Fields(record)
		if taken[fields[1]] {
			continue
		}
		if taken[fields[2]] {
			record = fields[0] + " " + fields[1]
		}
		block.WriteString(record + "\n")
	}
	if block.Len() == 0 {
		return data, nil
	}
	out := bytes.NewBuffer(make([]byte, 0, len(data)+block.Len()+len(begin)+len(end)+1))
	out.Write(data)
	if len(data) > 0 {
		out.WriteByte('\n')
	}
	out.Write(begin)
	out.Write(block.Bytes())
	out.Write(end)
	return out.Bytes(), nil
}
