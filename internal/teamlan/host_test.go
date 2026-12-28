package teamlan

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func sample() config {
	return config{Interface: "en0", Subnet: "10.8.4.0/24", Router: "10.8.4.1", MAC: "02:11:0a:33:44:55", Routes: []route{{Handle: "reader", SandboxID: "guest-id", EnvironmentID: "expected", Port: 3030}}}
}
func TestNetworkPins(t *testing.T) {
	members := map[string]Member{"reader": {SandboxID: "guest-id"}}
	cfg := sample()
	if cfg.validate(members) != nil || !cfg.matchesARP("? (10.8.4.1) at 2:11:a:33:44:55 on en0 ifscope [ethernet]") {
		t.Fatal("valid pins")
	}
	for _, row := range []string{"? (10.8.4.1) at 2:11:a:33:44:55 on en1", "? (10.8.4.1) at 2:11:a:33:44:54 on en0", "? (10.8.4.1) at (incomplete) on en0"} {
		if cfg.matchesARP(row) {
			t.Fatal(row)
		}
	}
	for i, change := range []func(*config){
		func(c *config) { c.Subnet = "0.0.0.0/0" },
		func(c *config) { c.Router = "10.8.5.1" },
		func(c *config) { c.Routes[0].SandboxID = "changed" },
		func(c *config) { c.Routes[0].EnvironmentID = "invalid environment" },
		func(c *config) { c.Routes[0].Port = 80 },
		func(c *config) { c.Routes = append(c.Routes, c.Routes[0]) },
	} {
		c := sample()
		change(&c)
		if c.validate(members) == nil {
			t.Fatal(i)
		}
	}
}
func fakeT3(id string) dialer {
	return func(ctx context.Context, _ route) (net.Conn, error) {
		a, b := net.Pipe()
		go func() {
			defer b.Close()
			in := bufio.NewReader(b)
			req, err := http.ReadRequest(in)
			if err != nil || req.URL.Path != discovery {
				return
			}
			body := fmt.Sprintf(`{"environmentId":%q}`, id)
			fmt.Fprintf(b, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
			io.Copy(b, in)
		}()
		return a, nil
	}
}
func TestVerifyAndHandoff(t *testing.T) {
	cfg := sample()
	ip := netip.MustParseAddr("127.0.0.1")
	ctx := t.Context()
	if _, err := cfg.check(ctx, ip, fakeT3("other"), true); err == nil {
		t.Fatal("wrong identity")
	}
	if _, err := cfg.check(ctx, ip, fakeT3("expected"), true); err != nil {
		t.Fatal(err)
	}
	l, err := start(ctx, ip, netip.PrefixFrom(ip, 32), 0, cfg.Routes[0], fakeT3("expected"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.stop()
	c, err := net.Dial("tcp4", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if identify(c, "expected") != nil {
		t.Fatal("probe")
	}
	c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err = c.Write([]byte("test")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err = io.ReadFull(c, buf); err != nil || string(buf) != "test" {
		t.Fatal(err)
	}
	l.stop()
	if _, err = c.Read(buf); err == nil || os.IsTimeout(err) {
		t.Fatal("client still connected", err)
	}
}
func TestRejectOffSubnetAndRemove(t *testing.T) {
	ctx := t.Context()
	l, err := start(ctx, netip.MustParseAddr("127.0.0.1"), netip.MustParsePrefix("10.8.4.0/24"), 0, sample().Routes[0], func(context.Context, route) (net.Conn, error) { t.Error("off subnet connected"); return nil, invalid })
	if err != nil {
		t.Fatal(err)
	}
	defer l.stop()
	c, err := net.Dial("tcp4", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(time.Second))
	if _, err = c.Read(make([]byte, 1)); err == nil || os.IsTimeout(err) {
		t.Fatal(err)
	}
	root := t.TempDir()
	file := filepath.Join(root, "lan.enabled.json")
	if os.WriteFile(file, []byte("{}"), 0600) != nil {
		t.Fatal()
	}
	for range 2 {
		if err := Control(ctx, "remove", root, nil, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestProbeAllowsSSHStartupBeforeIdentity(t *testing.T) {
	if testing.Short() {
		t.Skip("exercises the local identity deadline")
	}
	slow := func(ctx context.Context, r route) (net.Conn, error) {
		a, b := net.Pipe()
		go func() {
			defer b.Close()
			select {
			case <-ctx.Done():
				return
			case <-time.After(5100 * time.Millisecond):
			}
			c, _ := fakeT3("expected")(ctx, r)
			defer c.Close()
			go io.Copy(c, b)
			io.Copy(b, c)
		}()
		return a, nil
	}
	if err := probe(t.Context(), slow, sample().Routes[0]); err != nil {
		t.Fatal(err)
	}
}
