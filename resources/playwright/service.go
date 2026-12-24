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
	ServiceID = "playwright-res"
	BrowserType = "browser"
)

// Service is the browser resource service.
type Service struct {
	be   Backend
	fc   *arp.FileClient
	svc  *arp.Service
	mu   sync.Mutex
	idle time.Duration
	ctxs map[string]map[string]time.Time // resource_id -> set of context_ids (one browser resource may own MANY contexts)
}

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
	s := &Service{be: opt.Backend, fc: opt.Files, idle: opt.IdleTimeout, ctxs: map[string]map[string]time.Time{}}
	svc := arp.New(ServiceID, "1.0.0")
	svc.Description = "Playwright browser automation over a remote Chromium sidecar; one isolated context per browser resource."
	svc.Resource(arp.ResourceType{Type: BrowserType, Stateful: true,
		Description: "A browser session (one isolated BrowserContext). Resource id: browser/<session>[#<scope>]."})
	svc.Roles(BrowserType, map[string]arp.Role{
		"maintainer": {Level: 30, Description: "drive the browser and close contexts"},
		"developer":  {Level: 20, Description: "drive the browser (create context, navigate, click, type, screenshot, ...)"},
		"watcher":    {Level: 10, Description: "read-only inspection: snapshot, console, network, storage state"},
	})
	svc.WithUI(BrowserType, arp.UI{Base: "/res-ui/" + ServiceID + "/1.0.0/", Version: "1.0.0", Detail: "browser/panel", Height: 260})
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

