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
	accts := arp.NewMemoryAccountStore()
	acct := "acc-test"
	rid := BrowserType + "/sess"
	accts.PutAccount(acct)
	_ = accts.PutResource(acct, arp.ResourceBinding{ResourceType: BrowserType, ResourceID: rid, Role: "user"})
	srv := arp.NewLocalServer(svc.ARP(), arp.Options{AccountStore: accts}, nil)
	n := 0
	call := func(method string, args any) arp.ResultPayload {
		raw, _ := json.Marshal(args)
		n++
		id := fmt.Sprintf("c_%s_%d", method, n)
		return srv.DispatchAccount(arp.Caller{}, id, acct, BrowserType, rid, method, raw, id, 5000)
	}

	// no context yet: snapshot conflicts
	if rp := call("snapshot", map[string]any{}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrConflict {
		t.Fatalf("snapshot without context should conflict: %+v", rp.Error)
	}
	// create two user contexts
	out1 := call("create-context", map[string]any{})
	if !out1.OK {
		t.Fatalf("create failed: %+v", out1.Error)
	}
	var r1 map[string]any
	_ = json.Unmarshal(out1.Result, &r1)
	c1, _ := r1["context_id"].(string)
	out2 := call("create-context", map[string]any{})
	var r2 map[string]any
	_ = json.Unmarshal(out2.Result, &r2)
	c2, _ := r2["context_id"].(string)
	if c1 == "" || c2 == "" || c1 == c2 {
		t.Fatalf("expected two distinct contexts, got %q %q", c1, c2)
	}
	// ambiguous without context_id
	if rp := call("navigate", map[string]any{"url": "https://example.com/"}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrConflict {
		t.Fatalf("ambiguous context should conflict: %+v", rp.Error)
	}
	// navigate/snapshot/click/type/screenshot with explicit context
	if rp := call("navigate", map[string]any{"url": "https://example.com/", "context_id": c1}); !rp.OK {
		t.Fatalf("navigate failed: %+v", rp.Error)
	}
	if rp := call("snapshot", map[string]any{"context_id": c1}); !rp.OK {
		t.Fatalf("snapshot failed: %+v", rp.Error)
	}
	if rp := call("click", map[string]any{"target": "e1", "context_id": c1}); !rp.OK {
		t.Fatalf("click failed: %+v", rp.Error)
	}
	if rp := call("type", map[string]any{"target": "input[name=q]", "text": "hello", "submit": true, "context_id": c1}); !rp.OK {
		t.Fatalf("type failed: %+v", rp.Error)
	}
	if rp := call("take-screenshot", map[string]any{"fullPage": true, "context_id": c1}); !rp.OK {
		t.Fatalf("screenshot failed: %+v", rp.Error)
	}
	// validation
	if rp := call("navigate", map[string]any{"url": "not-a-url", "context_id": c1}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrInvalidArgs {
		t.Fatalf("bad url should be invalid_args: %+v", rp.Error)
	}
	if rp := call("tabs", map[string]any{"action": "explode", "context_id": c1}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrInvalidArgs {
		t.Fatalf("bad tabs action should be invalid_args: %+v", rp.Error)
	}
	_ = c2
	// foreign context rejected
	if rp := call("snapshot", map[string]any{"context_id": "ctx_other"}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrForbidden {
		t.Fatalf("foreign context should be forbidden: %+v", rp.Error)
	}
	// close one, then single remaining context works without context_id
	if rp := call("close-context", map[string]any{"context_id": c2}); !rp.OK {
		t.Fatalf("close c2 failed: %+v", rp.Error)
	}
	if rp := call("snapshot", map[string]any{}); !rp.OK {
		t.Fatalf("snapshot with single context failed: %+v", rp.Error)
	}
	// watch: all events allowed for the single role
	if rp := call("watch-add", map[string]any{"events": []string{"console-entry", "network-request", "network-response", "user-prompt-opened", "navigation-started", "loaded", "context-closed", "script-result"}}); !rp.OK {
		t.Fatalf("watch-add failed: %+v", rp.Error)
	}
	// evaluate/run-code are async: accepted + job_id, result via job-result or script-result event
	evOut := call("evaluate", map[string]any{"function": "() => 42", "context_id": c1})
	if !evOut.OK {
		t.Fatalf("evaluate failed: %+v", evOut.Error)
	}
	var evRes map[string]any
	_ = json.Unmarshal(evOut.Result, &evRes)
	if evRes["data"] == nil {
		t.Fatalf("evaluate should return accepted job data: %s", string(evOut.Result))
	}
	if rp := call("job-result", map[string]any{"job_id": "job_1", "context_id": c1}); !rp.OK {
		t.Fatalf("job-result failed: %+v", rp.Error)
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
	if rp := call("close-context", map[string]any{"all": true}); !rp.OK {
		t.Fatalf("close all failed: %+v", rp.Error)
	}
}

func TestFFFirefoxLabel(t *testing.T) {
	// placeholder to keep test file compiling; browser tests run in the pod
	_ = NewFake
}

// Account model: the account holds the browser resource with role user; an
// account without the resource (or an unknown account) is forbidden.
func TestAccountModelBrowserAccess(t *testing.T) {
	accts := arp.NewMemoryAccountStore()
	svc := New(Options{Backend: NewFake(), IdleTimeout: -1})
	rid := BrowserType + "/sess-acc"
	srv := arp.NewLocalServer(svc.ARP(), arp.Options{AccountStore: accts}, nil)
	res := srv.DispatchProvision(arp.ProvisionArgs{RequestID: "p1", ResourceType: BrowserType, ResourceID: rid, Role: "user"})
	if !res.OK || res.AccountID == "" {
		t.Fatalf("provision: %+v", res)
	}
	call := func(acct, cid, method string, args any) arp.ResultPayload {
		raw, _ := json.Marshal(args)
		return srv.DispatchAccount(arp.Caller{}, cid, acct, BrowserType, rid, method, raw, cid, 5000)
	}
	if rp := call(res.AccountID, "a1", "create-context", map[string]any{}); !rp.OK {
		t.Fatalf("account invoke: %+v", rp.Error)
	}
	if rp := call("acc-nope", "a2", "create-context", map[string]any{}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrForbidden {
		t.Fatalf("unknown account should be forbidden: %+v", rp)
	}
	// a second account for another resource id cannot use this browser resource
	res2 := srv.DispatchProvision(arp.ProvisionArgs{RequestID: "p2", ResourceType: BrowserType, ResourceID: BrowserType + "/other", Role: "user"})
	if !res2.OK {
		t.Fatalf("provision other: %+v", res2)
	}
	if rp := call(res2.AccountID, "a3", "create-context", map[string]any{}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrForbidden {
		t.Fatalf("account not holding this resource should be forbidden: %+v", rp)
	}
	// deprovision removes the resource from the account
	srv.DispatchDeprovision(arp.ProvisionArgs{AccountID: res.AccountID, ResourceType: BrowserType, ResourceID: rid})
	if rp := call(res.AccountID, "a4", "create-context", map[string]any{}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrForbidden {
		t.Fatalf("deprovisioned resource should be forbidden: %+v", rp)
	}
}
