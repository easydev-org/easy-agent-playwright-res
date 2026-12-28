package playwright

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/easydev-org/easy-agent-core/arp"
)

const (
	ServiceID   = "playwright-res"
	BrowserType = "browser"
)

// Service is the browser resource service.
type Service struct {
	be   Backend
	fc   *arp.FileClient
	svc  *arp.Service
	mu   sync.Mutex
	idle time.Duration
	ctxs map[string]map[string]time.Time // resource_id -> set of contexts (one browser resource may own MANY contexts)

	subMu   sync.Mutex
	subs    map[string]map[string]bool // resource_id -> subscribed event types
	notify  Notifier
	evMu    sync.Mutex
	evAfter int64 // browser event cursor

}

// Notifier publishes an ARP event (set by main to srv.NotifyEvent).
type Notifier func(ctx context.Context, resourceType, resourceID, eventType string, payload any) error

func (s *Service) SetNotifier(n Notifier) { s.notify = n }

type Options struct {
	Backend     Backend
	Files       *arp.FileClient
	IdleTimeout time.Duration // close idle contexts (default 10m; <0 disables)
}

func New(opt Options) *Service {
	if opt.Backend == nil {
		opt.Backend = NewFake()
	}
	if opt.IdleTimeout == 0 {
		opt.IdleTimeout = 10 * time.Minute
	}
	s := &Service{be: opt.Backend, fc: opt.Files, idle: opt.IdleTimeout, ctxs: map[string]map[string]time.Time{}, subs: map[string]map[string]bool{}}
	svc := arp.New(ServiceID, "0.0.1")
	svc.Description = "Browser automation over WebDriver BiDi; one role (user); watchable events."
	svc.Descriptions = arp.L("Browser automation over WebDriver BiDi; one role (user); watchable events.", "基于 WebDriver BiDi 的浏览器自动化；单一角色（user）；支持事件订阅。")
	svc.Resource(arp.ResourceType{Type: BrowserType, Stateful: true,
		Description:  "A browser resource owning one or more isolated browser contexts. Resource id: browser/<name>[#<scope>]. Single role: user.",
		Descriptions: arp.L("A browser resource owning one or more isolated browser contexts. Resource id: browser/<name>[#<scope>]. Single role: user.", "拥有一个或多个隔离浏览器上下文的浏览器资源。资源 ID：browser/<name>[#<scope>]。单一角色：user。")})
	svc.Roles(BrowserType, map[string]arp.Role{
		"user": {Level: 10, Description: "browser user: can drive every method and watch every browser event",
			Descriptions: arp.L("browser user: can drive every method and watch every browser event", "浏览器用户：可调用所有方法并订阅所有浏览器事件")},
	})
	svc.WithUI(BrowserType, arp.UI{Base: "/res-ui/" + ServiceID + "/0.0.1/", Version: "0.0.1", Detail: "browser/panel", Height: 260})
	svc.Messages(map[string]arp.L10n{
		"browser.no_context":        arp.L("no browser context yet: call create-context first", "还没有浏览器上下文：请先调用 create-context"),
		"browser.multiple_context":  arp.L("multiple contexts exist (%d): pass context_id", "存在多个上下文（%d 个）：请传入 context_id"),
		"browser.context_forbidden": arp.L("context_id %q does not belong to this browser resource", "context_id %q 不属于此浏览器资源"),
		"browser.unknown_context":   arp.L("unknown context_id %s", "未知的 context_id：%s"),
		"browser.context_required":  arp.L("context_id is required when the resource has 0 or multiple contexts (or pass all=true)", "当资源有 0 个或多个上下文时必须提供 context_id（或传入 all=true）"),
	})
	s.svc = svc
	s.register()
	return s
}

func (s *Service) ARP() *arp.Service { return s.svc }
func (s *Service) StartReaper(ctx context.Context) {
	if s.optIdle() <= 0 {
		return
	}
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.reap()
			}
		}
	}()
}

func (s *Service) optIdle() time.Duration { return s.idle }

func (s *Service) reap() {
	now := time.Now()
	s.mu.Lock()
	var stale []struct{ rid, cid string }
	for rid, set := range s.ctxs {
		for cid, at := range set {
			if now.Sub(at) > s.idle {
				stale = append(stale, struct{ rid, cid string }{rid, cid})
			}
		}
	}
	s.mu.Unlock()
	for _, st := range stale {
		s.mu.Lock()
		if set, ok := s.ctxs[st.rid]; ok {
			delete(set, st.cid)
			if len(set) == 0 {
				delete(s.ctxs, st.rid)
			}
		}
		s.mu.Unlock()
		_, _ = s.be.Tool(context.Background(), "close-context", map[string]any{"context_id": st.cid})
	}
}

// createContextID creates a NEW isolated browsing context (BiDi browser context) for this resource (a
// browser resource may own many contexts; context_id selects which one a call
// targets).
func (s *Service) createContextID(ctx context.Context, rid string, args map[string]any) (string, error) {
	if args == nil {
		args = map[string]any{}
	}
	res, err := s.be.Tool(ctx, "create-context", args)
	if err != nil {
		return "", err
	}
	newID, _ := res.Data["context_id"].(string)
	if newID == "" {
		return "", fmt.Errorf("browser did not return context_id")
	}
	s.mu.Lock()
	set := s.ctxs[rid]
	if set == nil {
		set = map[string]time.Time{}
		s.ctxs[rid] = set
	}
	set[newID] = time.Now()
	s.mu.Unlock()
	return newID, nil
}

