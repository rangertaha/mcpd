package cli

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/coreos/go-systemd/v22/daemon"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/urfave/cli/v3"

	"github.com/rangertaha/mcpd/internal"
	"github.com/rangertaha/mcpd/internal/app"
	"github.com/rangertaha/mcpd/internal/config"
	"github.com/rangertaha/mcpd/internal/metrics"
	"github.com/rangertaha/mcpd/internal/server"
)

func logLevel(s string) slog.Level {
	switch s {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	}
	return slog.LevelInfo
}

func serveCmd(g *globals) *cli.Command {
	var listen string
	cmd := &cli.Command{
		Name:  "serve",
		Usage: "Run the daemon: MCP on a Unix socket and optional HTTP",
		Description: `Run mcpd as a long-lived service. It serves MCP (Streamable HTTP) on its
Unix socket and, with --listen or the listen setting, on TCP with a bearer
token. Providers stay warm between runs; runs execute concurrently.`,
		Action: run(exact(0), func(ctx context.Context, cmd *cli.Command, _ []string) error {
			cfg, err := config.Load(g.dirs.ConfigFile())
			if err != nil {
				return err
			}
			log := slog.New(slog.NewTextHandler(g.stderr, &slog.HandlerOptions{Level: logLevel(cfg.LogLevel)}))
			idle, _ := cfg.Idle()
			a, err := app.Open(ctx, g.dirs, app.Options{Idle: idle, Log: log, Stderr: g.stderr})
			if err != nil {
				return err
			}
			defer a.Close()
			if n, err := a.Store.Interrupted(ctx); err != nil {
				return err
			} else if n > 0 {
				log.Warn("marked runs interrupted by a previous crash", "runs", n)
			}
			if listen == "" {
				listen = a.Config.Listen
			}
			return serve(ctx, a, log, listen)
		}),
	}
	cmd.Flags = append(cmd.Flags, &cli.StringFlag{Name: "listen", Usage: "TCP address for MCP over HTTP, such as 127.0.0.1:8765 (bearer token required)", Destination: &listen})
	return cmd
}

func serve(ctx context.Context, a *app.App, log *slog.Logger, listen string) error {
	srv := server.New(a)
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Logger: log, SessionTimeout: time.Hour})
	mux := http.NewServeMux()
	stopping := make(chan struct{})
	mux.Handle("/mcp", streamsEnd(stopping, handler))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })

	var servers []*http.Server
	errc := make(chan error, 3)

	// Unix socket: access is controlled by the file's permissions.
	// The lock says whether the socket is ours: only its holder may
	// remove a leftover socket, and only it removes the socket at
	// shutdown, so a second serve never takes a live daemon's socket.
	if err := a.Dirs.EnsureRuntime(); err != nil {
		return err
	}
	sock := a.Dirs.Socket()
	unlock, err := lockServe(sock + ".lock")
	if errors.Is(err, errServing) {
		return fmt.Errorf("%s: %w (stop it first, e.g. systemctl stop mcpd)", sock, err)
	} else if err != nil {
		return fmt.Errorf("lock %s: %w", sock, err)
	}
	defer unlock()
	if c, err := net.DialTimeout("unix", sock, time.Second); err == nil {
		c.Close() // a daemon that does not take the lock (an older mcpd)
		return fmt.Errorf("%s: %w (it answers on the socket)", sock, errServing)
	}
	_ = os.Remove(sock) // left by a daemon that is gone
	ul, err := net.Listen("unix", sock)
	if err != nil {
		return fmt.Errorf("listen %s: %w", sock, err)
	}
	if err := os.Chmod(sock, 0o660); err != nil {
		return err
	}
	us := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	servers = append(servers, us)
	go func() { errc <- us.Serve(ul) }()
	log.Info("serving MCP", "socket", sock, "version", internal.VERSION)

	if listen != "" {
		token, err := loadToken(tokenPath(a.Dirs.State))
		if err != nil {
			return err
		}
		tl, err := net.Listen("tcp", listen)
		if err != nil {
			return err
		}
		ts := &http.Server{Handler: bearer(token, mux), ReadHeaderTimeout: 10 * time.Second}
		servers = append(servers, ts)
		go func() { errc <- ts.Serve(tl) }()
		log.Info("serving MCP over HTTP", "url", "http://"+tl.Addr().String()+"/mcp", "token_file", tokenPath(a.Dirs.State))
	}
	if a.Config.MetricsListen != "" {
		ml, err := net.Listen("tcp", a.Config.MetricsListen)
		if err != nil {
			return err
		}
		mm := http.NewServeMux()
		mm.Handle("/metrics", promhttp.HandlerFor(metrics.Registry, promhttp.HandlerOpts{}))
		ms := &http.Server{Handler: mm, ReadHeaderTimeout: 10 * time.Second}
		servers = append(servers, ms)
		go func() { errc <- ms.Serve(ml) }()
		log.Info("serving metrics", "url", "http://"+ml.Addr().String()+"/metrics")
	}
	go func() {
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				metrics.PoolSize.Set(float64(a.Pool.Size()))
			}
		}
	}()
	_, _ = daemon.SdNotify(false, daemon.SdNotifyReady)

	select {
	case <-ctx.Done():
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	_, _ = daemon.SdNotify(false, daemon.SdNotifyStopping)
	log.Info("shutting down")
	close(stopping) // end agents' event streams; other requests get the grace period
	sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, s := range servers {
		_ = s.Shutdown(sctx)
	}
	_ = os.Remove(sock)
	return nil
}