// createContext creates a NEW isolated BrowserContext for this resource (a
// browser resource may own many contexts; context_id selects which one a call
// targets).
func (s *Service) createContext(ctx context.Context, rid string, args map[string]any) (string, error) {
	if args == nil {
		args = map[string]any{}
	}
	res, err := s.be.Tool(ctx, "create-context", args)
	if err != nil {
		return "", err
	}
	newID, _ := res.Data["context_id"].(string)
	if newID == "" {
		return "", fmt.Errorf("sidecar did not return context_id")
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

// resolveContext picks the context_id for a call:
//   - explicit args["context_id"] must belong to this resource (else forbidden);
//   - otherwise, if the resource has exactly one context, use it;
//   - otherwise error asking for context_id (or call create_context).
func (s *Service) resolveContext(rid string, args map[string]any) (string, error) {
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

func (s *Service) removeContext(rid, cid string) {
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

func (s *Service) listContexts(rid string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for cid := range s.ctxs[rid] {
		out = append(out, cid)
	}
	return out
}

func (s *Service) clearContexts(rid string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for cid := range s.ctxs[rid] {
		out = append(out, cid)
	}
	delete(s.ctxs, rid)
	return out
}

func (s *Service) call(ctx context.Context, rid, tool string, args map[string]any) (SidecarResult, *arp.Error) {
	if args == nil {
		args = map[string]any{}
	}
	cid, err := s.resolveContext(rid, args)
	if err != nil {
		code := arp.ErrUnavailable
		if strings.Contains(err.Error(), "does not belong") {
			code = arp.ErrForbidden
		} else if strings.Contains(err.Error(), "no browser context") || strings.Contains(err.Error(), "multiple contexts") {
			code = arp.ErrConflict
		}
		return SidecarResult{}, arp.NewError(code, err.Error(), nil)
	}
	args["context_id"] = cid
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
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context)"`
	URL     string `json:"url" validate:"required,minlen=8,maxlen=4096,pattern=^https?://|^about:"`
	Timeout int    `json:"timeout" validate:"optional,min=1000,max=120000"`
}
type BackArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128"`
}
type SnapshotArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context)"`
	Depth int  `json:"depth" validate:"optional,min=1,max=32"`
	Boxes bool `json:"boxes" validate:"optional"`
}
type FindArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context)"`
	Text  string `json:"text" validate:"required,minlen=1,maxlen=500"`
	Regex bool   `json:"regex" validate:"optional"`
}
type WaitForArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context)"`
	Time     int    `json:"time" validate:"optional,min=0,max=120"`
	Text     string `json:"text" validate:"optional,maxlen=500"`
	TextGone string `json:"textGone" validate:"optional,maxlen=500"`
}
type ResizeArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context)"`
	Width  int `json:"width" validate:"required,min=100,max=10000"`
	Height int `json:"height" validate:"required,min=100,max=10000"`
}
type TabsArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context)"`
	Action string `json:"action" validate:"required,enum=list|new|select|close"`
	Index  int    `json:"index" validate:"optional,min=0,max=100"`
	URL    string `json:"url" validate:"optional,maxlen=4096"`
}
type ClickArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context)"`
	Target      string   `json:"target" validate:"required,minlen=1,maxlen=1000"`
	DoubleClick bool     `json:"doubleClick" validate:"optional"`
	Button      string   `json:"button" validate:"optional,enum=left|right|middle"`
	Modifiers   []string `json:"modifiers" validate:"optional"`
}
type TypeArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context)"`
	Target string `json:"target" validate:"required,minlen=1,maxlen=1000"`
	Text   string `json:"text" validate:"optional,maxlen=10000"`
	Submit bool   `json:"submit" validate:"optional"`
	Slowly bool   `json:"slowly" validate:"optional"`
}
type HoverArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context)"`
	Target string `json:"target" validate:"required,minlen=1,maxlen=1000"`
}
type SelectArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context)"`
	Target string   `json:"target" validate:"required,minlen=1,maxlen=1000"`
	Values []string `json:"values" validate:"required,minitems=1"`
}
type KeyArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context)"`
	Key string `json:"key" validate:"required,minlen=1,maxlen=100"`
}
type DragArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context)"`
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
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context)"`
	Fields []FormField `json:"fields" validate:"required,minitems=1"`
}
type DialogArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context)"`
	Accept     bool   `json:"accept" validate:"required"`
	PromptText string `json:"promptText" validate:"optional,maxlen=2000"`
}
type EvaluateArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context)"`
	Function string `json:"function" validate:"required,minlen=1,maxlen=20000"`
}
type RunCodeArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context)"`
	Code string `json:"code" validate:"required,minlen=1,maxlen=20000"`
}
type ConsoleArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context)"`
	Level string `json:"level" validate:"optional,enum=all|log|info|warning|error|debug"`
	All   *bool  `json:"all" validate:"optional"`
}
type NetReqsArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context)"`
	Static bool   `json:"static" validate:"optional"`
	Filter string `json:"filter" validate:"optional,maxlen=500"`
}
type NetReqArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context)"`
	Index int    `json:"index" validate:"required,min=0"`
	Part  string `json:"part" validate:"optional,enum=summary|headers|body"`
}
type ScreenshotArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context)"`
	Target   string `json:"target" validate:"optional,maxlen=1000"`
	Type     string `json:"type" validate:"optional,enum=png|jpeg"`
	FullPage bool   `json:"fullPage" validate:"optional"`
}
type PDFArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context)"`
	Format          string `json:"format" validate:"optional,enum=A4|Letter|Legal|A3|A5"`
	Landscape       bool   `json:"landscape" validate:"optional"`
	PrintBackground *bool  `json:"printBackground" validate:"optional"`
}
type FileUploadArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context)"`
	Codes []string `json:"codes" validate:"required,minitems=1"`
}
type DropArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context)"`
	Target string   `json:"target" validate:"required,minlen=1,maxlen=1000"`
	Codes  []string `json:"codes" validate:"required,minitems=1"`
}
type StorageStateArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128"`
}
type SetStorageArgs struct {
	ContextID string `json:"context_id" validate:"optional,maxlen=128,desc=browser context id (omit when the resource has exactly one context)"`
	Code string `json:"code" validate:"required,minlen=8,maxlen=128"`
}