// resolveContextID picks the context_id for a call:
//   - explicit args["context_id"] must belong to this resource (else forbidden);
//   - otherwise, if the resource has exactly one context, use it;
//   - otherwise error asking for context_id (or call create_context).
func (s *Service) resolveContextID(rid string, args map[string]any) (string, error) {
	want, _ := args["context_id"].(string)
	s.mu.Lock()
	set := s.ctxs[rid]
	var ids []string
	for cid := range set {
		ids = append(ids, cid)
	}
	if want != "" {
		if _, ok := set[want]; !ok {
			s.mu.Unlock()
			return "", fmt.Errorf("context_id %q does not belong to this browser resource", want)
		}
		set[want] = time.Now()
		s.mu.Unlock()
		return want, nil
	}
	if len(ids) == 1 {
		var only string
		for cid := range set {
			only = cid
		}
		set[only] = time.Now()
		s.mu.Unlock()
		return only, nil
	}
	s.mu.Unlock()
	if len(ids) == 0 {
		return "", fmt.Errorf("no browser context yet: call create_context first")
	}
	return "", fmt.Errorf("multiple contexts exist (%d): pass context_id (use tabs/list_all or create_context result)", len(ids))
}

func (s *Service) removeContextID(rid, cid string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	set := s.ctxs[rid]
	if set == nil {
		return
	}
	delete(set, cid)
	if len(set) == 0 {
		delete(s.ctxs, rid)
	}
}

func (s *Service) listContextIDs(rid string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for cid := range s.ctxs[rid] {
		out = append(out, cid)
	}
	return out
}

func (s *Service) clearContextIDs(rid string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for cid := range s.ctxs[rid] {
		out = append(out, cid)
	}
	delete(s.ctxs, rid)
	return out
}

func (s *Service) call(ctx context.Context, rid, tool, lang string, args map[string]any) (SidecarResult, *arp.Error) {
	if args == nil {
		args = map[string]any{}
	}
	cid, err := s.resolveContextID(rid, args)
	if err != nil {
		code := arp.ErrUnavailable
		c := &arp.Ctx{Language: lang}
		if strings.Contains(err.Error(), "does not belong") {
			code = arp.ErrForbidden
			return SidecarResult{}, arp.NewError(code, c.T("browser.context_forbidden", err.Error()), nil)
		} else if strings.Contains(err.Error(), "no browser context") {
			code = arp.ErrConflict
			return SidecarResult{}, arp.NewError(code, c.T("browser.no_context"), nil)
		} else if strings.Contains(err.Error(), "multiple contexts") {
			code = arp.ErrConflict
			return SidecarResult{}, arp.NewError(code, c.T("browser.multiple_context", len(s.listContextIDs(rid))), nil)
		}
		return SidecarResult{}, arp.NewError(code, err.Error(), nil)
	}
	args["context_id"] = cid
	args["lang"] = lang
	res, err := s.be.Tool(ctx, tool, args)
	if err != nil {
		return res, arp.NewError(arp.ErrUnavailable, err.Error(), map[string]any{"tool": tool})
	}
	return res, nil
}

func (s *Service) result(res SidecarResult) map[string]any {
	out := map[string]any{"content": res.Content}
	if res.Data != nil {
		out["data"] = res.Data
	}
	return out
}

// uploadFileBytes puts a screenshot/pdf on the public file service and returns
// its file code.
func (s *Service) uploadFileBytes(ctx context.Context, f *SidecarFile) (string, string, error) {
	if f == nil {
		return "", "", fmt.Errorf("no file")
	}
	if s.fc == nil {
		return "", "", nil
	}
	data, err := base64.StdEncoding.DecodeString(f.Base64)
	if err != nil {
		return "", "", err
	}
	meta, err := s.fc.Upload(ctx, f.Name, f.Mime, strings.NewReader(string(data)))
	if err != nil {
		return "", "", err
	}
	return meta.Code, meta.SHA256, nil
}

// downloadFileBytes fetches a file code's bytes (for upload/drop/file_upload).
func (s *Service) downloadFileBytes(ctx context.Context, code string) ([]byte, string, error) {
	if s.fc == nil {
		return nil, "", fmt.Errorf("file service not configured")
	}
	rc, meta, err := s.fc.Download(ctx, code)
	if err != nil {
		return nil, "", err
	}
	defer rc.Close()
	buf := make([]byte, 0, 4096)
	tmp := make([]byte, 32*1024)
	for {
		n, rerr := rc.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if rerr != nil {
			break
		}
		if len(buf) > 64<<20 {
			return nil, "", fmt.Errorf("file too large")
		}
	}
	return buf, meta.MediaType, nil
}

// ---- argument types (schema generated from tags) ----

