package teamlan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/mdelapenya/olympus/internal/privatejson"
)

// A member comes from the supervisor's validated manifest. The LAN config
// cannot choose a transport, guest command or arbitrary upstream address.
type Member struct {
	Guest, SandboxID string
	Ready            func(context.Context) error
}
type route struct {
	Handle, SandboxID, EnvironmentID string
	Port                             int
}
type config struct {
	Interface, Subnet, Router, MAC string
	Routes                         []route
}

var invalid = errors.New("check private LAN configuration, enrollment and network pins")

func (cfg config) validate(members map[string]Member) error {
	prefix, err := netip.ParsePrefix(cfg.Subnet)
	router, e := netip.ParseAddr(cfg.Router)
	mac, m := net.ParseMAC(cfg.MAC)
	if err != nil || e != nil || m != nil || len(mac) != 6 || mac[0]&1 != 0 || !prefix.Addr().Is4() || !prefix.Addr().IsPrivate() || prefix.Bits() < 24 || prefix.Bits() > 30 || prefix.Masked() != prefix || !prefix.Contains(router) || !identity.MatchString(cfg.Interface) || len(cfg.Routes) == 0 {
		return invalid
	}
	ports, ids, handles := map[int]bool{}, map[string]bool{}, map[string]bool{}
	for _, r := range cfg.Routes {
		member, ok := members[r.Handle]
		if !ok || member.SandboxID != r.SandboxID || r.SandboxID == "" || !identity.MatchString(r.EnvironmentID) || r.Port < 1024 || r.Port > 65535 || ports[r.Port] || ids[r.EnvironmentID] || handles[r.Handle] {
			return invalid
		}
		ports[r.Port], ids[r.EnvironmentID], handles[r.Handle] = true, true, true
	}
	return nil
}

func (cfg config) local(ctx context.Context) (netip.Addr, error) {
	iface, err := net.InterfaceByName(cfg.Interface)
	if err != nil || iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
		return netip.Addr{}, invalid
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return netip.Addr{}, invalid
	}
	var addr netip.Addr
	for _, a := range addrs {
		p, err := netip.ParsePrefix(a.String())
		if err == nil && p.Masked().String() == cfg.Subnet {
			addr = p.Addr()
		}
	}
	if !addr.IsValid() {
		return addr, invalid
	}
	check, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	gateway, err := exec.CommandContext(check, "/usr/sbin/ipconfig", "getoption", cfg.Interface, "router").Output()
	if err != nil || strings.TrimSpace(string(gateway)) != cfg.Router {
		return netip.Addr{}, invalid
	}
	row, err := exec.CommandContext(check, "/usr/sbin/arp", "-n", cfg.Router).Output()
	if err != nil || !cfg.matchesARP(string(row)) {
		return netip.Addr{}, invalid
	}
	return addr, nil
}
func (cfg config) matchesARP(row string) bool {
	fields := strings.Fields(row)
	if len(fields) < 6 || fields[1] != "("+cfg.Router+")" || fields[2] != "at" || fields[4] != "on" || fields[5] != cfg.Interface {
		return false
	}
	parts := strings.Split(fields[3], ":")
	for i, v := range parts {
		if len(v) == 1 {
			parts[i] = "0" + v
		}
	}
	got, err := net.ParseMAC(strings.Join(parts, ":"))
	want, _ := net.ParseMAC(cfg.MAC)
	return err == nil && got.String() == want.String()
}

type dialer func(context.Context, route) (net.Conn, error)

