// Command jobd is the single gpu-jobd binary (leaf 06, master C6):
// `serve` wires the broker stack (store -> transport -> scheduler ->
// api.Service) and runs the serve loop; client verbs delegate to
// internal/cli; `mcp` delegates to internal/mcp.RunStdio once leaf 05
// lands (until then it reports not-built exactly like internal/cli).
package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"

	"gpu-jobd/internal/api"
	"gpu-jobd/internal/cli"
	"gpu-jobd/internal/mcp"
	"gpu-jobd/internal/scheduler"
	"gpu-jobd/internal/store"
	"gpu-jobd/internal/transport"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

// run dispatches one invocation and returns the process exit code.
// serve and mcp are owned here; every other verb passes through to
// cli.Main unchanged.
func run(args []string) int {
	if len(args) == 0 {
		return cli.Main(args)
	}
	switch args[0] {
	case "serve":
		return serveRun(args[1:])
	case "mcp":
		return mcpRun()
	default:
		return cli.Main(args)
	}
}

// mcpRun delegates to internal/mcp.RunStdio (leaf 05, present at build
// time). Returns 1 on runtime error, 0 on clean stdio EOF.
func mcpRun() int {
	if err := mcp.RunStdio(context.Background()); err != nil {
		fmt.Fprintf(os.Stdout, "jobd mcp: %v\n", err)
		return 1
	}
	return 0
}

// serveRun wires the broker exactly like the api/cli fixtures:
// store.Open -> transport selection (GPUJOBD_TRANSPORT env or --transport,
// default ssh) -> scheduler.New -> RegisterHost for every persisted host ->
// api.NewService + NewServer + ServeLoop until interrupted.
func serveRun(argv []string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(os.Stdout)
	addr := fs.String("addr", "127.0.0.1:7677", "listen address")
	db := fs.String("db", filepath.Join(homeDir(), ".gpu-jobd", "state.db"), "sqlite database path")
	tr := fs.String("transport", envOr("GPUJOBD_TRANSPORT", "ssh"), "transport: ssh | fake")
	if err := fs.Parse(argv); err != nil {
		return 1
	}
	if *tr != "ssh" && *tr != "fake" {
		fmt.Fprintf(os.Stdout, "jobd serve: bad --transport %q (want ssh|fake)\n", *tr)
		return 1
	}
	// fake is a test/dev-only transport: it never launches real work.
	if *tr == "fake" && !underGoTest() {
		fmt.Fprintln(os.Stdout, "jobd serve: WARNING: fake transport selected outside tests; jobs will not really run")
	}

	st, err := store.Open(*db)
	if err != nil {
		fmt.Fprintf(os.Stdout, "jobd serve: store.Open(%s): %v\n", *db, err)
		return 2
	}
	defer func() { _ = st.Close() }()

	var tp transport.Transport
	if *tr == "fake" {
		tp = transport.NewFake()
	} else {
		ssh, err := transport.NewSSH(transport.Config{})
		if err != nil {
			fmt.Fprintf(os.Stdout, "jobd serve: transport.NewSSH: %v\n", err)
			return 2
		}
		tp = ssh
	}

	sched := scheduler.New(st, tp, scheduler.Options{
		ProbeIntervalS: 60,
		PollIntervalS:  1,
		GraceTermS:     10,
		Backfill:       true,
		// Brief T: idle-lease expiry knobs (JOBD_LEASE_IDLE_S seconds,
		// default 600, 0 disables; JOBD_LEASE_IDLE_LOAD1, default 1.0).
		LeaseIdleS: envIntOr("JOBD_LEASE_IDLE_S", 600),
		IdleLoad1:  envFloatOr("JOBD_LEASE_IDLE_LOAD1", 1.0),
	})
	hosts, err := st.ListHosts()
	if err != nil {
		fmt.Fprintf(os.Stdout, "jobd serve: ListHosts: %v\n", err)
		return 2
	}
	for _, h := range hosts {
		if err := sched.RegisterHost(h); err != nil {
			fmt.Fprintf(os.Stdout, "jobd serve: RegisterHost(%s): %v\n", h.Name, err)
			return 2
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	svc := api.NewService(st, sched)
	srv := api.NewServer(svc, *addr)
	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()
	loopErr := make(chan error, 1)
	go func() { loopErr <- svc.ServeLoop(ctx) }()

	fmt.Fprintf(os.Stdout, "jobd serve: listening on %s (transport=%s db=%s)\n", *addr, *tr, *db)
	// Web UI notice (contract W1): literal per brief — never reveals
	// whether JOBD_WEB_PASS was overridden.
	fmt.Fprintf(os.Stdout, "jobd serve: web UI: http://%s/ (user from env, default admin)\n", *addr)
	select {
	case err := <-errCh:
		fmt.Fprintf(os.Stdout, "jobd serve: %v\n", err)
		stop()
		return 2
	case err := <-loopErr:
		if err != nil && err != context.Canceled {
			fmt.Fprintf(os.Stdout, "jobd serve: loop: %v\n", err)
			return 2
		}
	}
	_ = srv.Close()
	fmt.Fprintln(os.Stdout, "jobd serve: stopped")
	return 0
}

func homeDir() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return h
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// envIntOr reads an integer env override (brief T lease-idle knobs);
// unset/invalid falls back to def.
func envIntOr(key string, def int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// envFloatOr reads a float env override; unset/invalid falls back to def.
func envFloatOr(key string, def float64) float64 {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}

// underGoTest softens the fake-transport warning for in-process use.
func underGoTest() bool {
	return flag.Lookup("test.v") != nil
}
