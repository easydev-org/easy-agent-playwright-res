package playwright

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Options configures the in-process BiDi browser backend (no Node, no
// Playwright, no driver SDK).
//
// Browser: "firefox" (default) launches Firefox with --remote-debugging-port and
// talks WebDriver BiDi directly to ws://127.0.0.1:<port>/session (no driver
// executable). "chrome" starts a session through chromedriver (Chrome's BiDi
// server) and talks to its webSocketUrl.
type BrowserOptions struct {
	Browser     string // firefox | chrome
	Binary      string // browser binary path (empty = PATH lookup)
	Headless    bool
	Port        int    // firefox remote-debugging-port (0 = auto)
	DriverURL   string // chromedriver URL for Chrome (default http://127.0.0.1:9515)
	ProfileDir  string // optional user-data/profile dir
	MaxContexts int    // default 8
	IdleTimeout time.Duration
}

type browserSession struct {
	ID          string
	UserContext string
	Tabs        []string
	Active      string
	LastUsed    time.Time
	Console     []consoleEntry
	Requests    []netRequest
}

type consoleEntry struct {
	Type string `json:"type"`
	Text string `json:"text"`
	At   int64  `json:"at"`
}

type netRequest struct {
	ID           string         `json:"id"`
	URL          string         `json:"url"`
	Method       string         `json:"method"`
	Status       any            `json:"status"`
	ResourceType string         `json:"resourceType,omitempty"`
	At           int64          `json:"at"`
	Headers      map[string]any `json:"headers,omitempty"`
}

type scriptJob struct {
	ID        string
	Tool      string
	ContextID string
	Status    string // running|done|error
	Result    any
	Error     string
}

// Browser is the in-process WebDriver BiDi backend.
type Browser struct {
	opt BrowserOptions

	mu        sync.Mutex
	client    *bidiClient
	sessionID string // chromedriver session id (Chrome)
	cmd       *exec.Cmd
	wsURL     string

	sessions map[string]*browserSession
	ctxSeq   int
	jobs     map[string]*scriptJob
	jobSeq   int
	policy   map[string]promptPolicy

	evMu     sync.Mutex
	eventLog []SidecarEvent
	eventSeq int64
}

type promptPolicy struct {
	Accept bool
	Text   string
}

// NewBrowser builds the in-process BiDi backend (lazy: browser starts on first
// use).
func NewBrowser(opt BrowserOptions) *Browser {
	if opt.Browser == "" {
		opt.Browser = "firefox"
	}
	if opt.MaxContexts <= 0 {
		opt.MaxContexts = 8
	}
	if opt.IdleTimeout == 0 {
		opt.IdleTimeout = 10 * time.Minute
	}
	return &Browser{opt: opt, sessions: map[string]*browserSession{}, jobs: map[string]*scriptJob{}, policy: map[string]promptPolicy{}}
}

func (b *Browser) Health(ctx context.Context) error {
	if _, err := b.ensure(ctx); err != nil {
		return err
	}
	return nil
}

// ensure connects to (or launches) the browser and sets up the BiDi session.
func (b *Browser) ensure(ctx context.Context) (*bidiClient, error) {
	b.mu.Lock()
	if b.client != nil {
		c := b.client
		b.mu.Unlock()
		return c, nil
	}
	b.mu.Unlock()

	var client *bidiClient
	var sessionID, wsURL string
	var cmd *exec.Cmd
	var err error
	switch strings.ToLower(b.opt.Browser) {
	case "chrome", "chromium":
		client, sessionID, err = b.connectChrome(ctx)
	default:
		client, cmd, wsURL, err = b.launchFirefox(ctx)
	}
	if err != nil {
		return nil, err
	}
	client.on(b.handleBidiEvent)
	b.mu.Lock()
	b.client = client
	b.sessionID = sessionID
	b.cmd = cmd
	b.wsURL = wsURL
	b.mu.Unlock()

	// Subscribe to the BiDi events we forward (best effort: not every browser
	// supports every event).
	_, _ = client.send(ctx, "session.subscribe", map[string]any{"events": []string{
		"log.entryAdded", "network.beforeRequestSent", "network.responseCompleted",
		"browsingContext.userPromptOpened", "browsingContext.load", "browsingContext.navigationStarted",
	}})
	return client, nil
}

func (b *Browser) launchFirefox(ctx context.Context) (*bidiClient, *exec.Cmd, string, error) {
	bin := b.opt.Binary
	if bin == "" {
		bin = os.Getenv("FIREFOX_BIN")
	}
	if bin == "" {
		for _, cand := range []string{"firefox", "firefox-esr"} {
			if p, err := exec.LookPath(cand); err == nil {
				bin = p
				break
			}
		}
	}
	if bin == "" {
		return nil, nil, "", fmt.Errorf("firefox binary not found (set -browser-binary or FIREFOX_BIN)")
	}
	port := b.opt.Port
	if port == 0 {
		port = 9300
	}
	profile := b.opt.ProfileDir
	if profile == "" {
		dir, err := os.MkdirTemp("", "ea-firefox-")
		if err != nil {
			return nil, nil, "", err
		}
		profile = dir
	}
	args := []string{"--remote-debugging-port", fmt.Sprint(port), "--remote-allow-origins", "*", "--profile", profile}
	if b.opt.Headless {
		args = append([]string{"--headless"}, args...)
	}
	args = append(args, "about:blank")
	cmd := exec.Command(bin, args...)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, nil, "", err
	}
	cmd.Stdout = io.Discard
	if err := cmd.Start(); err != nil {
		return nil, nil, "", fmt.Errorf("start firefox: %w", err)
	}
	// Firefox prints "WebDriver BiDi listening on ws://127.0.0.1:PORT" on stderr.
	wsCh := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			line := sc.Text()
			if i := strings.Index(line, "WebDriver BiDi listening on "); i >= 0 {
				u := strings.TrimSpace(line[i+len("WebDriver BiDi listening on "):])
				select {
				case wsCh <- u:
				default:
				}
			}
		}
	}()
	var wsURL string
	select {
	case u := <-wsCh:
		wsURL = u
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		return nil, nil, "", fmt.Errorf("firefox did not report a BiDi endpoint within 20s")
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		return nil, nil, "", ctx.Err()
	}
	if !strings.HasSuffix(wsURL, "/session") {
		wsURL = strings.TrimRight(wsURL, "/") + "/session"
	}
	var client *bidiClient
	var derr error
	for i := 0; i < 30; i++ {
		client, derr = dialBidi(wsURL)
		if derr == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if derr != nil {
		_ = cmd.Process.Kill()
		return nil, nil, "", derr
	}
	// Firefox's remote agent requires session.new on the BiDi endpoint.
	if _, err := client.send(ctx, "session.new", map[string]any{"capabilities": map[string]any{}}); err != nil {
		client.close()
		_ = cmd.Process.Kill()
		return nil, nil, "", fmt.Errorf("session.new: %w", err)
	}
	return client, cmd, wsURL, nil
}

