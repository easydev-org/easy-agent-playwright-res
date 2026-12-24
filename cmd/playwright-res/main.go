// playwright-res: browser automation resource service (ARP over NATS) with an
// in-process WebDriver BiDi browser backend (no Node, no Playwright, no driver
// SDK). By default it launches Firefox directly (native BiDi, no driver
// executable); Chrome is supported via chromedriver.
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
		addr       = flag.String("addr", ":8094", "admin HTTP address")
		natsURL    = flag.String("nats", "nats://127.0.0.1:4222", "NATS URL")
		filesURL   = flag.String("files-url", "http://127.0.0.1:8080", "public file service base URL")
		idle       = flag.Duration("idle-timeout", 10*time.Minute, "close idle browser contexts after this")
		browser    = flag.String("browser", "firefox", "browser backend: firefox (native BiDi, no driver) or chrome (via chromedriver)")
		bin        = flag.String("browser-binary", "", "browser executable path (default: PATH / FIREFOX_BIN, or CHROME_BIN for chrome)")
		headless   = flag.Bool("headless", true, "run the browser headless")
		bport      = flag.Int("browser-port", 9300, "Firefox remote-debugging port (BiDi endpoint)")
		driver     = flag.String("driver-url", "http://127.0.0.1:9515", "chromedriver URL (chrome backend only)")
		profileDir = flag.String("profile-dir", "", "optional browser profile/user-data dir")
	)
	flag.Parse()
	if *bin == "" {
		switch *browser {
		case "chrome", "chromium":
			*bin = os.Getenv("CHROME_BIN")
		default:
			*bin = os.Getenv("FIREFOX_BIN")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	be := playwright.NewBrowser(playwright.BrowserOptions{
		Browser: *browser, Binary: *bin, Headless: *headless, Port: *bport,
		DriverURL: *driver, ProfileDir: *profileDir, IdleTimeout: *idle,
	})
	be.StartReaper(ctx)
	// best-effort warmup (browser may take a few seconds to come up)
	for i := 0; i < 20; i++ {
		if err := be.Health(ctx); err == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	svc := playwright.New(playwright.Options{Backend: be, Files: arp.NewFileClient(*filesURL), IdleTimeout: *idle})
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
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "service": playwright.ServiceID, "browser": *browser})
		})
		slog.Info("playwright-res admin listening", "addr", *addr)
		_ = http.ListenAndServe(*addr, mux)
	}()
	slog.Info("playwright-res starting", "nats", *natsURL, "browser", *browser, "binary", *bin, "files", *filesURL)
	if err := srv.Run(ctx); err != nil {
		slog.Error("arp run", "err", err)
		os.Exit(1)
	}
}