func (s *Service) register() {
	svc := s.svc
	// ---- session ----
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "create-context", Effect: "write", RequiredScope: "browser:write", RequiredRole: "developer",
		TimeoutMS: 60000, Description: "Create a NEW isolated BrowserContext under this browser resource (a resource may own multiple contexts). Pass context_id on later calls to pick one.",
		UI: &arp.UI{Card: "browser/session-card", Height: 160}},
		func(ctx *arp.Ctx, a CreateContextArgs) (any, *arp.Error) {
			args := map[string]any{}
			if a.Width > 0 {
				args["width"] = a.Width
			}
			if a.Height > 0 {
				args["height"] = a.Height
			}
			cid, e := s.createContext(ctx.Cancel, ctx.Resource, args)
			if e != nil {
				return nil, arp.NewError(arp.ErrUnavailable, e.Error(), nil)
			}
			return map[string]any{"context_id": cid, "resource_id": ctx.Resource, "contexts": s.listContexts(ctx.Resource)}, nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "close-context", Effect: "write", RequiredScope: "browser:write", RequiredRole: "maintainer", Idempotent: true,
		TimeoutMS: 30000, Description: "Close one BrowserContext of this resource (context_id) or all of them (all=true)."},
		func(ctx *arp.Ctx, a CloseArgs) (any, *arp.Error) {
			if a.All {
				ids := s.clearContexts(ctx.Resource)
				for _, cid := range ids {
					_, _ = s.be.Tool(ctx.Cancel, "close-context", map[string]any{"context_id": cid})
				}
				return map[string]any{"closed": len(ids), "contexts": []string{}}, nil
			}
			cid := a.ContextID
			if cid == "" {
				// exactly one context: close it; otherwise require an explicit id
				ids := s.listContexts(ctx.Resource)
				if len(ids) != 1 {
					return nil, arp.NewError(arp.ErrInvalidArgs, "context_id is required when the resource has 0 or multiple contexts (or pass all=true)", map[string]any{"contexts": ids})
				}
				cid = ids[0]
			}
			if !containsStr(s.listContexts(ctx.Resource), cid) {
				return nil, arp.NewError(arp.ErrForbidden, "context_id does not belong to this browser resource", map[string]any{"context_id": cid})
			}
			_, err := s.be.Tool(ctx.Cancel, "close-context", map[string]any{"context_id": cid})
			s.removeContext(ctx.Resource, cid)
			if err != nil {
				return nil, arp.NewError(arp.ErrInternal, err.Error(), nil)
			}
			return map[string]any{"closed": 1, "context_id": cid, "contexts": s.listContexts(ctx.Resource)}, nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "list-contexts", Effect: "read", RequiredScope: "browser:read", RequiredRole: "watcher",
		Description: "List the BrowserContext ids owned by this browser resource."},
		func(ctx *arp.Ctx, a EmptyArgs) (any, *arp.Error) {
			ids := s.listContexts(ctx.Resource)
			if ids == nil {
				ids = []string{}
			}
			return map[string]any{"contexts": ids, "count": len(ids)}, nil
		})

	// ---- read-only (watcher allowed) ----
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "snapshot", Effect: "read", RequiredScope: "browser:read", RequiredRole: "watcher", TimeoutMS: 60000,
		Description: "Accessibility-style snapshot of the page with element refs (e1, e2...)."}, 
		func(ctx *arp.Ctx, a SnapshotArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "snapshot", withCtx(map[string]any{"depth": a.Depth, "boxes": a.Boxes}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "find", Effect: "read", RequiredScope: "browser:read", RequiredRole: "watcher", TimeoutMS: 60000,
		Description: "Find elements whose name/text matches (regex optional)."},
		func(ctx *arp.Ctx, a FindArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "find", withCtx(map[string]any{"text": a.Text, "regex": a.Regex}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "console-messages", Effect: "read", RequiredScope: "browser:read", RequiredRole: "watcher", TimeoutMS: 30000,
		Description: "Console messages collected from pages in this context."},
		func(ctx *arp.Ctx, a ConsoleArgs) (any, *arp.Error) {
			args := map[string]any{"level": a.Level}
			if a.All != nil {
				args["all"] = *a.All
			}
			res, e := s.call(ctx.Cancel, ctx.Resource, "console-messages", withCtx(args, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "network-requests", Effect: "read", RequiredScope: "browser:read", RequiredRole: "watcher", TimeoutMS: 60000,
		Description: "List network requests (static: include static assets; filter: regex on URL)."},
		func(ctx *arp.Ctx, a NetReqsArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "network-requests", withCtx(map[string]any{"static": a.Static, "filter": a.Filter}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "network-request", Effect: "read", RequiredScope: "browser:read", RequiredRole: "watcher", TimeoutMS: 60000,
		Description: "Details for one network request by index (summary|headers|body)."},
		func(ctx *arp.Ctx, a NetReqArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "network-request", withCtx(map[string]any{"index": a.Index, "part": a.Part}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "storage-state", Effect: "read", RequiredScope: "browser:read", RequiredRole: "watcher", TimeoutMS: 30000,
		Description: "Cookies + localStorage of this browser context."},
		func(ctx *arp.Ctx, a StorageStateArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "storage-state", withCtx(nil, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})

	// ---- navigation ----
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "navigate", Effect: "write", RequiredScope: "browser:write", RequiredRole: "developer", TimeoutMS: 120000,
		Description: "Navigate the active page to a URL. UI card shows the resulting page.",
		UI: &arp.UI{Card: "browser/page-card", Height: 200}},
		func(ctx *arp.Ctx, a NavigateArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "navigate", withCtx(map[string]any{"url": a.URL, "timeout": a.Timeout}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "navigate-back", Effect: "write", RequiredScope: "browser:write", RequiredRole: "developer", TimeoutMS: 60000,
		Description: "Go back in browser history."},
		func(ctx *arp.Ctx, a BackArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "navigate-back", withCtx(nil, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "wait-for", Effect: "write", RequiredScope: "browser:write", RequiredRole: "developer", TimeoutMS: 180000,
		Description: "Wait for text to appear/disappear, or a number of seconds."},
		func(ctx *arp.Ctx, a WaitForArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "wait-for", withCtx(map[string]any{"time": a.Time, "text": a.Text, "textGone": a.TextGone}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "resize", Effect: "write", RequiredScope: "browser:write", RequiredRole: "developer", TimeoutMS: 30000,
		Description: "Set the viewport size."},
		func(ctx *arp.Ctx, a ResizeArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "resize", withCtx(map[string]any{"width": a.Width, "height": a.Height}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "tabs", Effect: "write", RequiredScope: "browser:write", RequiredRole: "developer", TimeoutMS: 60000,
		Description: "Manage tabs: list, new (optionally with url), select (index), close (index)."},
		func(ctx *arp.Ctx, a TabsArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "tabs", withCtx(map[string]any{"action": a.Action, "index": a.Index, "url": a.URL}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})

	// ---- interaction ----
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "click", Effect: "write", RequiredScope: "browser:write", RequiredRole: "developer", TimeoutMS: 60000,
		Description: "Click an element (snapshot ref e12 or a Playwright selector).",
		UI: &arp.UI{Card: "browser/action-card", Height: 140}},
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
			res, e := s.call(ctx.Cancel, ctx.Resource, "click", args)
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "type", Effect: "write", RequiredScope: "browser:write", RequiredRole: "developer", TimeoutMS: 60000,
		Description: "Fill an input (ref or selector) and optionally submit (Enter).",
		UI: &arp.UI{Card: "browser/action-card", Height: 140}},
		func(ctx *arp.Ctx, a TypeArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "type", withCtx(map[string]any{"target": a.Target, "text": a.Text, "submit": a.Submit, "slowly": a.Slowly}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "hover", Effect: "write", RequiredScope: "browser:write", RequiredRole: "developer", TimeoutMS: 60000,
		Description: "Hover an element."},
		func(ctx *arp.Ctx, a HoverArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "hover", withCtx(map[string]any{"target": a.Target}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "select-option", Effect: "write", RequiredScope: "browser:write", RequiredRole: "developer", TimeoutMS: 60000,
		Description: "Select option(s) in a <select>."},
		func(ctx *arp.Ctx, a SelectArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "select-option", withCtx(map[string]any{"target": a.Target, "values": a.Values}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "press-key", Effect: "write", RequiredScope: "browser:write", RequiredRole: "developer", TimeoutMS: 30000,
		Description: "Press a keyboard key (e.g. Enter, Tab, Control+a)."},
		func(ctx *arp.Ctx, a KeyArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "press-key", withCtx(map[string]any{"key": a.Key}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "drag", Effect: "write", RequiredScope: "browser:write", RequiredRole: "developer", TimeoutMS: 60000,
		Description: "Drag from startTarget to endTarget."},
		func(ctx *arp.Ctx, a DragArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "drag", withCtx(map[string]any{"startTarget": a.StartTarget, "endTarget": a.EndTarget}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "fill-form", Effect: "write", RequiredScope: "browser:write", RequiredRole: "developer", TimeoutMS: 60000,
		Description: "Fill several fields at once."},
		func(ctx *arp.Ctx, a FillFormArgs) (any, *arp.Error) {
			fields := make([]any, 0, len(a.Fields))
			for _, f := range a.Fields {
				fields = append(fields, map[string]any{"name": f.Name, "target": f.Target, "type": f.Type, "value": f.Value})
			}
			res, e := s.call(ctx.Cancel, ctx.Resource, "fill-form", withCtx(map[string]any{"fields": fields}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "handle-dialog", Effect: "write", RequiredScope: "browser:write", RequiredRole: "developer", TimeoutMS: 30000,
		Description: "Accept or dismiss the next dialog (promptText for prompts)."},
		func(ctx *arp.Ctx, a DialogArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "handle-dialog", withCtx(map[string]any{"accept": a.Accept, "promptText": a.PromptText}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "evaluate", Effect: "write", RequiredScope: "browser:write", RequiredRole: "developer", TimeoutMS: 60000,
		Description: "Run a JS function expression in the page and return its result."},
		func(ctx *arp.Ctx, a EvaluateArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "evaluate", withCtx(map[string]any{"function": a.Function}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "run-code", Effect: "write", RequiredScope: "browser:write", RequiredRole: "developer", TimeoutMS: 120000,
		Description: "Escape hatch: run a Playwright JS snippet with `page` and `context` in scope (replaces browser-run-code-unsafe)."},
		func(ctx *arp.Ctx, a RunCodeArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "run-code", withCtx(map[string]any{"code": a.Code}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})

	// ---- files ----
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "take-screenshot", Effect: "write", RequiredScope: "browser:write", RequiredRole: "developer", TimeoutMS: 120000,
		Description: "Capture a screenshot (page or element); stored in the public file service and returned as file_code/file:<code>.",
		UI: &arp.UI{Card: "browser/screenshot-card", Height: 220}},
		func(ctx *arp.Ctx, a ScreenshotArgs) (any, *arp.Error) {
			res, e := s.call(ctx.Cancel, ctx.Resource, "take-screenshot", withCtx(map[string]any{"target": a.Target, "type": a.Type, "fullPage": a.FullPage}, a.ContextID))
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
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "pdf-save", Effect: "write", RequiredScope: "browser:write", RequiredRole: "developer", TimeoutMS: 120000,
		Description: "Save the page as PDF; stored in the public file service and returned as file_code/file:<code>.",
		UI: &arp.UI{Card: "browser/file-card", Height: 120}},
		func(ctx *arp.Ctx, a PDFArgs) (any, *arp.Error) {
			args := map[string]any{"format": a.Format, "landscape": a.Landscape}
			if a.PrintBackground != nil {
				args["printBackground"] = *a.PrintBackground
			}
			res, e := s.call(ctx.Cancel, ctx.Resource, "pdf-save", withCtx(args, a.ContextID))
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
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "file-upload", Effect: "write", RequiredScope: "browser:write", RequiredRole: "developer", TimeoutMS: 60000,
		Description: "Upload files given by file codes into the page's <input type=file>. (Sidecar receives names; codes are resolved through the file service.)"},
		func(ctx *arp.Ctx, a FileUploadArgs) (any, *arp.Error) {
			// The sidecar's setInputFiles needs local files; for a remote/CDP browser
			// we send {name, base64} entries and the sidecar writes temp files.
			files := make([]map[string]any, 0, len(a.Codes))
			for _, code := range a.Codes {
				data, mt, err := s.downloadFileBytes(ctx.Cancel, code)
				if err != nil {
					return nil, arp.NewError(arp.ErrNotFound, err.Error(), map[string]any{"file_code": code})
				}
				ext := filepathExt(mt)
				files = append(files, map[string]any{"name": code + ext, "base64": base64.StdEncoding.EncodeToString(data), "mime": mt})
			}
			res, e := s.call(ctx.Cancel, ctx.Resource, "file-upload", withCtx(map[string]any{"files": files}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "drop", Effect: "write", RequiredScope: "browser:write", RequiredRole: "developer", TimeoutMS: 60000,
		Description: "Drop files (by file code) onto an element."},
		func(ctx *arp.Ctx, a DropArgs) (any, *arp.Error) {
			paths := make([]map[string]any, 0, len(a.Codes))
			for _, code := range a.Codes {
				data, mt, err := s.downloadFileBytes(ctx.Cancel, code)
				if err != nil {
					return nil, arp.NewError(arp.ErrNotFound, err.Error(), map[string]any{"file_code": code})
				}
				paths = append(paths, map[string]any{"name": code + filepathExt(mt), "base64": base64.StdEncoding.EncodeToString(data)})
			}
			res, e := s.call(ctx.Cancel, ctx.Resource, "drop", withCtx(map[string]any{"target": a.Target, "paths": paths}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})
	arp.TypedMethod(svc, BrowserType, arp.Method{MethodID: "set-storage-state", Effect: "write", RequiredScope: "browser:write", RequiredRole: "developer", TimeoutMS: 60000,
		Description: "Load cookies/localStorage from a JSON file (file code previously saved by storage_state)."},
		func(ctx *arp.Ctx, a SetStorageArgs) (any, *arp.Error) {
			data, _, err := s.downloadFileBytes(ctx.Cancel, a.Code)
			if err != nil {
				return nil, arp.NewError(arp.ErrNotFound, err.Error(), map[string]any{"file_code": a.Code})
			}
			var state any
			if jsonErr := jsonUnmarshal(data, &state); jsonErr != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, "storage state is not valid JSON: "+jsonErr.Error(), nil)
			}
			res, e := s.call(ctx.Cancel, ctx.Resource, "set-storage-state", withCtx(map[string]any{"state": state}, a.ContextID))
			if e != nil {
				return nil, e
			}
			return s.result(res), nil
		})

	// provisioning: remember role for this browser resource (no agent identity)
	arp.Provision(svc, BrowserType, func(ctx *arp.Ctx, a arp.ProvisionArgs) (arp.ProvisionResult, *arp.Error) {
		return arp.ProvisionResult{OK: true, ResourceID: a.ResourceID, Details: map[string]any{"role": a.Role}}, nil
	})
	arp.Deprovision(svc, BrowserType, func(ctx *arp.Ctx, a arp.ProvisionArgs) *arp.Error {
		for _, cid := range s.clearContexts(a.ResourceID) {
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

func withCtx(args map[string]any, contextID string) map[string]any {
	if args == nil {
		args = map[string]any{}
	}
	if contextID != "" {
		args["context_id"] = contextID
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
