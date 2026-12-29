// Package gateway manages only the host rules for explicitly enabled gateways.
// It never installs client-side routes to advertised external subnets.
package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/eWloYW8/GraphWAN/internal/model"
)

type Entry struct {
	Interface string
	Overlay   netip.Prefix
	Subnet    netip.Prefix
	Mode      model.GatewayMode
}

type Manager struct {
	id          model.ID
	entries     []Entry
	initialized bool
	configured  bool
	dirty       bool
}

var interfaceName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,14}$`)

func (m *Manager) Apply(ctx context.Context, id model.ID, entries []Entry) error {
	if err := id.Validate(); err != nil {
		return err
	}
	if m.id != "" && m.id != id {
		return errors.New("gateway identity changed")
	}
	next := slices.Clone(entries)
	for _, e := range next {
		if !interfaceName.MatchString(e.Interface) || !e.Overlay.IsValid() || !e.Subnet.IsValid() {
			return errors.New("invalid gateway interface or prefix")
		}
	}
	slices.SortFunc(next, func(a, b Entry) int {
		if c := strings.Compare(a.Interface, b.Interface); c != 0 {
			return c
		}
		if a.Subnet.Bits() != b.Subnet.Bits() {
			return b.Subnet.Bits() - a.Subnet.Bits()
		}
		return strings.Compare(a.Subnet.String(), b.Subnet.String())
	})
	if m.initialized && !m.dirty && slices.Equal(m.entries, next) {
		return nil
	}
	if !m.configured && !m.dirty && !automatic(next) && skipInitialEmptyApply {
		m.id = id
		m.entries = next
		m.initialized = true
		return nil
	}
	hadConfigured := m.configured
	m.id = id
	m.initialized = true
	if err := applyPlatform(ctx, id, next, hadConfigured); err != nil {
		// Restore owned rules after partial command failures, never disable shared
		// forwarding settings that another application may now rely on.
		if !automatic(next) && !automatic(m.entries) {
			m.dirty = true
			return err
		}
		recovery, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		rollback := applyPlatform(recovery, id, m.entries, hadConfigured || automatic(next))
		m.dirty = rollback != nil
		if rollback != nil && automatic(next) {
			m.configured = true
		}
		return errors.Join(err, rollback)
	}
	m.entries, m.initialized = next, true
	m.configured = automatic(next)
	m.dirty = false
	return nil
}

func (m *Manager) Close() error {
	if !m.initialized {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return m.Apply(ctx, m.id, nil)
}

func automatic(entries []Entry) bool {
	for _, e := range entries {
		if e.Mode != model.GatewayOff {
			return true
		}
	}
	return false
}

func isUnavailable(output string) bool {
	lower := strings.ToLower(output)
	return strings.Contains(lower, "operation not permitted") ||
		strings.Contains(lower, "permission denied") ||
		strings.Contains(lower, "protocol not supported") ||
		strings.Contains(lower, "address family not supported") ||
		strings.Contains(lower, "operation not supported")
}

// Resolve administrative tools from fixed system paths before falling back to PATH.
func tool(name string) (string, error) {
	if runtime.GOOS != "windows" {
		for _, dir := range []string{"/usr/sbin", "/sbin", "/usr/bin", "/bin"} {
			if p, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
				return p, nil
			}
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("automatic gateway requires %s", name)
}

func effectivePrefixes(entries []Entry, target Entry) []netip.Prefix {
	prefixes := []netip.Prefix{target.Subnet.Masked()}
	for _, other := range entries {
		if other.Interface != target.Interface || other.Mode != model.GatewayOff {
			continue
		}
		if other.Subnet.Bits() <= target.Subnet.Bits() || !target.Subnet.Overlaps(other.Subnet) {
			continue
		}
		var next []netip.Prefix
		for _, p := range prefixes {
			next = append(next, subtractPrefix(p, other.Subnet)...)
		}
		prefixes = next
	}
	return prefixes
}

func subtractPrefix(outer, cut netip.Prefix) []netip.Prefix {
	outer, cut = outer.Masked(), cut.Masked()
	if outer.Addr().Is4() != cut.Addr().Is4() || !outer.Overlaps(cut) {
		return []netip.Prefix{outer}
	}
	if cut.Bits() <= outer.Bits() {
		return nil
	}
	var out []netip.Prefix
	cur := outer
	for cur.Bits() < cut.Bits() {
		left, right := splitPrefix(cur)
		if left.Overlaps(cut) {
			out = append(out, right)
			cur = left
		} else {
			out = append(out, left)
			cur = right
		}
	}
	return out
}

func splitPrefix(p netip.Prefix) (netip.Prefix, netip.Prefix) {
	bits := p.Bits()
	addr := p.Addr()
	if addr.Is4() {
		raw := addr.As4()
		left := netip.PrefixFrom(netip.AddrFrom4(raw), bits+1).Masked()
		raw[bits/8] |= 1 << (7 - uint(bits%8))
		right := netip.PrefixFrom(netip.AddrFrom4(raw), bits+1).Masked()
		return left, right
	}
	raw := addr.As16()
	left := netip.PrefixFrom(netip.AddrFrom16(raw), bits+1).Masked()
	raw[bits/8] |= 1 << (7 - uint(bits%8))
	right := netip.PrefixFrom(netip.AddrFrom16(raw), bits+1).Masked()
	return left, right
}

func command(ctx context.Context, name, input string, args ...string) (string, error) {
	path, err := tool(name)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stdin = strings.NewReader(input)
	// Commands have bounded inputs; cap diagnostic output independently.
	out := &limitedOutput{}
	cmd.Stdout, cmd.Stderr = out, out
	err = cmd.Run()
	if err != nil {
		return out.text.String(), fmt.Errorf("%s: %w: %s", name, err, out.text.String())
	}
	return out.text.String(), nil
}

type limitedOutput struct{ text strings.Builder }

func (w *limitedOutput) Write(b []byte) (int, error) {
	n := len(b)
	if remaining := 8192 - w.text.Len(); remaining > 0 {
		if len(b) > remaining {
			b = b[:remaining]
		}
		w.text.Write(b)
	}
	return n, nil
}