// Use the existing pinned SSH transport. No sandbox port publication or
// detached bridge is necessary. A stopped guest fails its inventory check.
func transport(members map[string]Member) dialer {
	return func(ctx context.Context, r route) (net.Conn, error) {
		m := members[r.Handle]

		cmd := exec.CommandContext(ctx, "ssh", "-T", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=6", "--", m.Guest+".sbx", "exec ~/.local/state/olympus/reviewer/agent t3-tunnel "+r.EnvironmentID)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
		a, b := net.Pipe()
		cmd.Stdout = b
		in, err := cmd.StdinPipe()
		if err != nil {
			a.Close()
			b.Close()
			return nil, err
		}
		if err = cmd.Start(); err != nil {
			a.Close()
			b.Close()
			in.Close()
			return nil, err
		}
		go func() { _, _ = io.Copy(in, b); in.Close() }()
		go func() { _ = cmd.Wait(); b.Close() }()
		return a, nil
	}
}

func probe(ctx context.Context, dial dialer, r route) error {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	c, err := dial(ctx, r)
	if err != nil {
		return err
	}
	defer c.Close()
	return identifyWithin(c, r.EnvironmentID, 12*time.Second)
}

type listener struct {
	net.Listener
	cancel context.CancelFunc
}

func (l listener) stop() { l.cancel(); _ = l.Close() }

func start(ctx context.Context, ip netip.Addr, subnet netip.Prefix, port int, r route, dial dialer) (listener, error) {
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: ip.AsSlice(), Port: port})
	if err != nil {
		return listener{}, err
	}
	run, cancel := context.WithCancel(ctx)
	go func() {
		defer cancel()
		slots := make(chan struct{}, 32)
		for {
			c, err := ln.AcceptTCP()
			if err != nil {
				return
			}
			if !subnet.Contains(c.RemoteAddr().(*net.TCPAddr).AddrPort().Addr()) {
				c.Close()
				continue
			}
			select {
			case slots <- struct{}{}:
			default:
				c.Close()
				continue
			}
			go func() {
				defer func() { <-slots }()
				defer c.Close()
				session, stop := context.WithCancel(run)
				defer stop()
				unhook := context.AfterFunc(session, func() { c.Close() })
				defer unhook()
				upstream, err := dial(session, r)
				if err != nil {
					return
				}
				defer upstream.Close()
				done := make(chan struct{}, 2)
				go func() { _, _ = io.Copy(c, upstream); done <- struct{}{} }()
				go func() { _, _ = io.Copy(upstream, c); done <- struct{}{} }()
				select {
				case <-session.Done():
				case <-done:
				}
			}()
		}
	}()
	return listener{ln, cancel}, nil
}

type report struct {
	Checked   time.Time
	Endpoints map[string]string
}

func read(path string, out any) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return invalid
	}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, out) != nil {
		return invalid
	}
	return nil
}
func (cfg config) check(ctx context.Context, ip netip.Addr, dial dialer, trial bool) (report, error) {
	result := report{Checked: time.Now().UTC(), Endpoints: map[string]string{}}
	for _, r := range cfg.Routes {
		addr := net.JoinHostPort(ip.String(), fmt.Sprint(r.Port))
		if trial {
			l, err := start(ctx, ip, netip.PrefixFrom(ip, 32), 0, r, dial)
			if err != nil {
				return result, err
			}
			defer l.stop()
			addr = l.Addr().String()
		}
		c, err := net.DialTimeout("tcp4", addr, 3*time.Second)
		if err != nil {
			return result, fmt.Errorf("%s: %w", r.Handle, unavailable)
		}
		// Include inventory, SSH setup and guest verification on a new tunnel.
		err = identifyWithin(c, r.EnvironmentID, 20*time.Second)
		c.Close()
		if err != nil {
			return result, fmt.Errorf("%s: %w", r.Handle, err)
		}
		result.Endpoints[r.Handle] = "http://" + addr
	}
	return result, nil
}

