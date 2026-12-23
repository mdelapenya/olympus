package sandboxinventory

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	sandbox "github.com/docker/sandbox-sdk/go"
)

func TestLocalInventory(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("secondPageFails=%t", fail), func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("GET /v0/features", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"actions":{"sandbox.list":{"served":true}}}`)
			})
			mux.HandleFunc("GET /v0/sandboxes", func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Query().Get("page_cursor") {
				case "":
					fmt.Fprint(w, `{"sandboxes":[{"display_name":"first","id":"one","status":"running"}],"next_page_cursor":"next","total_count":2}`)
				case "next":
					if fail {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					fmt.Fprint(w, `{"sandboxes":[{"display_name":"second","id":"two","status":"stopped"}],"total_count":2}`)
				default:
					w.WriteHeader(http.StatusBadRequest)
				}
			})
			client := testClient(t, mux)
			got, err := list(t.Context(), client)
			if fail {
				if err == nil || got != nil {
					t.Fatalf("partial inventory accepted: %v, %v", got, err)
				}
				return
			}
			want := []Box{{Name: "first", ID: "one", Status: "running"}, {Name: "second", ID: "two", Status: "stopped"}}
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("inventory: %v, %v", got, err)
			}
		})
	}
}

func testClient(t *testing.T, mux *http.ServeMux) *sandbox.Client {
	t.Helper()
	dir, err := os.MkdirTemp("", "sdk-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "d.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: mux}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	client, err := sandbox.NewLocalClient(sandbox.WithLocalSocketPath(path))
	if err != nil {
		t.Fatal(err)
	}
	return client
}
