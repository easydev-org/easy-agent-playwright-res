// Package playwright is the browser-automation resource service: a Go API over a
// Node Playwright sidecar (playwright-core + headless Chromium). One browser
// context per resource binding (resource_id); the provider never sees agents.
package playwright

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Backend is the sidecar seam. Sidecar is the real implementation; Fake is used
// in unit tests (no browser needed).
type Backend interface {
	Tool(ctx context.Context, tool string, args map[string]any) (SidecarResult, error)
}

type SidecarResult struct {
	OK      bool           `json:"ok"`
	Content string         `json:"content,omitempty"`
	Data    map[string]any `json:"data,omitempty"`
	Error   string         `json:"error,omitempty"`
	File    *SidecarFile   `json:"file,omitempty"`
}

type SidecarFile struct {
	Name   string `json:"name"`
	Base64 string `json:"base64"`
	Mime   string `json:"mime"`
}

// Sidecar talks to the Node sidecar at base (e.g. http://127.0.0.1:9222).
type Sidecar struct {
	base string
	http *http.Client
}

func NewSidecar(base string) *Sidecar {
	return &Sidecar{base: strings.TrimRight(base, "/"), http: &http.Client{Timeout: 120 * time.Second}}
}

func (s *Sidecar) Health(ctx context.Context) error {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, s.base+"/healthz", nil)
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("sidecar health: %s", resp.Status)
	}
	return nil
}

func (s *Sidecar) Tool(ctx context.Context, tool string, args map[string]any) (SidecarResult, error) {
	body, _ := json.Marshal(map[string]any{"tool": tool, "args": args})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.base+"/tool", bytes.NewReader(body))
	if err != nil {
		return SidecarResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		return SidecarResult{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return SidecarResult{}, fmt.Errorf("sidecar %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	var out SidecarResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return SidecarResult{}, fmt.Errorf("sidecar decode: %w", err)
	}
	if !out.OK && out.Error != "" {
		return out, fmt.Errorf("%s", out.Error)
	}
	return out, nil
}

// Fake is an in-memory backend for tests (no browser).
type Fake struct {
	mu      sync.Mutex
	called  []string
	contexts int
	pageURL string
}

func NewFake() *Fake { return &Fake{pageURL: "about:blank"} }

func (f *Fake) Called() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.called...)
}

func (f *Fake) Tool(_ context.Context, tool string, args map[string]any) (SidecarResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.called = append(f.called, tool)
	switch tool {
	case "create-context":
		f.contexts++
		id := fmt.Sprintf("ctx_%d", f.contexts)
		return SidecarResult{OK: true, Content: "browser context created: " + id, Data: map[string]any{"context_id": id}}, nil
	case "close-context":
		return SidecarResult{OK: true, Content: "context closed"}, nil
	case "navigate":
		f.pageURL, _ = args["url"].(string)
		return SidecarResult{OK: true, Content: "navigated to " + f.pageURL, Data: map[string]any{"url": f.pageURL, "status": 200, "title": "Fake Page"}}, nil
	case "snapshot":
		elems := []map[string]any{{"ref": "e1", "role": "link", "name": "Example link", "tag": "a", "href": "https://example.com/"}}
		return SidecarResult{OK: true, Content: "Page: Fake Page (" + f.pageURL + ")\ne1 link \"Example link\"", Data: map[string]any{"url": f.pageURL, "title": "Fake Page", "elements": elems}}, nil
	case "take-screenshot":
		// 1x1 transparent PNG
		png, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII=")
		return SidecarResult{OK: true, Content: fmt.Sprintf("screenshot captured (png, %d bytes)", len(png)),
			Data: map[string]any{"bytes": len(png), "type": "png"},
			File: &SidecarFile{Name: "screenshot.png", Base64: base64.StdEncoding.EncodeToString(png), Mime: "image/png"}}, nil
	case "pdf-save":
		pdf := []byte("%PDF-1.4 fake pdf")
		return SidecarResult{OK: true, Content: fmt.Sprintf("pdf captured (%d bytes)", len(pdf)),
			Data: map[string]any{"bytes": len(pdf)},
			File: &SidecarFile{Name: "page.pdf", Base64: base64.StdEncoding.EncodeToString(pdf), Mime: "application/pdf"}}, nil
	case "console-messages":
		return SidecarResult{OK: true, Content: "[log] hello from page", Data: map[string]any{"messages": []map[string]any{{"type": "log", "text": "hello from page"}}}}, nil
	case "network-requests":
		return SidecarResult{OK: true, Content: "0 GET 200 " + f.pageURL, Data: map[string]any{"requests": []map[string]any{{"url": f.pageURL, "method": "GET", "status": 200}}}}, nil
	case "tabs":
		return SidecarResult{OK: true, Content: "0: " + f.pageURL, Data: map[string]any{"tabs": []map[string]any{{"index": 0, "url": f.pageURL}}}}, nil
	case "storage-state":
		return SidecarResult{OK: true, Content: "{}", Data: map[string]any{"cookies": []any{}, "origins": []any{}}}, nil
	case "evaluate", "run-code":
		return SidecarResult{OK: true, Content: "accepted: job job_1", Data: map[string]any{"accepted": true, "job_id": "job_1", "status": "running", "tool": tool}}, nil
	case "job-result":
		return SidecarResult{OK: true, Content: "job job_1 result: 42", Data: map[string]any{"job_id": "job_1", "status": "done", "result": 42}}, nil
	default:
		return SidecarResult{OK: true, Content: tool + " ok", Data: map[string]any{"ok": true, "url": f.pageURL}}, nil
	}
}

// EventSource is implemented by the real sidecar: it exposes the BiDi event
// stream (console-entry, network-request, network-response, user-prompt-opened,
// navigation-started, loaded, context-closed) for ARP event forwarding.
type SidecarEvent struct {
	Seq         int64          `json:"seq"`
	Type        string         `json:"type"`
	ContextID   string         `json:"user_context"`
	Payload     map[string]any `json:"payload"`
	At          int64          `json:"at"`
}

type EventSource interface {
	Events(ctx context.Context, after int64) ([]SidecarEvent, int64, error)
}

func (s *Sidecar) Events(ctx context.Context, after int64) ([]SidecarEvent, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.base+"/events?after="+itoa64(after), nil)
	if err != nil {
		return nil, after, err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, after, err
	}
	defer resp.Body.Close()
	var out struct {
		Events []SidecarEvent `json:"events"`
		Last   int64          `json:"last"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, after, err
	}
	return out.Events, out.Last, nil
}

func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [24]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