// Control installs only after forwarding on temporary, host-only test ports.
// The daemon watches the private approved copy, never the editable draft.
func Control(ctx context.Context, op, root string, members map[string]Member, out io.Writer) error {
	approved := filepath.Join(root, "lan.enabled.json")
	status := filepath.Join(root, "lan.status.json")
	if op == "remove" {
		if err := os.Remove(approved); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	path := approved
	trial := op == "verify" || op == "install"
	if trial {
		path = filepath.Join(root, "lan.json")
	} else if op != "status" && op != "endpoints" {
		return invalid
	}
	var cfg config
	if read(path, &cfg) != nil || cfg.validate(members) != nil {
		return invalid
	}
	ip, err := cfg.local(ctx)
	if err != nil {
		return err
	}
	if !trial {
		var current report
		if read(status, &current) != nil || time.Since(current.Checked) > 45*time.Second || len(current.Endpoints) != len(cfg.Routes) {
			return unavailable
		}
		for _, r := range cfg.Routes {
			if current.Endpoints[r.Handle] != fmt.Sprintf("http://%s:%d", ip, r.Port) {
				return unavailable
			}
		}
	}
	var dial dialer
	if trial {
		sessions := map[string]dialer{}
		for _, r := range cfg.Routes {
			t := new(tunnel)
			defer t.close()
			if err := t.refresh(ctx, members[r.Handle], r, transport(members)); err != nil {
				return fmt.Errorf("%s: %w", r.Handle, err)
			}
			sessions[r.Handle] = openStream(t.session)
		}
		dial = func(ctx context.Context, r route) (net.Conn, error) { return sessions[r.Handle](ctx, r) }
	}
	result, err := cfg.check(ctx, ip, dial, trial)
	if err != nil {
		return err
	}
	if op == "install" {
		if err = privatejson.WriteDurable(approved, cfg, 0600); err != nil {
			return err
		}
	}
	if trial {
		fmt.Fprintln(out, "Verified", len(result.Endpoints), "T3 routes on temporary ports.")
		return nil
	}
	return json.NewEncoder(out).Encode(result)
}

// Run reconciles network changes independently of review execution.
func Run(ctx context.Context, root string, members map[string]Member) {
	approved := filepath.Join(root, "lan.enabled.json")
	status := filepath.Join(root, "lan.status.json")
	active := map[string]listener{}
	tunnels := map[string]*tunnel{}
	reset := func() {
		for k, l := range active {
			l.stop()
			delete(active, k)
		}
		for k, t := range tunnels {
			t.close()
			delete(tunnels, k)
		}
		_ = os.Remove(status)
	}
	reset()
	defer reset()
	var last config
	var lastIP netip.Addr
	dial := transport(members)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	var next time.Time
	for {
		var cfg config
		if read(approved, &cfg) != nil || cfg.validate(members) != nil {
			if lastIP.IsValid() {
				reset()
				lastIP = netip.Addr{}
			}
		} else {
			ip, err := cfg.local(ctx)

			if err != nil || ip != lastIP || !reflect.DeepEqual(cfg, last) {
				reset()
				lastIP = netip.Addr{}
				next = time.Time{}
			}
			if err == nil && time.Now().After(next) {
				last, lastIP = cfg, ip
				next = time.Now().Add(15 * time.Second)
				prefix, _ := netip.ParsePrefix(cfg.Subnet)
				result := report{Endpoints: map[string]string{}}
				var wg sync.WaitGroup
				ok := make([]bool, len(cfg.Routes))
				for i, r := range cfg.Routes {
					t := tunnels[r.Handle]
					if t == nil {
						t = new(tunnel)
						tunnels[r.Handle] = t
					}
					wg.Go(func() { ok[i] = t.refresh(ctx, members[r.Handle], r, dial) == nil })
				}
				wg.Wait()
				current, err := cfg.local(ctx)
				var still config
				if err != nil || current != ip || read(approved, &still) != nil || !reflect.DeepEqual(cfg, still) {
					reset()
					lastIP = netip.Addr{}
				} else {
					for i, r := range cfg.Routes {
						l, exists := active[r.Handle]
						if !ok[i] {
							tunnels[r.Handle].close()
							if exists {
								l.stop()
								delete(active, r.Handle)
							}
							continue
						}
						if !exists {
							open := openStream(tunnels[r.Handle].session)
							guard := func(session context.Context, route route) (net.Conn, error) {
								current, err := cfg.local(session)
								var live config
								if err != nil || current != ip || read(approved, &live) != nil || !reflect.DeepEqual(cfg, live) {
									return nil, invalid
								}
								return open(session, route)
							}
							l, err = start(ctx, ip, prefix, r.Port, r, guard)
							if err != nil {
								tunnels[r.Handle].close()
								continue
							}
							active[r.Handle] = l
						}
						result.Endpoints[r.Handle] = "http://" + l.Addr().String()
					}
					result.Checked = time.Now().UTC()
					if privatejson.Write(status, result, 0600) != nil {
						reset()
						lastIP = netip.Addr{}
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
