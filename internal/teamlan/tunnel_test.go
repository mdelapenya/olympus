package teamlan

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"
)

func TestTunnelReuseAndRecovery(t *testing.T) {
	ctx := t.Context()
	r := sample().Routes[0]
	starts, checks := 0, 0
	m := Member{Ready: func(context.Context) error { checks++; return nil }}
	connect := func(ctx context.Context, _ route) (net.Conn, error) {
		starts++
		a, b := net.Pipe()
		go serve(ctx, b, func(_ context.Context, c net.Conn) {
			in := bufio.NewReader(c)
			if _, err := http.ReadRequest(in); err != nil {
				return
			}
			body := `{"environmentId":"expected"}`
			fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
			io.Copy(c, in)
		})
		return a, nil
	}
	var tun tunnel
	defer tun.close()
	for range 2 {
		if err := tun.refresh(ctx, m, r, connect); err != nil {
			t.Fatal(err)
		}
	}
	dial := openStream(tun.session)
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			c, err := dial(ctx, r)
			if err != nil {
				t.Error(err)
				return
			}
			defer c.Close()
			if err = identify(c, r.EnvironmentID); err != nil {
				t.Error(err)
				return
			}
			c.SetDeadline(time.Now().Add(2 * time.Second))
			msg := fmt.Sprintf("client-%02d", i)
			if _, err = io.WriteString(c, msg); err != nil {
				t.Error(err)
				return
			}
			buf := make([]byte, len(msg))
			if _, err = io.ReadFull(c, buf); err != nil || string(buf) != msg {
				t.Error("wrong stream", err)
			}
		})
	}
	wg.Wait()
	if starts != 1 || checks != 2 {
		t.Fatalf("started %d, checked %d", starts, checks)
	}
	if err := probe(ctx, dial, route{EnvironmentID: "wrong"}); err == nil {
		t.Fatal("wrong identity")
	}
	tun.close()
	if _, err := dial(ctx, r); err == nil {
		t.Fatal("stale tunnel accepted a client")
	}
	if err := tun.refresh(ctx, Member{Ready: func(context.Context) error { return unavailable }}, r, connect); err == nil || starts != 1 {
		t.Fatal("started offline guest")
	}
	if err := tun.refresh(ctx, m, r, connect); err != nil || starts != 2 {
		t.Fatal("failed to reconnect", err)
	}
}
