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
	// watcher: snapshot allowed (auto-creates a context), navigate forbidden
	if rp := call(ridW, "snapshot", map[string]any{}); !rp.OK {
		t.Fatalf("watcher snapshot failed: %+v", rp.Error)
	}
	if rp := call(ridW, "navigate", map[string]any{"url": "https://example.com/"}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrForbidden {
		t.Fatalf("watcher navigate must be forbidden: %+v", rp.Error)
	}
	// developer: navigate, click, type, screenshot (fake upload w/o file client -> data only), run_code
	if rp := call(ridD, "navigate", map[string]any{"url": "https://example.com/"}); !rp.OK {
		t.Fatalf("navigate failed: %+v", rp.Error)
	}
	if rp := call(ridD, "click", map[string]any{"target": "e1"}); !rp.OK {
		t.Fatalf("click failed: %+v", rp.Error)
	}
	if rp := call(ridD, "type", map[string]any{"target": "input[name=q]", "text": "hello", "submit": true}); !rp.OK {
		t.Fatalf("type failed: %+v", rp.Error)
	}
	if rp := call(ridD, "take_screenshot", map[string]any{"fullPage": true}); !rp.OK {
		t.Fatalf("screenshot failed: %+v", rp.Error)
	}
	// invalid args: bad navigate url / bad tabs action
	if rp := call(ridD, "navigate", map[string]any{"url": "not-a-url"}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrInvalidArgs {
		t.Fatalf("expected invalid_args for bad url: %+v", rp.Error)
	}
	if rp := call(ridD, "tabs", map[string]any{"action": "explode"}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrInvalidArgs {
		t.Fatalf("expected invalid_args for bad tabs action: %+v", rp.Error)
	}
	// close_context requires maintainer
	if rp := call(ridD, "close_context", map[string]any{}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrForbidden {
		t.Fatalf("developer close_context must be forbidden: %+v", rp.Error)
	}
	if rp := call(ridM, "close_context", map[string]any{}); !rp.OK {
		t.Fatalf("maintainer close_context failed: %+v", rp.Error)
	}
}