func (b *Browser) connectChrome(ctx context.Context) (*bidiClient, string, error) {
	driver := b.opt.DriverURL
	if driver == "" {
		driver = "http://127.0.0.1:9515"
	}
	args := []string{"--headless=new", "--no-sandbox", "--disable-dev-shm-usage", "--disable-gpu"}
	if b.opt.Binary != "" {
		args = append(args, "--binary="+b.opt.Binary)
	}
	body, _ := json.Marshal(map[string]any{"capabilities": map[string]any{"alwaysMatch": map[string]any{
		"browserName": "chrome", "webSocketUrl": true,
		"goog:chromeOptions": map[string]any{"args": args},
	}}})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(driver, "/")+"/session", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	var out struct {
		Value struct {
			SessionID    string `json:"sessionId"`
			Capabilities struct {
				WebSocketURL string `json:"webSocketUrl"`
			} `json:"capabilities"`
		} `json:"value"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, "", err
	}
	if out.Value.Capabilities.WebSocketURL == "" {
		return nil, "", fmt.Errorf("chromedriver did not return a webSocketUrl")
	}
	client, err := dialBidi(out.Value.Capabilities.WebSocketURL)
	if err != nil {
		return nil, "", err
	}
	return client, out.Value.SessionID, nil
}

func (b *Browser) close(ctx context.Context) {
	b.mu.Lock()
	c := b.client
	b.client = nil
	sid := b.sessionID
	b.sessionID = ""
	cmd := b.cmd
	b.cmd = nil
	driver := b.opt.DriverURL
	b.mu.Unlock()
	if c != nil {
		_, _ = c.send(ctx, "session.end", map[string]any{})
		c.close()
	}
	if sid != "" {
		if driver == "" {
			driver = "http://127.0.0.1:9515"
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodDelete, strings.TrimRight(driver, "/")+"/session/"+sid, nil)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}
}

// Close shuts down the browser (used on service shutdown).
func (b *Browser) Close() { b.close(context.Background()) }

// ---- events ----

func (b *Browser) pushEvent(s *browserSession, typ string, payload map[string]any) {
	if s == nil {
		return
	}
	b.evMu.Lock()
	b.eventSeq++
	ev := SidecarEvent{Seq: b.eventSeq, Type: typ, ContextID: s.ID, Payload: payload, At: time.Now().UnixMilli()}
	b.eventLog = append(b.eventLog, ev)
	if len(b.eventLog) > 2000 {
		b.eventLog = b.eventLog[len(b.eventLog)-2000:]
	}
	b.evMu.Unlock()
}

func (b *Browser) Events(ctx context.Context, after int64) ([]SidecarEvent, int64, error) {
	b.evMu.Lock()
	defer b.evMu.Unlock()
	var out []SidecarEvent
	for _, e := range b.eventLog {
		if e.Seq > after {
			out = append(out, e)
		}
	}
	last := after
	if len(out) > 0 {
		last = out[len(out)-1].Seq
	}
	return out, last, nil
}

func (b *Browser) sessionByTab(tab string) *browserSession {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, s := range b.sessions {
		for _, t := range s.Tabs {
			if t == tab {
				return s
			}
		}
	}
	return nil
}

func (b *Browser) sessionByUserContext(uc string) *browserSession {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, s := range b.sessions {
		if s.UserContext == uc {
			return s
		}
	}
	return nil
}

func (b *Browser) handleBidiEvent(method string, params json.RawMessage) {
	var p map[string]any
	_ = json.Unmarshal(params, &p)
	if p == nil {
		p = map[string]any{}
	}
	switch method {
	case "log.entryAdded":
		var s *browserSession
		src, _ := p["source"].(map[string]any)
		ctxID, _ := src["context"].(string)
		if ctxID != "" {
			s = b.sessionByTab(ctxID)
		}
		if s == nil {
			b.mu.Lock()
			var latest *browserSession
			for _, cand := range b.sessions {
				if latest == nil || cand.LastUsed.After(latest.LastUsed) {
					latest = cand
				}
			}
			s = latest
			b.mu.Unlock()
		}
		if s == nil {
			return
		}
		level, _ := p["level"].(string)
		if level == "" {
			level = "log"
		}
		text, _ := p["text"].(string)
		if len(text) > 2000 {
			text = text[:2000]
		}
		b.mu.Lock()
		s.Console = append(s.Console, consoleEntry{Type: level, Text: text, At: time.Now().UnixMilli()})
		b.mu.Unlock()
		b.pushEvent(s, "console-entry", map[string]any{"level": level, "text": text})
	case "network.beforeRequestSent":
		ctxID, _ := p["context"].(string)
		s := b.sessionByTab(ctxID)
		if s == nil {
			return
		}
		req, _ := p["request"].(map[string]any)
		init, _ := p["initiator"].(map[string]any)
		url, _ := req["url"].(string)
		method, _ := req["method"].(string)
		reqID, _ := req["request"].(string)
		rt, _ := init["type"].(string)
		headers, _ := req["headers"].(map[string]any)
		rec := netRequest{ID: reqID, URL: url, Method: method, ResourceType: rt, At: time.Now().UnixMilli(), Headers: headers}
		b.mu.Lock()
		s.Requests = append(s.Requests, rec)
		b.mu.Unlock()
		b.pushEvent(s, "network-request", map[string]any{"url": url, "method": method, "resource_type": rt, "request_id": reqID})
	case "network.responseCompleted":
		req, _ := p["request"].(map[string]any)
		resp, _ := p["response"].(map[string]any)
		reqID, _ := req["request"].(string)
		url, _ := req["url"].(string)
		status := resp["status"]
		headers, _ := resp["headers"].(map[string]any)
		b.mu.Lock()
		var found *browserSession
		for _, cand := range b.sessions {
			for i := range cand.Requests {
				r := &cand.Requests[i]
				if (reqID != "" && r.ID == reqID) || (reqID == "" && r.URL == url) {
					r.Status = status
					if headers != nil {
						r.Headers = headers
					}
					found = cand
					break
				}
			}
			if found != nil {
				break
			}
		}
		b.mu.Unlock()
		if found != nil {
			b.pushEvent(found, "network-response", map[string]any{"url": url, "status": status, "request_id": reqID})
		}
	case "browsingContext.navigationStarted":
		ctxID, _ := p["context"].(string)
		if s := b.sessionByTab(ctxID); s != nil {
			u, _ := p["url"].(string)
			b.pushEvent(s, "navigation-started", map[string]any{"url": u, "browsing_context": ctxID})
		}
	case "browsingContext.load":
		ctxID, _ := p["context"].(string)
		if s := b.sessionByTab(ctxID); s != nil {
			u, _ := p["url"].(string)
			b.pushEvent(s, "loaded", map[string]any{"url": u, "browsing_context": ctxID})
		}
	case "browsingContext.userPromptOpened":
		ctxID, _ := p["context"].(string)
		s := b.sessionByTab(ctxID)
		if s == nil {
			return
		}
		typ, _ := p["type"].(string)
		msg, _ := p["message"].(string)
		dv, _ := p["defaultValue"].(string)
		b.pushEvent(s, "user-prompt-opened", map[string]any{"type": typ, "message": msg, "default_value": dv, "browsing_context": ctxID})
		b.mu.Lock()
		pol, ok := b.policy[s.UserContext]
		if ok {
			delete(b.policy, s.UserContext)
		}
		c, _ := b.ensureNoLock()
		b.mu.Unlock()
		if c != nil {
			par := map[string]any{"context": ctxID, "accept": pol.Accept}
			if ok && pol.Text != "" {
				par["userText"] = pol.Text
			}
			go func() { _, _ = c.send(context.Background(), "browsingContext.handleUserPrompt", par) }()
		}
	}
}

func (b *Browser) ensureNoLock() (*bidiClient, error) {
	if b.client == nil {
		return nil, fmt.Errorf("browser not started")
	}
	return b.client, nil
}

// ---- session / context helpers ----

func (b *Browser) newContextID() string {
	b.mu.Lock()
	b.ctxSeq++
	b.mu.Unlock()
	return fmt.Sprintf("ctx_%d_%x", b.ctxSeq, time.Now().UnixNano())
}

func (b *Browser) getSession(id string) (*browserSession, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.sessions[id]
	if s == nil {
		return nil, fmt.Errorf("unknown context_id %s (call create-context first)", id)
	}
	s.LastUsed = time.Now()
	return s, nil
}

func tabOf(s *browserSession) (string, error) {
	if s.Active != "" {
		return s.Active, nil
	}
	if len(s.Tabs) > 0 {
		return s.Tabs[len(s.Tabs)-1], nil
	}
	return "", fmt.Errorf("no page in context")
}

func (b *Browser) closeSession(ctx context.Context, id string) bool {
	b.mu.Lock()
	s := b.sessions[id]
	delete(b.sessions, id)
	b.mu.Unlock()
	if s == nil {
		return false
	}
	b.pushEvent(s, "context-closed", map[string]any{"context_id": id})
	if c, err := b.ensureNoLock(); err == nil {
		_, _ = c.send(ctx, "browser.removeUserContext", map[string]any{"userContext": s.UserContext})
	}
	return true
}

func (b *Browser) reapLoop(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			now := time.Now()
			b.mu.Lock()
			var expired []string
			for id, s := range b.sessions {
				if b.opt.IdleTimeout > 0 && now.Sub(s.LastUsed) > b.opt.IdleTimeout {
					expired = append(expired, id)
				}
			}
			for len(b.sessions)-len(expired) > b.opt.MaxContexts {
				var oldest *browserSession
				var oid string
				for id, s := range b.sessions {
					if oldest == nil || s.LastUsed.Before(oldest.LastUsed) {
						oldest, oid = s, id
					}
					_ = oldest
				}
				if oid == "" {
					break
				}
				expired = append(expired, oid)
				delete(b.sessions, oid)
			}
			b.mu.Unlock()
			for _, id := range expired {
				b.closeSession(ctx, id)
			}
		}
	}
}

// StartReaper starts the idle/limit context reaper.
func (b *Browser) StartReaper(ctx context.Context) { go b.reapLoop(ctx) }

// ---- BiDi command helpers ----

func (b *Browser) evalJSON(ctx context.Context, c *bidiClient, tab, fnDecl string, args []any) (any, error) {
	expr := fmt.Sprintf("(%s)(...%s)", fnDecl, mustJSON(args))
	return b.evalExpr(ctx, c, tab, expr)
}

func (b *Browser) evalExpr(ctx context.Context, c *bidiClient, tab, expr string) (any, error) {
	raw, err := c.send(ctx, "script.evaluate", map[string]any{
		"expression": expr, "target": map[string]any{"context": tab}, "awaitPromise": true, "resultOwnership": "none",
	})
	if err != nil {
		return nil, err
	}
	var r struct {
		Type             string          `json:"type"`
		Result           json.RawMessage `json:"result"`
		ExceptionDetails struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	if r.Type == "exception" {
		msg := r.ExceptionDetails.Text
		if msg == "" {
			msg = "evaluate exception"
		}
		return nil, fmt.Errorf("%s", msg)
	}
	return plainRV(r.Result), nil
}

// evalIn runs `(fnDecl)(...args)` in the page and returns the plain value.
func (b *Browser) evalIn(ctx context.Context, c *bidiClient, tab, fnDecl string, args []any) (any, error) {
	return b.evalJSON(ctx, c, tab, fnDecl, args)
}

func mustJSON(v any) string {
	out, _ := json.Marshal(v)
	return string(out)
}

func (b *Browser) callFunction(ctx context.Context, c *bidiClient, tab, fnDecl string, args ...any) (any, error) {
	raw, err := c.send(ctx, "script.callFunction", map[string]any{
		"functionDeclaration": fnDecl,
		"target":              map[string]any{"context": tab},
		"arguments":           rvs(args),
		"awaitPromise":        true,
		"resultOwnership":     "none",
	})
	if err != nil {
		return nil, err
	}
	var r struct {
		Type             string          `json:"type"`
		Result           json.RawMessage `json:"result"`
		ExceptionDetails struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	if r.Type == "exception" {
		return nil, fmt.Errorf("%s", r.ExceptionDetails.Text)
	}
	return plainRV(r.Result), nil
}

func (b *Browser) resolveElement(ctx context.Context, c *bidiClient, tab, target string) (string, error) {
	t := target
	var expr string
	switch {
	case regexp.MustCompile(`^e\d+$`).MatchString(t):
		expr = fmt.Sprintf(`document.querySelector(%q)`, `[data-ai-ref="`+t+`"]`)
	case strings.HasPrefix(t, "//") || strings.HasPrefix(t, "xpath="):
		xp := strings.TrimPrefix(t, "xpath=")
		expr = fmt.Sprintf(`document.evaluate(%q, document, null, XPathResult.FIRST_ORDERED_NODE_TYPE, null).singleNodeValue`, xp)
	case strings.HasPrefix(t, "text=") || strings.HasPrefix(t, "role="):
		expr = fmt.Sprintf(`(() => { const q=%q; const m=q.match(/^(text|role)=(.+?)(?:\[(\w+)\])?$/); if(!m) return null; const all=[...document.querySelectorAll('*')]; return all.find(el => m[1]==='text' ? (el.innerText||'').trim()===m[2] : el.getAttribute('role')===m[2]) || null })()`, t)
	default:
		expr = fmt.Sprintf(`(() => { try { return document.querySelector(%q) } catch { return null } })()`, t)
	}
	raw, err := c.send(ctx, "script.evaluate", map[string]any{
		"expression": expr, "target": map[string]any{"context": tab}, "awaitPromise": true, "resultOwnership": "none",
		"serializationOptions": map[string]any{"maxDomDepth": 0, "maxObjectDepth": 0},
	})
	if err != nil {
		return "", err
	}
	var r struct {
		Type   string `json:"type"`
		Result struct {
			SharedID string `json:"sharedId"`
		} `json:"result"`
		ExceptionDetails struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	_ = json.Unmarshal(raw, &r)
	if r.Type == "exception" {
		return "", fmt.Errorf("bad selector: %s", r.ExceptionDetails.Text)
	}
	if r.Result.SharedID == "" {
		return "", fmt.Errorf("element not found: %s", t)
	}
	return r.Result.SharedID, nil
}

func (b *Browser) ensureStarted(ctx context.Context) (*bidiClient, error) {
	return b.ensure(ctx)
}

// ---- text helpers ----

func i18nLoc(lang string) string {
	if strings.HasPrefix(strings.ToLower(lang), "zh") {
		return "zh"
	}
	return "en"
}

type l10nRule struct {
	re *regexp.Regexp
	zh string
}

var l10nRules = []l10nRule{
	{regexp.MustCompile(`^accepted: job (\S+) \(result will arrive as a script-result event; poll with job-result\)$`), "已接受：任务 $1（结果会以 script-result 事件返回；也可用 job-result 轮询）"},
	{regexp.MustCompile(`^browser context created: (\S+)$`), "浏览器上下文已创建：$1"},
	{regexp.MustCompile(`^all browser contexts closed$`), "已关闭全部浏览器上下文"},
	{regexp.MustCompile(`^unknown context_id: (.*)$`), "未知的 context_id：$1"},
	{regexp.MustCompile(`^browser context closed: (\S+)$`), "浏览器上下文已关闭：$1"},
	{regexp.MustCompile(`^navigated to (.*)$`), "已导航到 $1"},
	{regexp.MustCompile(`^back to (.*)$`), "已后退到 $1"},
	{regexp.MustCompile(`^no matches$`), "没有匹配项"},
	{regexp.MustCompile(`^wait condition satisfied$`), "等待条件已满足"},
	{regexp.MustCompile(`^viewport set to (\d+x\d+)$`), "视口已设置为 $1"},
	{regexp.MustCompile(`^opened tab (\d+) (.*)$`), "已打开标签页 $1：$2"},
	{regexp.MustCompile(`^selected tab (\d+): (.*)$`), "已切换到标签页 $1：$2"},
	{regexp.MustCompile(`^closed tab (\d+)$`), "已关闭标签页 $1"},
	{regexp.MustCompile(`^clicked (.*)$`), "已点击 $1"},
	{regexp.MustCompile(`^typed into (.*)$`), "已输入到 $1"},
	{regexp.MustCompile(`^hovered (.*)$`), "已悬停 $1"},
	{regexp.MustCompile(`^selected (.*)$`), "已选择 $1"},
	{regexp.MustCompile(`^pressed (.*)$`), "已按键 $1"},
	{regexp.MustCompile(`^dragged (.*) -> (.*)$`), "已拖拽 $1 -> $2"},
	{regexp.MustCompile(`^filled (\d+) field\(s\)$`), "已填写 $1 个字段"},
	{regexp.MustCompile(`^next dialog will be (accepted|dismissed)$`), "下一个对话框将被处理：$1"},
	{regexp.MustCompile(`^job (\S+) still running$`), "任务 $1 仍在运行"},
	{regexp.MustCompile(`^job (\S+) failed: (.*)$`), "任务 $1 失败：$2"},
	{regexp.MustCompile(`^job (\S+) result: (.*)$`), "任务 $1 结果：$2"},
	{regexp.MustCompile(`^no console messages$`), "没有控制台消息"},
	{regexp.MustCompile(`^no requests$`), "没有网络请求"},
	{regexp.MustCompile(`^screenshot captured \((.*)\)$`), "已截图（$1）"},
	{regexp.MustCompile(`^pdf captured \((.*)\)$`), "已生成 PDF（$1）"},
	{regexp.MustCompile(`^uploaded (\d+) file\(s\)$`), "已上传 $1 个文件"},
	{regexp.MustCompile(`^dropped$`), "已放置文件"},
	{regexp.MustCompile(`^storage state applied$`), "存储状态已应用"},
	{regexp.MustCompile(`^\(body not collected by BiDi events; status (\d+)\)$`), "（BiDi 事件不收集响应体；状态 $1）"},
	{regexp.MustCompile(`^Page: (.*)$`), "页面：$1"},
}

func localizeContent(lang, text string) string {
	if i18nLoc(lang) != "zh" {
		return text
	}
	for _, r := range l10nRules {
		if r.re.MatchString(text) {
			return r.re.ReplaceAllString(text, r.zh)
		}
	}
	return text
}

var _ = base64.StdEncoding
var _ = filepath.Join
