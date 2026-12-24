package playwright

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/easydev-org/easy-agent-core/arp"
)

// Single role ("user"): everyone granted the browser resource can call every
// method and watch every events. Tests cover context lifecycle, validation, watch.
func TestSingleRoleFlowAndWatch(t *testing.T) {
	be := NewFake()
	svc := New(Options{Backend: be, IdleTimeout: -1})
	rs := arp.NewMemoryRoleStore()
	rid := BrowserType + "/sess"
	rs.Set(BrowserType, rid, "user")
	srv := arp.NewLocalServer(svc.ARP(), arp.Options{RoleStore: rs}, nil)
	n := 0
	call := func(method string, args any) arp.ResultPayload {
		raw, _ := json.Marshal(args)
		n++
		id := fmt.Sprintf("c_%s_%d", method, n)
		return srv.Dispatch(arp.Caller{}, id, BrowserType, rid, method, raw, id, 5000)
	}

	// no context yet: snapshot conflicts
	if rp := call("page-snapshot", map[string]any{}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrConflict {
		t.Fatalf("snapshot without context should conflict: %+v", rp.Error)
	}
	// create two user contexts
	out1 := call("browsing-context-create", map[string]any{})
	if !out1.OK {
		t.Fatalf("create failed: %+v", out1.Error)
	}
	var r1 map[string]any
	_ = json.Unmarshal(out1.Result, &r1)
	c1, _ := r1["user_context"].(string)
	out2 := call("browsing-context-create", map[string]any{})
	var r2 map[string]any
	_ = json.Unmarshal(out2.Result, &r2)
	c2, _ := r2["user_context"].(string)
	if c1 == "" || c2 == "" || c1 == c2 {
		t.Fatalf("expected two distinct contexts, got %q %q", c1, c2)
	}
	// ambiguous without user_context
	if rp := call("browsing-context-navigate", map[string]any{"url": "https://example.com/"}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrConflict {
		t.Fatalf("ambiguous context should conflict: %+v", rp.Error)
	}
	// navigate/snapshot/click/type/screenshot with explicit context
	if rp := call("browsing-context-navigate", map[string]any{"url": "https://example.com/", "user_context": c1}); !rp.OK {
		t.Fatalf("navigate failed: %+v", rp.Error)
	}
	if rp := call("page-snapshot", map[string]any{"user_context": c1}); !rp.OK {
		t.Fatalf("snapshot failed: %+v", rp.Error)
	}
	if rp := call("input-click", map[string]any{"target": "e1", "user_context": c1}); !rp.OK {
		t.Fatalf("click failed: %+v", rp.Error)
	}
	if rp := call("input-type", map[string]any{"target": "input[name=q]", "text": "hello", "submit": true, "user_context": c1}); !rp.OK {
		t.Fatalf("type failed: %+v", rp.Error)
	}
	if rp := call("browsing-context-capture-screenshot", map[string]any{"fullPage": true, "user_context": c1}); !rp.OK {
		t.Fatalf("screenshot failed: %+v", rp.Error)
	}
	// validation
	if rp := call("browsing-context-navigate", map[string]any{"url": "not-a-url", "user_context": c1}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrInvalidArgs {
		t.Fatalf("bad url should be invalid_args: %+v", rp.Error)
	}
	if rp := call("browsing-context-tabs", map[string]any{"action": "explode", "user_context": c1}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrInvalidArgs {
		t.Fatalf("bad tabs action should be invalid_args: %+v", rp.Error)
	}
	_ = c2
	// foreign context rejected
	if rp := call("page-snapshot", map[string]any{"user_context": "ctx_other"}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrForbidden {
		t.Fatalf("foreign context should be forbidden: %+v", rp.Error)
	}
	// close one, then single remaining context works without user_context
	if rp := call("browsing-context-close", map[string]any{"user_context": c2}); !rp.OK {
		t.Fatalf("close c2 failed: %+v", rp.Error)
	}
	if rp := call("page-snapshot", map[string]any{}); !rp.OK {
		t.Fatalf("snapshot with single context failed: %+v", rp.Error)
	}
	// watch: all events allowed for the single role
	if rp := call("watch-add", map[string]any{"events": []string{"console-entry", "network-request", "network-response", "user-prompt-opened", "navigation-started", "loaded", "context-closed"}}); !rp.OK {
		t.Fatalf("watch-add failed: %+v", rp.Error)
	}
	if rp := call("watch-list", map[string]any{}); !rp.OK {
		t.Fatalf("watch-list failed: %+v", rp.Error)
	}
	if rp := call("watch-add", map[string]any{"events": []string{"bogus"}}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrInvalidArgs {
		t.Fatalf("unknown event should be invalid_args: %+v", rp.Error)
	}
	if rp := call("watch-remove", map[string]any{"events": []string{"console-entry"}}); !rp.OK {
		t.Fatalf("watch-remove failed: %+v", rp.Error)
	}
	if rp := call("browsing-context-close", map[string]any{"all": true}); !rp.OK {
		t.Fatalf("close all failed: %+v", rp.Error)
	}
}
