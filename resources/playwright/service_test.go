package playwright

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/easydev-org/easy-agent-core/arp"
)

func TestRolesValidationAndFlow(t *testing.T) {
	be := NewFake()
	svc := New(Options{Backend: be, IdleTimeout: -1})
	rs := arp.NewMemoryRoleStore()
	ridW := BrowserType + "/sess#w"
	ridD := BrowserType + "/sess#d"
	ridM := BrowserType + "/sess#m"
	rs.Set(BrowserType, ridW, "watcher")
	rs.Set(BrowserType, ridD, "developer")
	rs.Set(BrowserType, ridM, "maintainer")
	srv := arp.NewLocalServer(svc.ARP(), arp.Options{RoleStore: rs}, nil)
	n := 0
	call := func(rid, method string, args any) arp.ResultPayload {
		raw, _ := json.Marshal(args)
		n++
		id := fmt.Sprintf("c_%s_%s_%d", rid, method, n)
		return srv.Dispatch(arp.Caller{}, id, BrowserType, rid, method, raw, id, 5000)
	}
	_ = call
	// no context yet: snapshot reports conflict (call create_context first)
	if rp := call(ridW, "page-snapshot", map[string]any{}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrConflict {
		t.Fatalf("snapshot without context should conflict: %+v", rp.Error)
	}
	// developer creates TWO contexts under the same browser resource (allowed)
	out1 := call(ridD, "browsing-context-create", map[string]any{})
	if !out1.OK {
		t.Fatalf("create_context failed: %+v", out1.Error)
	}
	var r1 map[string]any
	_ = json.Unmarshal(out1.Result, &r1)
	c1, _ := r1["user_context"].(string)
	out2 := call(ridD, "browsing-context-create", map[string]any{})
	var r2 map[string]any
	_ = json.Unmarshal(out2.Result, &r2)
	c2, _ := r2["user_context"].(string)
	if c1 == "" || c2 == "" || c1 == c2 {
		t.Fatalf("expected two distinct contexts, got %q %q", c1, c2)
	}
	// now with 2 contexts, a call without user_context must ask for one
	if rp := call(ridD, "browsing-context-navigate", map[string]any{"url": "https://example.com/"}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrConflict {
		t.Fatalf("ambiguous context should conflict: %+v", rp.Error)
	}
	// watcher has no context of its own -> conflict; developer is >= watcher so snapshot passes
	if rp := call(ridW, "page-snapshot", map[string]any{}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrConflict {
		t.Fatalf("watcher snapshot without own context should conflict: %+v", rp.Error)
	}
	if rp := call(ridD, "page-snapshot", map[string]any{"user_context": c1}); !rp.OK {
		t.Fatalf("developer snapshot (watcher-level method) failed: %+v", rp.Error)
	}
	if rp := call(ridW, "browsing-context-navigate", map[string]any{"url": "https://example.com/", "user_context": c1}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrForbidden {
		t.Fatalf("watcher navigate must be forbidden: %+v", rp.Error)
	}
	// developer: navigate, click, type, screenshot (fake upload w/o file client -> data only), run_code
	if rp := call(ridD, "browsing-context-navigate", map[string]any{"url": "https://example.com/", "user_context": c1}); !rp.OK {
		t.Fatalf("navigate failed: %+v", rp.Error)
	}
	// close_context scopes to the resource that owns the context: ridM owns its
	// own context (and can close it); ridD's c1/c2 belong to ridD (developer
	// cannot close them; a maintainer binding is a separate resource_id).
	if rp := call(ridM, "browsing-context-create", map[string]any{}); !rp.OK {
		t.Fatalf("maintainer create_context failed: %+v", rp.Error)
	}
	var rm map[string]any
	_ = json.Unmarshal(call(ridM, "browsing-context-list", map[string]any{}).Result, &rm)
	cs, _ := rm["user_contexts"].([]any)
	if len(cs) != 1 {
		t.Fatalf("maintainer should own exactly 1 context, got %v", rm["user_contexts"])
	}
	mctx, _ := cs[0].(string)
	if rp := call(ridM, "browsing-context-close", map[string]any{"user_context": mctx}); !rp.OK {
		t.Fatalf("maintainer close own context failed: %+v", rp.Error)
	}
	// foreign context id is rejected for snapshot
	if rp := call(ridM, "page-snapshot", map[string]any{"user_context": c1}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrForbidden {
		t.Fatalf("foreign context should be forbidden: %+v", rp.Error)
	}
	if rp := call(ridD, "input-click", map[string]any{"target": "e1", "user_context": c1}); !rp.OK {
		t.Fatalf("click failed: %+v", rp.Error)
	}
	if rp := call(ridD, "input-type", map[string]any{"target": "input[name=q]", "text": "hello", "submit": true, "user_context": c1}); !rp.OK {
		t.Fatalf("type failed: %+v", rp.Error)
	}
	if rp := call(ridD, "browsing-context-capture-screenshot", map[string]any{"fullPage": true, "user_context": c1}); !rp.OK {
		t.Fatalf("screenshot failed: %+v", rp.Error)
	}
	// invalid args: bad navigate url / bad tabs action
	if rp := call(ridD, "browsing-context-navigate", map[string]any{"url": "not-a-url", "user_context": c1}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrInvalidArgs {
		t.Fatalf("expected invalid_args for bad url: %+v", rp.Error)
	}
	if rp := call(ridD, "browsing-context-tabs", map[string]any{"action": "explode", "user_context": c1}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrInvalidArgs {
		t.Fatalf("expected invalid_args for bad tabs action: %+v", rp.Error)
	}
	// close_context requires maintainer
	if rp := call(ridD, "browsing-context-close", map[string]any{"user_context": c1}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrForbidden {
		t.Fatalf("developer close_context must be forbidden: %+v", rp.Error)
	}
	// developer can't close its own contexts (maintainer role required on the same resource)
	if rp := call(ridD, "browsing-context-close", map[string]any{"user_context": c1}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrForbidden {
		t.Fatalf("developer close must be forbidden: %+v", rp.Error)
	}
}
