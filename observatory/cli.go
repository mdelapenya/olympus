package observatory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const cliUsage = `Usage:
  olympus serve --team TEAM_ROOT [--mapping FILE] [--probe-dir DIR]
  olympus observatory serve [--probe-dir DIR] TEAM_ROOT
  olympus observatory serve [--probe-dir DIR] --mapping FILE [--login] [--profiles TEAM_ROOT]
  olympus observatory demo
  olympus observatory export [OUTPUT-DIR]
  olympus observatory probe observe LIMIT git|t3
  olympus observatory probe read KIND REF PAGE
`

func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "observatory" {
		return runObservatory(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 && (args[0] == "--demo" || args[0] == "--mapping" || args[0] == "--probe-dir" || args[0] == "demo" || args[0] == "serve" || args[0] == "probe") {
		return runObservatory(ctx, args, stdout, stderr)
	}
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		fmt.Fprint(stdout, cliUsage)
		return 0
	}
	if len(args) == 1 && !strings.HasPrefix(args[0], "-") {
		// The legacy invocation accepted a team root without a subcommand.
		if info, err := os.Stat(args[0]); err == nil && info.IsDir() {
			return runObservatory(ctx, []string{"serve", args[0]}, stdout, stderr)
		}
	}
	fmt.Fprint(stderr, cliUsage)
	return 1
}

func runObservatory(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprint(stdout, cliUsage)
		return 0
	}
	if len(args) == 2 && (args[1] == "--help" || args[1] == "-h") {
		switch args[0] {
		case "serve", "demo", "probe", "export":
			fmt.Fprint(stdout, cliUsage)
			return 0
		}
	}
	var err error
	switch args[0] {
	case "export":
		dest := filepath.Join("dist", "olympus")
		if len(args) > 2 || len(args) == 2 && (args[1] == "" || strings.HasPrefix(args[1], "-")) {
			err = errors.New("invalid export arguments")
			break
		}
		if len(args) == 2 {
			dest = args[1]
		}
		err = exportDemo(embeddedWeb, dest)
	case "probe":
		err = runProbe(ctx, args[1:], stdout)
	case "demo", "--demo":
		if len(args) == 1 {
			err = runHTTP(ctx, ServerConfig{Demo: true}, Collection{}, stdout)
		} else {
			err = errors.New("invalid demo arguments")
		}
	case "serve", "--mapping", "--probe-dir":
		if args[0] == "serve" {
			args = args[1:]
		}
		var cfg ServerConfig
		var collection Collection
		cfg, collection, err = parseServe(args)
		if err == nil {
			err = runHTTP(ctx, cfg, collection, stdout)
		}
	default:
		fmt.Fprint(stderr, cliUsage)
		return 1
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func parseServe(args []string) (ServerConfig, Collection, error) {
	var cfg ServerConfig
	var collection Collection
	var profiles, team string
	invalid := errors.New("invalid serve arguments: use --team DIR [--mapping FILE], or --mapping FILE [--profiles DIR]")
	seen := map[string]bool{}
	operands := false
	for len(args) > 0 {
		current := args[0]
		args = args[1:]
		if !operands && current == "--" {
			operands = true
			continue
		}
		value, hasValue := "", false
		if !operands && strings.HasPrefix(current, "--") {
			current, value, hasValue = strings.Cut(current, "=")
		}
		if !operands && strings.HasPrefix(current, "--") {
			if seen[current] {
				return cfg, collection, invalid
			}
			seen[current] = true
			if current == "--login" {
				if hasValue {
					return cfg, collection, invalid
				}
				cfg.Login = true
				continue
			}
			var dest *string
			switch current {
			case "--team":
				dest = &team
			case "--profiles":
				dest = &profiles
			case "--mapping":
				dest = &collection.Mapping
			case "--probe-dir":
				dest = &collection.ProbeDir
			default:
				return cfg, collection, invalid
			}
			if !hasValue {
				if len(args) == 0 || strings.HasPrefix(args[0], "--") {
					return cfg, collection, invalid
				}
				value, args = args[0], args[1:]
			}
			if value == "" {
				return cfg, collection, invalid
			}
			*dest = value
			continue
		}
		if !operands && strings.HasPrefix(current, "-") || current == "" || collection.Root != "" {
			return cfg, collection, invalid
		}
		collection.Root = current
	}
	if team != "" {
		if collection.Root != "" || profiles != "" {
			return cfg, collection, invalid
		}
		collection.Root = team
	} else if collection.Root != "" && (collection.Mapping != "" || profiles != "") {
		return cfg, collection, invalid
	}
	if collection.Root == "" && collection.Mapping == "" {
		// Cwd is considered only when it itself contains a valid team inventory.
		cwd, err := os.Getwd()
		if err != nil {
			return cfg, collection, invalid
		}
		raw, err := readTeamInventory(cwd)
		if err != nil {
			return cfg, collection, errors.New("pass --team DIR from outside a team root")
		}
		if _, err := Inventory(raw, false); err != nil {
			return cfg, collection, errors.New("pass --team DIR with a valid team inventory")
		}
		collection.Root = cwd
	}
	if collection.Mapping == "" && (profiles != "" || cfg.Login) {
		return cfg, collection, invalid
	}
	if collection.ProbeDir == "" {
		executable, err := os.Executable()
		if err != nil {
			return cfg, collection, errors.New("cannot locate executable")
		}
		collection.ProbeDir = filepath.Dir(executable)
	}
	for _, path := range []*string{&collection.Root, &collection.Mapping, &collection.ProbeDir, &profiles} {
		if *path != "" {
			absolute, err := filepath.Abs(*path)
			if err != nil {
				return cfg, collection, errors.New("cannot resolve local path")
			}
			*path = absolute
		}
	}
	if collection.Mapping != "" {
		cfg.ProfilesRoot = profiles
		if collection.Root != "" {
			cfg.ProfilesRoot = collection.Root
		}
		cfg.ReaderKeyFile = os.Getenv("OLYMPUS_READER_KEY_FILE")
		cfg.ReadActivity = collection.ReadActivity
	} else {
		cfg.ProfilesRoot = collection.Root
	}
	if collection.Root != "" {
		cfg.SupervisorReport = os.Getenv("OLYMPUS_SUPERVISOR_REPORT")
	}
	return cfg, collection, nil
}

func runHTTP(ctx context.Context, config ServerConfig, collection Collection, stdout io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	port := int64(7777)
	if value, exists := os.LookupEnv("PORT"); exists {
		var ok bool
		port, ok = parseSafeDecimal(value)
		if !ok || port > 65535 {
			return errors.New("invalid PORT")
		}
	}
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(port)})
	if err != nil {
		return errors.New("cannot listen on IPv4 loopback")
	}
	defer listener.Close()
	actual := listener.Addr().(*net.TCPAddr).Port
	if !config.Demo {
		collection.cache = newProbeCache()
		defer collection.cache.close()
		if config.ReadActivity != nil {
			config.ReadActivity = collection.ReadActivity
		}
	}
	handler, err := NewServer(config, actual)
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	fmt.Fprintf(stdout, "Olympus Observatory · http://127.0.0.1:%d\n", actual)
	if handler.ticket != "" {
		fmt.Fprintf(stdout, "Private reader (one use, expires in 5 minutes) · http://127.0.0.1:%d/#login=%s\n", actual, handler.ticket)
	}
	collected := make(chan struct{})
	go func() {
		defer close(collected)
		if !config.Demo {
			collection.audience = handler
			collection.Collect(ctx, handler.Publish)
		}
	}()
	wait := make(chan struct{})
	go func() {
		defer close(wait)
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if server.Shutdown(shutdown) != nil {
			_ = server.Close()
		}
	}()
	err = server.Serve(listener)
	cancel()
	<-wait
	<-collected
	if !errors.Is(err, http.ErrServerClosed) {
		return errors.New("HTTP server failed")
	}
	return nil
}