// streamsEnd ends GET requests (an agent's event stream, which stays
// open while it is connected) when stopping closes, so shutdown does
// not wait for them; requests doing work keep the grace period.
func streamsEnd(stopping <-chan struct{}, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			next.ServeHTTP(w, r)
			return
		}
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		go func() {
			select {
			case <-stopping:
				cancel()
			case <-ctx.Done():
			}
		}()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func bearer(token string, next http.Handler) http.Handler {
	want := []byte(token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		// The scheme is case-insensitive (RFC 7235); the token is not.
		scheme, got, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if !strings.EqualFold(scheme, "Bearer") || subtle.ConstantTimeCompare([]byte(strings.TrimLeft(got, " ")), want) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="mcpd"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// tokenPath is the file holding the HTTP bearer token.
func tokenPath(stateDir string) string { return filepath.Join(stateDir, "http.token") }

// minToken is the shortest bearer token accepted from the token file.
const minToken = 16

// loadToken returns the HTTP bearer token in file p, creating it on first
// use, or replacing it when the file is empty (left by a crash, or
// cleared to rotate the token): with an empty token no request could
// authenticate. A token that is set but short is refused.
func loadToken(p string) (string, error) {
	b, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if tok := strings.TrimSpace(string(b)); tok != "" {
		if len(tok) < minToken {
			return "", fmt.Errorf("%s: the token is %d characters; use at least %d, or empty the file to have a new one made", p, len(tok), minToken)
		}
		return tok, nil
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(buf)
	f, err := os.CreateTemp(filepath.Dir(p), ".http.token-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString(tok + "\n"); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(f.Name(), p); err != nil {
		return "", err
	}
	return tok, nil
}

func mcpCmd(g *globals) *cli.Command {
	return &cli.Command{
		Name:  "mcp",
		Usage: "Serve MCP on stdin/stdout, for agents that start mcpd themselves",
		Description: `Serve mcpd's tools over MCP on stdin and stdout. Register it in an agent's
MCP settings as a stdio server with the command: mcpd mcp`,
		Action: run(exact(0), func(ctx context.Context, cmd *cli.Command, _ []string) error {
			cfg, err := config.Load(g.dirs.ConfigFile())
			if err != nil {
				return err
			}
			idle, _ := cfg.Idle()
			log := slog.New(slog.NewTextHandler(g.stderr, &slog.HandlerOptions{Level: logLevel(cfg.LogLevel)}))
			a, err := app.Open(ctx, g.dirs, app.Options{Idle: idle, Log: log, Stderr: g.stderr})
			if err != nil {
				return err
			}
			defer a.Close()
			err = server.New(a).Run(ctx, &mcp.StdioTransport{})
			if errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		}),
	}
}

func initCmd(g *globals) *cli.Command {
	var yes bool
	cmd := &cli.Command{
		Name:  "init",
		Usage: "Set up directories, the secret key and settings",
		Description: `Create mcpd's directories and secret key, then ask for the main settings.
With --yes, keep the defaults without asking.`,
		Action: run(exact(0), func(ctx context.Context, cmd *cli.Command, _ []string) error {
			if err := g.dirs.Ensure(); err != nil {
				return err
			}
			p := g.dirs.ConfigFile()
			if !yes {
				cfg, err := config.Load(p)
				if err != nil {
					return err
				}
				for _, key := range []string{"listen", "metrics_listen", "auto_install", "max_concurrent_runs"} {
					s, _ := config.Lookup(key)
					v, err := g.ask(s.Help, s.Value(cfg))
					if err != nil {
						return err
					}
					if v == s.Value(cfg) {
						continue
					}
					if err := config.Set(p, key, v); err != nil {
						return err
					}
				}
			}
			return g.with(ctx, func(context.Context, *app.App) error {
				return g.fields(g.dirs, [2]string{"settings", p}, [2]string{"state", g.dirs.State}, [2]string{"cache", g.dirs.Cache},
					[2]string{"socket", g.dirs.Socket()}, [2]string{"next", "mcpd serve  (or: systemctl enable --now mcpd)"})
			})
		}),
	}
	cmd.Flags = append(cmd.Flags, &cli.BoolFlag{Name: "yes", Aliases: []string{"y"}, Usage: "accept defaults without asking", Destination: &yes})
	return cmd
}