type EmptyArgs struct{}
type CloseArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128"`
	All       bool   `json:"all" validate:"optional"`
}
type ContextIDArgs struct {
	ContextID string `json:"context_id" validate:"required,minlen=1,maxlen=128"`
}
type CreateContextArgs struct {
	Width  int `json:"width" validate:"optional,min=100,max=10000"`
	Height int `json:"height" validate:"optional,min=100,max=10000"`
}
type NavigateArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context),desc_zh=浏览器上下文 id（资源只有一个上下文时可省略）"`
	URL       string `json:"url" validate:"required,minlen=8,maxlen=4096,pattern=^https?://|^about:"`
	Timeout   int    `json:"timeout" validate:"optional,min=1000,max=120000"`
}
type BackArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128"`
}
type SnapshotArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context),desc_zh=浏览器上下文 id（资源只有一个上下文时可省略）"`
	Depth     int    `json:"depth" validate:"optional,min=1,max=32"`
	Boxes     bool   `json:"boxes" validate:"optional"`
}
type FindArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context),desc_zh=浏览器上下文 id（资源只有一个上下文时可省略）"`
	Text      string `json:"text" validate:"required,minlen=1,maxlen=500"`
	Regex     bool   `json:"regex" validate:"optional"`
}
type WaitForArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context),desc_zh=浏览器上下文 id（资源只有一个上下文时可省略）"`
	Time      int    `json:"time" validate:"optional,min=0,max=120"`
	Text      string `json:"text" validate:"optional,maxlen=500"`
	TextGone  string `json:"textGone" validate:"optional,maxlen=500"`
}
type ResizeArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context),desc_zh=浏览器上下文 id（资源只有一个上下文时可省略）"`
	Width     int    `json:"width" validate:"required,min=100,max=10000"`
	Height    int    `json:"height" validate:"required,min=100,max=10000"`
}
type TabsArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context),desc_zh=浏览器上下文 id（资源只有一个上下文时可省略）"`
	Action    string `json:"action" validate:"required,enum=list|new|select|close"`
	Index     int    `json:"index" validate:"optional,min=0,max=100"`
	URL       string `json:"url" validate:"optional,maxlen=4096"`
}
type ClickArgs struct {
	ContextID   string   `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context),desc_zh=浏览器上下文 id（资源只有一个上下文时可省略）"`
	Target      string   `json:"target" validate:"required,minlen=1,maxlen=1000"`
	DoubleClick bool     `json:"doubleClick" validate:"optional"`
	Button      string   `json:"button" validate:"optional,enum=left|right|middle"`
	Modifiers   []string `json:"modifiers" validate:"optional"`
}
type TypeArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context),desc_zh=浏览器上下文 id（资源只有一个上下文时可省略）"`
	Target    string `json:"target" validate:"required,minlen=1,maxlen=1000"`
	Text      string `json:"text" validate:"optional,maxlen=10000"`
	Submit    bool   `json:"submit" validate:"optional"`
	Slowly    bool   `json:"slowly" validate:"optional"`
}
type HoverArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context),desc_zh=浏览器上下文 id（资源只有一个上下文时可省略）"`
	Target    string `json:"target" validate:"required,minlen=1,maxlen=1000"`
}
type SelectArgs struct {
	ContextID string   `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context),desc_zh=浏览器上下文 id（资源只有一个上下文时可省略）"`
	Target    string   `json:"target" validate:"required,minlen=1,maxlen=1000"`
	Values    []string `json:"values" validate:"required,minitems=1"`
}
type KeyArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context),desc_zh=浏览器上下文 id（资源只有一个上下文时可省略）"`
	Key       string `json:"key" validate:"required,minlen=1,maxlen=100"`
}
type DragArgs struct {
	ContextID   string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context),desc_zh=浏览器上下文 id（资源只有一个上下文时可省略）"`
	StartTarget string `json:"startTarget" validate:"required,minlen=1,maxlen=1000"`
	EndTarget   string `json:"endTarget" validate:"required,minlen=1,maxlen=1000"`
}
type FormField struct {
	Name   string `json:"name" validate:"optional,maxlen=200"`
	Target string `json:"target" validate:"required,minlen=1,maxlen=1000"`
	Type   string `json:"type" validate:"optional,enum=text|checkbox|radio|select"`
	Value  any    `json:"value" validate:"optional"`
}
type FillFormArgs struct {
	ContextID string      `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context),desc_zh=浏览器上下文 id（资源只有一个上下文时可省略）"`
	Fields    []FormField `json:"fields" validate:"required,minitems=1"`
}
type DialogArgs struct {
	ContextID  string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context),desc_zh=浏览器上下文 id（资源只有一个上下文时可省略）"`
	Accept     bool   `json:"accept" validate:"required"`
	PromptText string `json:"promptText" validate:"optional,maxlen=2000"`
}
type EvaluateArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context),desc_zh=浏览器上下文 id（资源只有一个上下文时可省略）"`
	Function  string `json:"function" validate:"required,minlen=1,maxlen=20000"`
}
type RunCodeArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context),desc_zh=浏览器上下文 id（资源只有一个上下文时可省略）"`
	Code      string `json:"code" validate:"required,minlen=1,maxlen=20000"`
}
type ConsoleArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context),desc_zh=浏览器上下文 id（资源只有一个上下文时可省略）"`
	Level     string `json:"level" validate:"optional,enum=all|log|info|warning|error|debug"`
	All       *bool  `json:"all" validate:"optional"`
}
type NetReqsArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context),desc_zh=浏览器上下文 id（资源只有一个上下文时可省略）"`
	Static    bool   `json:"static" validate:"optional"`
	Filter    string `json:"filter" validate:"optional,maxlen=500"`
}
type NetReqArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context),desc_zh=浏览器上下文 id（资源只有一个上下文时可省略）"`
	Index     int    `json:"index" validate:"required,min=0"`
	Part      string `json:"part" validate:"optional,enum=summary|headers|body"`
}
type ScreenshotArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context),desc_zh=浏览器上下文 id（资源只有一个上下文时可省略）"`
	Target    string `json:"target" validate:"optional,maxlen=1000"`
	Type      string `json:"type" validate:"optional,enum=png|jpeg"`
	FullPage  bool   `json:"fullPage" validate:"optional"`
}
type PDFArgs struct {
	ContextID       string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context),desc_zh=浏览器上下文 id（资源只有一个上下文时可省略）"`
	Format          string `json:"format" validate:"optional,enum=A4|Letter|Legal|A3|A5"`
	Landscape       bool   `json:"landscape" validate:"optional"`
	PrintBackground *bool  `json:"printBackground" validate:"optional"`
}
type FileUploadArgs struct {
	ContextID string   `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context),desc_zh=浏览器上下文 id（资源只有一个上下文时可省略）"`
	Codes     []string `json:"codes" validate:"required,minitems=1"`
}
type DropArgs struct {
	ContextID string   `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context),desc_zh=浏览器上下文 id（资源只有一个上下文时可省略）"`
	Target    string   `json:"target" validate:"required,minlen=1,maxlen=1000"`
	Codes     []string `json:"codes" validate:"required,minitems=1"`
}
type StorageStateArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128"`
}
type JobResultArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128"`
	JobID     string `json:"job_id" validate:"required,minlen=1,maxlen=128"`
}
type SetStorageArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context),desc_zh=浏览器上下文 id（资源只有一个上下文时可省略）"`
	Code      string `json:"code" validate:"required,minlen=8,maxlen=128"`
}