func runProbe(ctx context.Context, args []string, stdout io.Writer) error {
	failure := errors.New("probe failed")
	workspace, err := os.Getwd()
	if err != nil {
		return failure
	}
	workspace, err = filepath.EvalSymlinks(workspace)
	if err != nil {
		return failure
	}
	var value any
	probe := Probe{}
	switch {
	case len(args) == 3 && args[0] == "observe":
		limit, ok := parseSafeDecimal(args[1])
		if !ok || int64(int(limit)) != limit || (args[2] != "git" && args[2] != "t3") {
			return failure
		}
		value, err = probe.Observe(ctx, workspace, int(limit), args[2] == "t3")
	case len(args) == 4 && args[0] == "read":
		ref, refOK := parseSafeDecimal(args[2])
		page, pageOK := parseSafeDecimal(args[3])
		if !readerKind(args[1]) || !refOK || !pageOK {
			return failure
		}
		value, err = probe.Read(ctx, workspace, args[1], ref, page)
	default:
		return failure
	}
	if err != nil || json.NewEncoder(stdout).Encode(value) != nil {
		return failure
	}
	return nil
}

// ServeTeamRoot validates serve arguments and reports the team selected for
// observation. An empty root denotes standalone mapping mode. The canonical
// dispatcher can additionally validate this root as a team checkout before it
// starts the server, without duplicating Observatory's argument parser.
func ServeTeamRoot(args []string) (string, error) {
	_, collection, err := parseServe(args)
	return collection.Root, err
}
