// Command yardmaster is a minimal high-performance LLM proxy for CLI agents.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/bacnh85/yardmaster/internal/auth"
	"github.com/bacnh85/yardmaster/internal/config"
	"github.com/bacnh85/yardmaster/internal/provider"
	"github.com/bacnh85/yardmaster/internal/proxy"
	"github.com/bacnh85/yardmaster/internal/server"
	"github.com/bacnh85/yardmaster/internal/store"
)

// overridable at link time: -ldflags "-X main.version=…" (CI/Dockerfile stamp it)
var version = "0.1.0"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "run":
		cmdRun(os.Args[2:])
	case "key":
		cmdKey(os.Args[2:])
	case "bench":
		cmdBench(os.Args[2:])
	case "oauth":
		cmdOAuth(os.Args[2:])
	case "password":
		cmdPassword(os.Args[2:])
	case "version", "--version", "-v":
		fmt.Println("yardmaster", version)
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `yardmaster — self-hosted LLM proxy for CLI agents

usage:
  yardmaster run [-c config.yaml] [-listen 127.0.0.1:8787]   start the proxy + dashboard
  yardmaster key add NAME                                     generate an API key (prints YAML)
  yardmaster password hash [-p PASSWORD]                      hash an admin password for config.yaml
  yardmaster oauth import claude-code|codex|opencode [file]
                                                              import a CLI subscription login (prints YAML)
  yardmaster bench [-c config.yaml] [flags]                   run the perf harness
  yardmaster version
`)
}

func cmdRun(args []string) {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	listen := fs.String("listen", "", "override listen addr")
	cfgPath := fs.String("c", "", "config path")
	fs.Parse(args)
	if *cfgPath == "" {
		*cfgPath = os.Getenv("AGENT_ROUTER_CONFIG")
	}
	if *cfgPath == "" {
		*cfgPath = "config.yaml"
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fatal(err)
	}
	if *listen != "" {
		cfg.Listen = *listen
	}
	if os.Getenv("AR_ALLOW_ANON_ADMIN") == "1" && !isLoopbackListen(cfg.Listen) {
		fatal(fmt.Errorf("AR_ALLOW_ANON_ADMIN=1 is only allowed on loopback listen addresses (got %q)", cfg.Listen))
	}
	if !isLoopbackListen(cfg.Listen) && !cfg.PasswordLoginDisabled() &&
		config.IsWeakPassword(cfg.AdminPassword) && os.Getenv("YARDMASTER_ALLOW_WEAK_PASSWORD") != "1" {
		fatal(fmt.Errorf("refusing to listen on non-loopback address %q with weak/default admin_password; set a strong or `yardmaster password hash` admin_password, enable SSO-only, or bind 127.0.0.1:8787", cfg.Listen))
	}

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		fatal(err)
	}
	defer st.Close()

	reg := provider.New(cfg)
	keys := auth.NewKeyStore(cfg.Keys)
	pool := auth.NewOAuthPool(st)
	defer pool.Close()
	pool.RegisterConfig(cfg)
	p := proxy.NewProxy(reg, st, cfg.CostFor)
	p.Pool = pool
	p.Version = version
	p.DumpDir = os.Getenv("YARDMASTER_DUMP_DIR")
	p.EnableComboDiagnostics(os.Getenv("YARDMASTER_COMBO_DIAGNOSTICS"))
	srv := server.New(p, keys, st, *cfgPath, cfg.AdminPassword, version)
	srv.ConfigureSSO(cfg.SSO)
	stopQuota := srv.StartQuotaRefresher(60 * time.Second) // quotaTTL: bounds skip_when_exhausted staleness
	defer stopQuota()
	stopRetention := srv.StartRetentionPruner(time.Hour) // request-history pruning per config retention_days
	defer stopRetention()
	runCtx, stopRun := context.WithCancel(context.Background())
	defer stopRun()
	go srv.WarmCatalogs(runCtx)

	httpSrv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	httpSrv.RegisterOnShutdown(srv.BeginShutdown)
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		for sig := range sigCh {
			if sig == syscall.SIGHUP {
				if err := srv.Reload(); err != nil {
					fmt.Fprintf(os.Stderr, "yardmaster: reload failed: %v\n", err)
				}
				continue
			}
			fmt.Println("\nshutting down (in-flight streams drain)...")
			stopRun()
			stopQuota()
			stopRetention()
			srv.BeginShutdown()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			err := httpSrv.Shutdown(ctx)
			cancel()
			if err != nil {
				fmt.Fprintf(os.Stderr, "yardmaster: shutdown: %v\n", err)
			}
			return
		}
	}()

	ssoStatus := "disabled"
	if cfg.SSO != nil && cfg.SSO.Enabled {
		ssoStatus = cfg.SSO.EffectiveProviderName()
	}
	fmt.Printf("yardmaster %s listening on %s (db: %s, providers: %d, keys: %d, sso: %s)\n",
		version, cfg.Listen, cfg.DBPath, len(cfg.Providers), len(cfg.Keys), ssoStatus)
	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		fatal(err)
	}
	signal.Stop(sigCh)
	<-shutdownDone
}

func cmdKey(args []string) {
	if len(args) < 2 || args[0] != "add" {
		fatal(fmt.Errorf("usage: yardmaster key add NAME"))
	}
	name := args[1]
	k := config.GenKey()
	out, _ := json.MarshalIndent([]map[string]any{
		{"key": k, "name": name, "allow": []string{"*"}},
	}, "", "  ")
	fmt.Printf("add to your config under `keys:`:\n\n  keys:\n    %s\n\n(key starts with ar- — give it to your CLI agent)\n",
		string(out))
}

func isLoopbackListen(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func cmdPassword(args []string) {
	if len(args) < 1 || args[0] != "hash" {
		fatal(fmt.Errorf("usage: yardmaster password hash [-p PASSWORD]"))
	}
	fs := flag.NewFlagSet("password hash", flag.ExitOnError)
	pw := fs.String("p", "", "plaintext password (if omitted, reads from stdin)")
	fs.Parse(args[1:])
	plain := *pw
	if plain == "" {
		b, err := io.ReadAll(io.LimitReader(os.Stdin, 4096))
		if err != nil {
			fatal(err)
		}
		plain = strings.TrimRight(string(b), "\r\n")
	}
	if plain == "" {
		fatal(fmt.Errorf("password must not be empty"))
	}
	h, err := config.HashPassword(plain)
	if err != nil {
		fatal(err)
	}
	fmt.Printf("admin_password: %q\n", h)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "yardmaster:", err)
	os.Exit(1)
}
