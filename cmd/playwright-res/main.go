// playwright-res: browser automation resource service (ARP over NATS) over a
// Node Playwright sidecar (playwright-core + headless Chromium).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/easydev-org/easy-agent-core/arp"
	"github.com/easydev-org/easy-agent-playwright-res/resources/playwright"
	"github.com/nats-io/nats.go"
)

func main() {
	var (
		addr      = flag.String("addr", ":8094", "admin HTTP address")
		natsURL   = flag.String("nats", "nats://127.0.0.1:4222", "NATS URL")
		sidecar   = flag.String("sidecar", "http://127.0.0.1:9222", "Playwright Node sidecar URL")
		filesURL  = flag.String("files-url", "http://127.0.0.1:8080", "public file service base URL")
		idle      = flag.Duration("idle-timeout", 10*time.Minute, "close idle browser contexts after this")
	)
	flag.Parse()
	sc := playwright.NewSidecar(*sidecar)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// wait for sidecar (best-effort; retry a bit)
	for i := 0; i < 30; i++ {
		if err := sc.Health(ctx); err == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	svc := playwright.New(playwright.Options{Backend: sc, Files: arp.NewFileClient(*filesURL), IdleTimeout: *idle})
	svc.StartReaper(ctx)
	nc, err := nats.Connect(*natsURL, nats.Name("arp:"+playwright.ServiceID))
	if err != nil {
		slog.Error("nats connect", "err", err)
		os.Exit(1)
	}
	srv := arp.NewServer(svc.ARP(), arp.Options{NATSConn: nc, FilesURL: *filesURL})
	svc.SetNotifier(func(c context.Context, rt, rid, evType string, payload any) error {
		return srv.NotifyEvent(c, rt, rid, evType, payload)
	})
	svc.StartEventPoll(ctx)
	go func() {
		mux := http.NewServeMux()
		mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "service": playwright.ServiceID})
		})
		slog.Info("playwright-res admin listening", "addr", *addr)
		_ = http.ListenAndServe(*addr, mux)
	}()
	slog.Info("playwright-res starting", "nats", *natsURL, "sidecar", *sidecar, "files", *filesURL)
	if err := srv.Run(ctx); err != nil {
		slog.Error("arp run", "err", err)
		os.Exit(1)
	}
}