func (s *Service) register() {
	svc := s.svc
	// ---- session ----
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "create-context", Effect: "write", RequiredScope: "browser:write", RequiredRole: "user",
		TimeoutMS: 60000, Description: "Create a NEW isolated BrowserContext under this browser resource (a resource may own multiple contexts). Pass context_id on later calls to pick one.",
		Descriptions: arp.L("Create a NEW isolated BrowserContext under this browser resource (a resource may own multiple contexts). Pass context_id on later calls to pick one.", "在此浏览器资源下创建一个新的隔离 BrowserContext（一个资源可以拥有多个上下文）。后续调用请传入 context_id 选择目标。"),
		UI:           &arp.UI{Card: "browser/session-card", Height: 160}},
		func(ctx *arp.Ctx, a CreateContextArgs) (any, *arp.Error) {
			args := map[string]any{}
			if a.Width > 0 {
				args["width"] = a.Width
			}
			if a.Height > 0 {
				args["height"] = a.Height
			}
			cid, e := s.createContextID(ctx.Cancel, ctx.Resource, args)
			if e != nil {
				return nil, arp.NewError(arp.ErrUnavailable, e.Error(), nil)
			}
			return map[string]any{"context_id": cid, "resource_id": ctx.Resource, "contexts": s.listContextIDs(ctx.Resource)}, nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "close-context", Effect: "write", RequiredScope: "browser:write", RequiredRole: "user", Idempotent: true,
		TimeoutMS: 30000, Description: "Close one BrowserContext of this resource (context_id) or all of them (all=true).",
		Descriptions: arp.L("Close one BrowserContext of this resource (context_id) or all of them (all=true).", "关闭此资源的一个 BrowserContext（context_id）或全部（all=true）。")},
		func(ctx *arp.Ctx, a CloseArgs) (any, *arp.Error) {
			if a.All {
				ids := s.clearContextIDs(ctx.Resource)
				for _, cid := range ids {
					_, _ = s.be.Tool(ctx.Cancel, "close-context", map[string]any{"context_id": cid})
				}
				return map[string]any{"closed": len(ids), "contexts": []string{}}, nil
			}
			cid := a.ContextID
			if cid == "" {
				// exactly one context: close it; otherwise require an explicit id
				ids := s.listContextIDs(ctx.Resource)
				if len(ids) != 1 {
					return nil, ctx.NewLocalizedError(arp.ErrInvalidArgs, "browser.context_required", map[string]any{"contexts": ids})
				}
				cid = ids[0]
			}
			if !containsStr(s.listContextIDs(ctx.Resource), cid) {
				return nil, ctx.NewLocalizedError(arp.ErrForbidden, "browser.context_forbidden", map[string]any{"context_id": cid}, cid)
			}
			_, err := s.be.Tool(ctx.Cancel, "close-context", map[string]any{"context_id": cid})
			s.removeContextID(ctx.Resource, cid)
			if err != nil {
				return nil, arp.NewError(arp.ErrInternal, err.Error(), nil)
			}
			return map[string]any{"closed": 1, "context_id": cid, "contexts": s.listContextIDs(ctx.Resource)}, nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "list-contexts", Effect: "read", RequiredScope: "browser:read", RequiredRole: "user",
		Description:  "List the BrowserContext ids owned by this browser resource.",
		Descriptions: arp.L("List the BrowserContext ids owned by this browser resource.", "列出此浏览器资源拥有的 BrowserContext id。")},
		func(ctx *arp.Ctx, a EmptyArgs) (any, *arp.Error) {
			ids := s.listContextIDs(ctx.Resource)
			if ids == nil {
				ids = []string{}
			}
			return map[string]any{"contexts": ids, "count": len(ids)}, nil
		})

	// ---- read-only (watcher allowed) ----
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "snapshot", Effect: "read", RequiredScope: "browser:read", RequiredRole: "user", TimeoutMS: 60000,
		Description:  "Accessibility-style snapshot of the page with element refs (e1, e2...).",
		Descriptions: arp.L("Accessibility-style snapshot of the page with element refs (e1, e2...).", "页面可访问性风格快照，带元素引用（e1、e2…）。")},
		func(ctx *arp.Ctx, a SnapshotArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "snapshot", ctx.Language, withCtx(map[string]any{"depth": a.Depth, "boxes": a.Boxes}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "find", Effect: "read", RequiredScope: "browser:read", RequiredRole: "user", TimeoutMS: 60000,
		Description:  "Find elements whose name/text matches (regex optional).",
		Descriptions: arp.L("Find elements whose name/text matches (regex optional).", "查找名称/文本匹配的元素（可选正则）。")},
		func(ctx *arp.Ctx, a FindArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "find", ctx.Language, withCtx(map[string]any{"text": a.Text, "regex": a.Regex}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "console-messages", Effect: "read", RequiredScope: "browser:read", RequiredRole: "user", TimeoutMS: 30000,
		Description:  "Console messages collected from pages in this context.",
		Descriptions: arp.L("Console messages collected from pages in this context.", "此上下文中页面产生的控制台消息。")},
		func(ctx *arp.Ctx, a ConsoleArgs) (any, *arp.Error) {
			args := map[string]any{"level": a.Level}
			if a.All != nil {
				args["all"] = *a.All
			}
			res, e := s.call(ctx.Cancel, ctx.Resource, "console-messages", ctx.Language, withCtx(args, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "network-requests", Effect: "read", RequiredScope: "browser:read", RequiredRole: "user", TimeoutMS: 60000,
		Description:  "List network requests (static: include static assets; filter: regex on URL).",
		Descriptions: arp.L("List network requests (static: include static assets; filter: regex on URL).", "列出网络请求（static：包含静态资源；filter：对 URL 的正则过滤）。")},
		func(ctx *arp.Ctx, a NetReqsArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "network-requests", ctx.Language, withCtx(map[string]any{"static": a.Static, "filter": a.Filter}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "network-request", Effect: "read", RequiredScope: "browser:read", RequiredRole: "user", TimeoutMS: 60000,
		Description:  "Details for one network request by index (summary|headers|body).",
		Descriptions: arp.L("Details for one network request by index (summary|headers|body).", "按索引查看某个网络请求详情（summary|headers|body）。")},
		func(ctx *arp.Ctx, a NetReqArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "network-request", ctx.Language, withCtx(map[string]any{"index": a.Index, "part": a.Part}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "storage-state", Effect: "read", RequiredScope: "browser:read", RequiredRole: "user", TimeoutMS: 30000,
		Description:  "Cookies + localStorage of this browser context.",
		Descriptions: arp.L("Cookies + localStorage of this browser context.", "此浏览器上下文的 Cookie + localStorage。")},
		func(ctx *arp.Ctx, a StorageStateArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "storage-state", ctx.Language, withCtx(nil, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})

	// ---- navigation ----
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "navigate", Effect: "write", RequiredScope: "browser:write", RequiredRole: "user", TimeoutMS: 120000,
		Description:  "Navigate the active page to a URL. UI card shows the resulting page.",
		Descriptions: arp.L("Navigate the active page to a URL. UI card shows the resulting page.", "将当前活动页面导航到指定 URL。UI 卡片展示结果页面。"),
		UI:           &arp.UI{Card: "browser/page-card", Height: 200}},
		func(ctx *arp.Ctx, a NavigateArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "navigate", ctx.Language, withCtx(map[string]any{"url": a.URL, "timeout": a.Timeout}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "navigate-back", Effect: "write", RequiredScope: "browser:write", RequiredRole: "user", TimeoutMS: 60000,
		Description:  "Go back in browser history.",
		Descriptions: arp.L("Go back in browser history.", "浏览器历史后退。")},
		func(ctx *arp.Ctx, a BackArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "navigate-back", ctx.Language, withCtx(nil, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "wait-for", Effect: "write", RequiredScope: "browser:write", RequiredRole: "user", TimeoutMS: 180000,
		Description:  "Wait for text to appear/disappear, or a number of seconds.",
		Descriptions: arp.L("Wait for text to appear/disappear, or a number of seconds.", "等待文本出现/消失，或等待指定秒数。")},
		func(ctx *arp.Ctx, a WaitForArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "wait-for", ctx.Language, withCtx(map[string]any{"time": a.Time, "text": a.Text, "textGone": a.TextGone}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "resize", Effect: "write", RequiredScope: "browser:write", RequiredRole: "user", TimeoutMS: 30000,
		Description:  "Set the viewport size.",
		Descriptions: arp.L("Set the viewport size.", "设置视口尺寸。")},
		func(ctx *arp.Ctx, a ResizeArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "resize", ctx.Language, withCtx(map[string]any{"width": a.Width, "height": a.Height}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "tabs", Effect: "write", RequiredScope: "browser:write", RequiredRole: "user", TimeoutMS: 60000,
		Description:  "Manage tabs: list, new (optionally with url), select (index), close (index).",
		Descriptions: arp.L("Manage tabs: list, new (optionally with url), select (index), close (index).", "管理标签页：list、new（可选 url）、select（index）、close（index）。")},
		func(ctx *arp.Ctx, a TabsArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "tabs", ctx.Language, withCtx(map[string]any{"action": a.Action, "index": a.Index, "url": a.URL}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})

	// ---- interaction ----
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "click", Effect: "write", RequiredScope: "browser:write", RequiredRole: "user", TimeoutMS: 60000,
		Description:  "Click an element (snapshot ref e12 or a Playwright selector).",
		Descriptions: arp.L("Click an element (snapshot ref e12 or a Playwright selector).", "点击一个元素（快照引用如 e12，或 Playwright 选择器）。"),
		UI:           &arp.UI{Card: "browser/action-card", Height: 140}},
		func(ctx *arp.Ctx, a ClickArgs) (any, *arp.Error) {
			args := map[string]any{"target": a.Target, "doubleClick": a.DoubleClick}
			if a.ContextID != "" {
				args["context_id"] = a.ContextID
			}
			if a.Button != "" {
				args["button"] = a.Button
			}
			if len(a.Modifiers) > 0 {
				args["modifiers"] = a.Modifiers
			}
			res, e := s.call(ctx.Cancel, ctx.Resource, "click", ctx.Language, args)
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "type", Effect: "write", RequiredScope: "browser:write", RequiredRole: "user", TimeoutMS: 60000,
		Description:  "Fill an input (ref or selector) and optionally submit (Enter).",
		Descriptions: arp.L("Fill an input (ref or selector) and optionally submit (Enter).", "填写输入框（引用或选择器），可选提交（Enter）。"),
		UI:           &arp.UI{Card: "browser/action-card", Height: 140}},
		func(ctx *arp.Ctx, a TypeArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "type", ctx.Language, withCtx(map[string]any{"target": a.Target, "text": a.Text, "submit": a.Submit, "slowly": a.Slowly}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "hover", Effect: "write", RequiredScope: "browser:write", RequiredRole: "user", TimeoutMS: 60000,
		Description:  "Hover an element.",
		Descriptions: arp.L("Hover an element.", "悬停一个元素。")},
		func(ctx *arp.Ctx, a HoverArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "hover", ctx.Language, withCtx(map[string]any{"target": a.Target}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "select-option", Effect: "write", RequiredScope: "browser:write", RequiredRole: "user", TimeoutMS: 60000,
		Description:  "Select option(s) in a <select>.",
		Descriptions: arp.L("Select option(s) in a <select>.", "在 <select> 中选择选项。")},
		func(ctx *arp.Ctx, a SelectArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "select-option", ctx.Language, withCtx(map[string]any{"target": a.Target, "values": a.Values}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "press-key", Effect: "write", RequiredScope: "browser:write", RequiredRole: "user", TimeoutMS: 30000,
		Description:  "Press a keyboard key (e.g. Enter, Tab, Control+a).",
		Descriptions: arp.L("Press a keyboard key (e.g. Enter, Tab, Control+a).", "按下键盘按键（如 Enter、Tab、Control+a）。")},
		func(ctx *arp.Ctx, a KeyArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "press-key", ctx.Language, withCtx(map[string]any{"key": a.Key}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "drag", Effect: "write", RequiredScope: "browser:write", RequiredRole: "user", TimeoutMS: 60000,
		Description:  "Drag from startTarget to endTarget.",
		Descriptions: arp.L("Drag from startTarget to endTarget.", "从 startTarget 拖拽到 endTarget。")},
		func(ctx *arp.Ctx, a DragArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "drag", ctx.Language, withCtx(map[string]any{"startTarget": a.StartTarget, "endTarget": a.EndTarget}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "fill-form", Effect: "write", RequiredScope: "browser:write", RequiredRole: "user", TimeoutMS: 60000,
		Description:  "Fill several fields at once.",
		Descriptions: arp.L("Fill several fields at once.", "一次性填写多个字段。")},
		func(ctx *arp.Ctx, a FillFormArgs) (any, *arp.Error) {
			fields := make([]any, 0, len(a.Fields))
			for _, f := range a.Fields {
				fields = append(fields, map[string]any{"name": f.Name, "target": f.Target, "type": f.Type, "value": f.Value})
			}
			res, e := s.call(ctx.Cancel, ctx.Resource, "fill-form", ctx.Language, withCtx(map[string]any{"fields": fields}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "handle-dialog", Effect: "write", RequiredScope: "browser:write", RequiredRole: "user", TimeoutMS: 30000,
		Description:  "Accept or dismiss the next dialog (promptText for prompts).",
		Descriptions: arp.L("Accept or dismiss the next dialog (promptText for prompts).", "接受或关闭下一个对话框（prompt 可用 promptText）。")},
		func(ctx *arp.Ctx, a DialogArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "handle-dialog", ctx.Language, withCtx(map[string]any{"accept": a.Accept, "promptText": a.PromptText}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "evaluate", Effect: "write", RequiredScope: "browser:write", RequiredRole: "user", TimeoutMS: 60000,
		Description:  "Run a JS function expression in the page ASYNCHRONOUSLY: returns accepted + job_id immediately; the result (or error) arrives later as a script-result event.",
		Descriptions: arp.L("Run a JS function expression in the page ASYNCHRONOUSLY: returns accepted + job_id immediately; the result (or error) arrives later as a script-result event.", "在页面中异步执行 JS 函数表达式：立即返回 accepted + job_id；结果（或错误）随后以 script-result 事件返回。")},
		func(ctx *arp.Ctx, a EvaluateArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "evaluate", ctx.Language, withCtx(map[string]any{"function": a.Function}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "run-code", Effect: "write", RequiredScope: "browser:write", RequiredRole: "user", TimeoutMS: 120000,
		Description:  "Escape hatch (original run-code semantics): run a JS snippet with a `page` shim in the page ASYNCHRONOUSLY: returns accepted + job_id immediately; the result arrives later as a script-result event.",
		Descriptions: arp.L("Escape hatch (original run-code semantics): run a JS snippet with a `page` shim in the page ASYNCHRONOUSLY: returns accepted + job_id immediately; the result arrives later as a script-result event.", "逃生口（原 run-code 语义）：在页面中用 `page` shim 异步执行 JS 片段：立即返回 accepted + job_id；结果随后以 script-result 事件返回。")},
		func(ctx *arp.Ctx, a RunCodeArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "run-code", ctx.Language, withCtx(map[string]any{"code": a.Code}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})

	// ---- files ----
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "take-screenshot", Effect: "write", RequiredScope: "browser:write", RequiredRole: "user", TimeoutMS: 120000,
		Description:  "Capture a screenshot (page or element); stored in the public file service and returned as file_code/file:<code>.",
		Descriptions: arp.L("Capture a screenshot (page or element); stored in the public file service and returned as file_code/file:<code>.", "截取屏幕截图（页面或元素）；存入公共文件服务并返回 file_code/file:<code>。"),
		UI:           &arp.UI{Card: "browser/screenshot-card", Height: 220}},
		func(ctx *arp.Ctx, a ScreenshotArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "take-screenshot", ctx.Language, withCtx(map[string]any{"target": a.Target, "type": a.Type, "fullPage": a.FullPage}, a.ContextID))
			if e != nil {
				return nil, e
			}
			out := s.result(res)
			if res.File != nil {
				code, sha, ferr := s.uploadFileBytes(ctx.Cancel, res.File)
				if ferr != nil {
					return nil, arp.NewError(arp.ErrUnavailable, "screenshot upload: "+ferr.Error(), nil)
				}
				if code != "" {
					out["file_code"] = code
					out["file"] = "file:" + code
					out["sha256"] = sha
					out["media_type"] = res.File.Mime
				}
			}
			return out, nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "pdf-save", Effect: "write", RequiredScope: "browser:write", RequiredRole: "user", TimeoutMS: 120000,
		Description:  "Save the page as PDF; stored in the public file service and returned as file_code/file:<code>.",
		Descriptions: arp.L("Save the page as PDF; stored in the public file service and returned as file_code/file:<code>.", "将页面保存为 PDF；存入公共文件服务并返回 file_code/file:<code>。"),
		UI:           &arp.UI{Card: "browser/file-card", Height: 120}},
		func(ctx *arp.Ctx, a PDFArgs) (any, *arp.Error) {
			args := map[string]any{"format": a.Format, "landscape": a.Landscape}
			if a.PrintBackground != nil {
				args["printBackground"] = *a.PrintBackground
			}
			res, e := s.call(ctx.Cancel, ctx.Resource, "pdf-save", ctx.Language, withCtx(args, a.ContextID))
			if e != nil {
				return nil, e
			}
			out := s.result(res)
			if res.File != nil {
				code, sha, ferr := s.uploadFileBytes(ctx.Cancel, res.File)
				if ferr != nil {
					return nil, arp.NewError(arp.ErrUnavailable, "pdf upload: "+ferr.Error(), nil)
				}
				if code != "" {
					out["file_code"] = code
					out["file"] = "file:" + code
					out["sha256"] = sha
					out["media_type"] = res.File.Mime
				}
			}
			return out, nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "file-upload", Effect: "write", RequiredScope: "browser:write", RequiredRole: "user", TimeoutMS: 60000,
		Description:  "Upload files given by file codes into the page's <input type=file>. (Sidecar receives names; codes are resolved through the file service.)",
		Descriptions: arp.L("Upload files given by file codes into the page's <input type=file>. (Codes are resolved through the file service; the browser receives temp files.)", "把文件代码对应的文件上传到页面的 <input type=file>。（文件代码通过文件服务解析，浏览器后端接收临时文件。）")},
		func(ctx *arp.Ctx, a FileUploadArgs) (any, *arp.Error) {
			// input.setFiles needs local files; we send {name, base64} entries and
			// the browser backend writes temp files.
			files := make([]map[string]any, 0, len(a.Codes))
			for _, code := range a.Codes {
				data, mt, err := s.downloadFileBytes(ctx.Cancel, code)
				if err != nil {
					return nil, arp.NewError(arp.ErrNotFound, err.Error(), map[string]any{"file_code": code})
				}
				ext := filepathExt(mt)
				files = append(files, map[string]any{"name": code + ext, "base64": base64.StdEncoding.EncodeToString(data), "mime": mt})
			}
			res, e := s.call(ctx.Cancel, ctx.Resource, "file-upload", ctx.Language, withCtx(map[string]any{"files": files}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "drop", Effect: "write", RequiredScope: "browser:write", RequiredRole: "user", TimeoutMS: 60000,
		Description:  "Drop files (by file code) onto an element.",
		Descriptions: arp.L("Drop files (by file code) onto an element.", "把文件（按文件代码）拖放到元素上。")},
		func(ctx *arp.Ctx, a DropArgs) (any, *arp.Error) {
			paths := make([]map[string]any, 0, len(a.Codes))
			for _, code := range a.Codes {
				data, mt, err := s.downloadFileBytes(ctx.Cancel, code)
				if err != nil {
					return nil, arp.NewError(arp.ErrNotFound, err.Error(), map[string]any{"file_code": code})
				}
				paths = append(paths, map[string]any{"name": code + filepathExt(mt), "base64": base64.StdEncoding.EncodeToString(data)})
			}
			res, e := s.call(ctx.Cancel, ctx.Resource, "drop", ctx.Language, withCtx(map[string]any{"target": a.Target, "paths": paths}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "set-storage-state", Effect: "write", RequiredScope: "browser:write", RequiredRole: "user", TimeoutMS: 60000,
		Description:  "Load cookies/localStorage from a JSON file (file code previously saved by storage_state).",
		Descriptions: arp.L("Load cookies/localStorage from a JSON file (file code previously saved by storage_state).", "从 JSON 文件（之前由 storage-state 保存的文件代码）加载 Cookie/localStorage。")},
		func(ctx *arp.Ctx, a SetStorageArgs) (any, *arp.Error) {
			data, _, err := s.downloadFileBytes(ctx.Cancel, a.Code)
			if err != nil {
				return nil, arp.NewError(arp.ErrNotFound, err.Error(), map[string]any{"file_code": a.Code})
			}
			var state any
			if jsonErr := jsonUnmarshal(data, &state); jsonErr != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, "storage state is not valid JSON: "+jsonErr.Error(), nil)
			}
			res, e := s.call(ctx.Cancel, ctx.Resource, "set-storage-state", ctx.Language, withCtx(map[string]any{"state": state}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})

	// ---- event subscriptions (single role: everyone may watch every browser event) ----
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "watch-add", Effect: "write", RequiredScope: "browser:read", RequiredRole: "user",
		Description:  "Subscribe this browser resource to event types: console-entry, network-request, network-response, user-prompt-opened, navigation-started, loaded, context-closed, script-result.",
		Descriptions: arp.L("Subscribe this browser resource to event types: console-entry, network-request, network-response, user-prompt-opened, navigation-started, loaded, context-closed, script-result.", "订阅此浏览器资源的事件类型：console-entry、network-request、network-response、user-prompt-opened、navigation-started、loaded、context-closed、script-result。")},
		func(ctx *arp.Ctx, a WatchAddArgs) (any, *arp.Error) {
			for _, ev := range a.Events {
				if !watchableEvents[ev] {
					return nil, arp.NewError(arp.ErrInvalidArgs, "unknown event type "+ev, map[string]any{"known_events": watchableList()})
				}
			}
			s.subMu.Lock()
			set := s.subs[ctx.Resource]
			if set == nil {
				set = map[string]bool{}
				s.subs[ctx.Resource] = set
			}
			for _, ev := range a.Events {
				set[ev] = true
			}
			cur := keysOf(set)
			s.subMu.Unlock()
			return map[string]any{"events": cur}, nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "watch-remove", Effect: "write", RequiredScope: "browser:read", RequiredRole: "user",
		Description:  "Unsubscribe from event types.",
		Descriptions: arp.L("Unsubscribe from event types.", "取消订阅事件类型。")},
		func(ctx *arp.Ctx, a WatchRemoveArgs) (any, *arp.Error) {
			s.subMu.Lock()
			set := s.subs[ctx.Resource]
			for _, ev := range a.Events {
				delete(set, ev)
			}
			cur := keysOf(set)
			s.subMu.Unlock()
			return map[string]any{"events": cur}, nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "watch-list", Effect: "read", RequiredScope: "browser:read", RequiredRole: "user",
		Description:  "List this browser resource's event subscriptions.",
		Descriptions: arp.L("List this browser resource's event subscriptions.", "列出此浏览器资源的事件订阅。")},
		func(ctx *arp.Ctx, a EmptyArgs) (any, *arp.Error) {
			s.subMu.Lock()
			cur := keysOf(s.subs[ctx.Resource])
			s.subMu.Unlock()
			if cur == nil {
				cur = []string{}
			}
			return map[string]any{"events": cur}, nil
		})

	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "job-result", Effect: "read", RequiredScope: "browser:read", RequiredRole: "user", TimeoutMS: 30000,
		Description:  "Poll an asynchronous script job (evaluate / run-code) by job_id; the same result is also pushed as a script-result event.",
		Descriptions: arp.L("Poll an asynchronous script job (evaluate / run-code) by job_id; the same result is also pushed as a script-result event.", "按 job_id 轮询异步脚本任务（evaluate / run-code）；相同结果也会以 script-result 事件推送。")},
		func(ctx *arp.Ctx, a JobResultArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "job-result", ctx.Language, withCtx(map[string]any{"job_id": a.JobID}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})

	// provisioning (account model): core sends account_id + resource; the SDK
	// records the resource on the account's resource list (creating the account
	// if account_id is empty) and resolves ctx.Role per invoke from it. The
	// provider never sees agent ids.
	arp.Provision(svc, BrowserType, func(ctx *arp.Ctx, a arp.ProvisionArgs) (arp.ProvisionResult, *arp.Error) {
		return arp.ProvisionResult{OK: true, AccountID: a.AccountID, ResourceID: a.ResourceID, Details: map[string]any{"role": a.Role}}, nil
	})
	arp.Deprovision(svc, BrowserType, func(ctx *arp.Ctx, a arp.ProvisionArgs) *arp.Error {
		for _, cid := range s.clearContextIDs(a.ResourceID) {
			_, _ = s.be.Tool(context.Background(), "close-context", map[string]any{"context_id": cid})
		}
		return nil
	})
}

// helper to avoid extra imports in service.go
var _ = context.Background
var _ = strings.TrimSpace
var _ = base64.StdEncoding
var _ = time.Second

func filepathExt(mt string) string {
	switch {
	case strings.Contains(mt, "png"):
		return ".png"
	case strings.Contains(mt, "jpeg"), strings.Contains(mt, "jpg"):
		return ".jpg"
	case strings.Contains(mt, "pdf"):
		return ".pdf"
	case strings.Contains(mt, "json"):
		return ".json"
	case strings.Contains(mt, "text"):
		return ".txt"
	}
	return ".bin"
}

func jsonUnmarshal(data []byte, v any) error { return json.Unmarshal(data, v) }

func withCtx(args map[string]any, userContext string) map[string]any {
	if args == nil {
		args = map[string]any{}
	}
	if userContext != "" {
		args["context_id"] = userContext
	}
	return args
}

func containsStr(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// Watchable browser events (from WebDriver BiDi: log.entryAdded,
// network.beforeRequestSent, network.responseCompleted,
// browsingContext.userPromptOpened, browsingContext.navigationStarted,
// browsingContext.load, plus context-closed emitted by this service).
var watchableEvents = map[string]bool{
	"console-entry": true, "network-request": true, "network-response": true,
	"user-prompt-opened": true, "navigation-started": true, "loaded": true,
	"context-closed": true, "script-result": true,
}

func watchableList() []string {
	out := make([]string, 0, len(watchableEvents))
	for k := range watchableEvents {
		out = append(out, k)
	}
	return out
}

func keysOf(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func (s *Service) subscribed(rid, evType string) bool {
	s.subMu.Lock()
	defer s.subMu.Unlock()
	set := s.subs[rid]
	return set != nil && set[evType]
}

// anySubscriptions reports whether any resource is watching anything.
func (s *Service) anySubscriptions() bool {
	s.subMu.Lock()
	defer s.subMu.Unlock()
	for _, set := range s.subs {
		if len(set) > 0 {
			return true
		}
	}
	return false
}

// resourceForContextID maps a BiDi browser context id back to its resource_id.
func (s *Service) resourceForContextID(cid string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for rid, set := range s.ctxs {
		if _, ok := set[cid]; ok {
			return rid
		}
	}
	return ""
}

// StartEventPoll polls the browser backend's BiDi event log and republishes subscribed
// events as ARP events (core routes them to grant holders by resource_id).
func (s *Service) StartEventPoll(ctx context.Context) {
	es, ok := s.be.(EventSource)
	if !ok {
		return
	}
	go func() {
		t := time.NewTicker(400 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				cur := s.currentCursor()
				evs, last, err := es.Events(ctx, cur)
				if err != nil {
					continue
				}
				if last < cur {
					// browser restarted: its event sequence restarted from 0
					s.setCursor(0)
					continue
				}
				if len(evs) == 0 {
					continue
				}
				for _, ev := range evs {
					rid := s.resourceForContextID(ev.ContextID)
					if rid == "" {
						continue
					}
					// script-result completes an accepted async evaluate/run-code call: always forward.
					if ev.Type != "script-result" && !s.subscribed(rid, ev.Type) {
						continue
					}
					if s.notify != nil {
						payload := map[string]any{"context_id": ev.ContextID, "type": ev.Type}
						for k, v := range ev.Payload {
							payload[k] = v
						}
						_ = s.notify(ctx, BrowserType, rid, ev.Type, payload)
					}
				}
				s.setCursor(last)
			}
		}
	}()
}

func (s *Service) currentCursor() int64 { s.evMu.Lock(); defer s.evMu.Unlock(); return s.evAfter }
func (s *Service) setCursor(n int64)    { s.evMu.Lock(); s.evAfter = n; s.evMu.Unlock() }

// WatchAddArgs / WatchRemoveArgs are the subscription argument types.
type WatchAddArgs struct {
	Events []string `json:"events" validate:"required,minitems=1"`
}
type WatchRemoveArgs struct {
	Events []string `json:"events" validate:"required,minitems=1"`
}
