package playwright

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Tool implements the Backend+EventSource interface over the in-process BiDi
// browser: the same tool names/arguments/results as the old Node sidecar.
func (b *Browser) Tool(ctx context.Context, tool string, args map[string]any) (SidecarResult, error) {
	if args == nil {
		args = map[string]any{}
	}
	lang, _ := args["lang"].(string)
	if uc, ok := args["user_context"].(string); ok && uc != "" {
		if _, has := args["context_id"]; !has {
			args["context_id"] = uc
		}
		delete(args, "user_context")
	}
	res, err := b.doTool(ctx, tool, args)
	if err != nil {
		return SidecarResult{Content: localizeContent(lang, err.Error()), Error: err.Error()}, err
	}
	res.OK = true
	res.Content = localizeContent(lang, res.Content)
	return res, nil
}

func (b *Browser) doTool(ctx context.Context, tool string, args map[string]any) (SidecarResult, error) {
	c, err := b.ensureStarted(ctx)
	if err != nil {
		return SidecarResult{}, err
	}
	switch tool {
	case "create-context":
		return b.tCreateContext(ctx, c, args)
	case "close-context":
		return b.tCloseContext(ctx, c, args)
	case "navigate":
		return b.tNavigate(ctx, c, args)
	case "navigate-back":
		return b.tNavigateBack(ctx, c, args)
	case "snapshot":
		return b.tSnapshot(ctx, c, args)
	case "find":
		return b.tFind(ctx, c, args)
	case "wait-for":
		return b.tWaitFor(ctx, c, args)
	case "resize":
		return b.tResize(ctx, c, args)
	case "tabs":
		return b.tTabs(ctx, c, args)
	case "click":
		return b.tClick(ctx, c, args)
	case "type":
		return b.tType(ctx, c, args)
	case "hover":
		return b.tHover(ctx, c, args)
	case "select-option":
		return b.tSelectOption(ctx, c, args)
	case "press-key":
		return b.tPressKey(ctx, c, args)
	case "drag":
		return b.tDrag(ctx, c, args)
	case "fill-form":
		return b.tFillForm(ctx, c, args)
	case "handle-dialog":
		return b.tHandleDialog(ctx, c, args)
	case "evaluate":
		return b.tSubmitScript(ctx, c, "evaluate", args, b.evalScript)
	case "run-code":
		return b.tSubmitScript(ctx, c, "run-code", args, b.runCodeScript)
	case "job-result":
		return b.tJobResult(args)
	case "console-messages":
		return b.tConsoleMessages(args)
	case "network-requests":
		return b.tNetworkRequests(args)
	case "network-request":
		return b.tNetworkRequest(args)
	case "take-screenshot":
		return b.tTakeScreenshot(ctx, c, args)
	case "pdf-save":
		return b.tPDFSave(ctx, c, args)
	case "file-upload":
		return b.tFileUpload(ctx, c, args)
	case "drop":
		return b.tDrop(ctx, c, args)
	case "storage-state":
		return b.tStorageState(ctx, c, args)
	case "set-storage-state":
		return b.tSetStorageState(ctx, c, args)
	}
	return SidecarResult{}, fmt.Errorf("unknown tool %s", tool)
}

func (b *Browser) tCreateContext(ctx context.Context, c *bidiClient, args map[string]any) (SidecarResult, error) {
	raw, err := c.send(ctx, "browser.createUserContext", map[string]any{})
	if err != nil {
		return SidecarResult{}, err
	}
	var uc struct {
		UserContext string `json:"userContext"`
	}
	if err := json.Unmarshal(raw, &uc); err != nil || uc.UserContext == "" {
		return SidecarResult{}, fmt.Errorf("createUserContext: %v", err)
	}
	tabRaw, err := c.send(ctx, "browsingContext.create", map[string]any{"type": "tab", "userContext": uc.UserContext})
	if err != nil {
		return SidecarResult{}, err
	}
	var tab struct {
		Context string `json:"context"`
	}
	_ = json.Unmarshal(tabRaw, &tab)
	id := b.newContextID()
	s := &browserSession{ID: id, UserContext: uc.UserContext, Tabs: []string{tab.Context}, Active: tab.Context, LastUsed: time.Now()}
	b.mu.Lock()
	b.sessions[id] = s
	b.mu.Unlock()
	if w, ok := args["width"].(float64); ok {
		if h, ok2 := args["height"].(float64); ok2 && w > 0 && h > 0 {
			_, _ = c.send(ctx, "browsingContext.setViewport", map[string]any{"context": tab.Context, "viewport": map[string]any{"width": int(w), "height": int(h)}})
		}
	}
	return SidecarResult{Content: "browser context created: " + id, Data: map[string]any{"context_id": id}}, nil
}

func (b *Browser) tCloseContext(ctx context.Context, c *bidiClient, args map[string]any) (SidecarResult, error) {
	if all, _ := args["all"].(bool); all || args["context_id"] == nil || args["context_id"] == "" {
		b.mu.Lock()
		ids := make([]string, 0, len(b.sessions))
		for id := range b.sessions {
			ids = append(ids, id)
		}
		b.mu.Unlock()
		for _, id := range ids {
			b.closeSession(ctx, id)
		}
		return SidecarResult{Content: "all browser contexts closed", Data: map[string]any{"closed": "all"}}, nil
	}
	id, _ := args["context_id"].(string)
	if b.closeSession(ctx, id) {
		return SidecarResult{Content: "browser context closed: " + id, Data: map[string]any{"closed": id, "ok": true}}, nil
	}
	return SidecarResult{Content: "unknown context_id: " + id, Data: map[string]any{"closed": id, "ok": false}}, nil
}

func (b *Browser) contextTab(args map[string]any) (*browserSession, string, error) {
	id, _ := args["context_id"].(string)
	s, err := b.getSession(id)
	if err != nil {
		return nil, "", err
	}
	tab, err := tabOf(s)
	if err != nil {
		return nil, "", err
	}
	return s, tab, nil
}

func (b *Browser) pageURL(ctx context.Context, c *bidiClient, tab string) string {
	v, err := b.evalIn(ctx, c, tab, "function(){ return location.href }", nil)
	if err != nil {
		return ""
	}
	s, _ := v.(string)
	return s
}

func (b *Browser) tNavigate(ctx context.Context, c *bidiClient, args map[string]any) (SidecarResult, error) {
	_, tab, err := b.contextTab(args)
	if err != nil {
		return SidecarResult{}, err
	}
	url, _ := args["url"].(string)
	params := map[string]any{"context": tab, "url": url, "wait": "complete"}
	if _, err := c.send(ctx, "browsingContext.navigate", params); err != nil {
		return SidecarResult{}, err
	}
	u := b.pageURL(ctx, c, tab)
	title, _ := b.evalIn(ctx, c, tab, "function(){ return document.title }", nil)
	return SidecarResult{Content: "navigated to " + u, Data: map[string]any{"url": u, "title": title}}, nil
}

func (b *Browser) tNavigateBack(ctx context.Context, c *bidiClient, args map[string]any) (SidecarResult, error) {
	_, tab, err := b.contextTab(args)
	if err != nil {
		return SidecarResult{}, err
	}
	if _, err := c.send(ctx, "browsingContext.traverseHistory", map[string]any{"context": tab, "delta": -1}); err != nil {
		return SidecarResult{}, err
	}
	time.Sleep(300 * time.Millisecond)
	u := b.pageURL(ctx, c, tab)
	return SidecarResult{Content: "back to " + u, Data: map[string]any{"url": u}}, nil
}

const snapshotJS = `function(maxDepth) {
  const out = []; let n = 0;
  const roleOf = (el) => el.getAttribute('role') || (el.tagName==='A'?'link':el.tagName==='BUTTON'?'button':el.tagName==='INPUT'?(el.type==='checkbox'?'checkbox':el.type==='radio'?'radio':el.type==='submit'?'button':'textbox'):el.tagName==='TEXTAREA'?'textbox':el.tagName==='SELECT'?'combobox':el.tagName==='H1'||el.tagName==='H2'||el.tagName==='H3'||el.tagName==='H4'?'heading':el.tagName==='IMG'?'image':'generic');
  const nameOf = (el) => (el.getAttribute('aria-label') || el.getAttribute('placeholder') || (el.tagName==='INPUT' ? (el.value || '') : (el.innerText || '')) || '').trim().replace(/\s+/g,' ').slice(0,160);
  const interactive = (el) => ['A','BUTTON','INPUT','SELECT','TEXTAREA','OPTION','SUMMARY'].includes(el.tagName) || el.getAttribute('role') || el.getAttribute('onclick') || el.isContentEditable;
  const walk = (el, d, maxd) => {
    if (!el || d > maxd) return;
    const st = getComputedStyle(el); if (st.display==='none' || st.visibility==='hidden') return;
    const role = roleOf(el); const name = nameOf(el); let ref='';
    if (interactive(el)) { n++; ref='e'+n; el.setAttribute('data-ai-ref', ref); out.push({ref, role, name, tag: el.tagName.toLowerCase(), type: el.getAttribute('type')||undefined, value: 'value' in el ? el.value : undefined, href: el.getAttribute('href')||undefined, level: /^H[1-6]$/.test(el.tagName) ? Number(el.tagName[1]) : undefined}); }
    for (const ch of el.children) walk(ch, d+1, maxd);
  };
  walk(document.body, 0, maxDepth || 8);
  return JSON.stringify({url: location.href, title: document.title, elements: out});
}`

func (b *Browser) tSnapshot(ctx context.Context, c *bidiClient, args map[string]any) (SidecarResult, error) {
	_, tab, err := b.contextTab(args)
	if err != nil {
		return SidecarResult{}, err
	}
	depth := 8
	if d, ok := args["depth"].(float64); ok && d > 0 {
		depth = int(d)
	}
	v, err := b.evalIn(ctx, c, tab, snapshotJS, []any{depth})
	if err != nil {
		return SidecarResult{}, err
	}
	str, _ := v.(string)
	var snap struct {
		URL      string           `json:"url"`
		Title    string           `json:"title"`
		Elements []map[string]any `json:"elements"`
	}
	if err := json.Unmarshal([]byte(str), &snap); err != nil {
		return SidecarResult{}, err
	}
	var lines []string
	for _, e := range snap.Elements {
		line := fmt.Sprintf("%v %v %q", e["ref"], e["role"], fmt.Sprint(e["name"]))
		if lvl, ok := e["level"]; ok && lvl != nil {
			line += fmt.Sprintf(" [level=%v]", lvl)
		}
		if t, ok := e["type"]; ok && t != nil {
			line += fmt.Sprintf(" type=%v", t)
		}
		if val, ok := e["value"]; ok && val != nil && fmt.Sprint(val) != "" {
			b, _ := json.Marshal(val)
			line += fmt.Sprintf(" value=%s", b)
		}
		if h, ok := e["href"]; ok && h != nil {
			line += fmt.Sprintf(" href=%v", h)
		}
		lines = append(lines, line)
	}
	return SidecarResult{Content: fmt.Sprintf("Page: %s (%s)\n%s", snap.Title, snap.URL, strings.Join(lines, "\n")),
		Data: map[string]any{"url": snap.URL, "title": snap.Title, "elements": snap.Elements}}, nil
}

func (b *Browser) tFind(ctx context.Context, c *bidiClient, args map[string]any) (SidecarResult, error) {
	_, tab, err := b.contextTab(args)
	if err != nil {
		return SidecarResult{}, err
	}
	text, _ := args["text"].(string)
	regex, _ := args["regex"].(bool)
	reSrc := ""
	if regex {
		reSrc = text
	}
	items := []map[string]any{}
	if v, err := b.evalIn(ctx, c, tab, `function(maxDepth, text, regexSrc) {
      const found = []; const re = regexSrc ? new RegExp(regexSrc, 'i') : null;
      for (const el of document.querySelectorAll('[data-ai-ref]')) { const name=(el.innerText||el.value||el.getAttribute('aria-label')||'').trim().slice(0,160); if (re ? re.test(name) : name.toLowerCase().includes(text.toLowerCase())) found.push({ref: el.getAttribute('data-ai-ref'), role: el.getAttribute('role') || el.tagName.toLowerCase(), name}); }
      return JSON.stringify(found);
    }`, []any{8, text, reSrc}); err == nil {
		if s, ok := v.(string); ok {
			_ = json.Unmarshal([]byte(s), &items)
		}
	}
	if len(items) == 0 {
		sr, err := b.tSnapshot(ctx, c, map[string]any{"context_id": args["context_id"], "depth": 8})
		if err == nil {
			els, _ := sr.Data["elements"].([]map[string]any)
			for _, e := range els {
				name, _ := e["name"].(string)
				match := false
				if regex {
					if re, err := regexp.Compile("(?i)" + text); err == nil {
						match = re.MatchString(name)
					}
				} else {
					match = strings.Contains(strings.ToLower(name), strings.ToLower(text))
				}
				if match {
					items = append(items, e)
				}
			}
		}
	}
	var lines []string
	for _, i := range items {
		lines = append(lines, fmt.Sprintf("%v %v %q", i["ref"], i["role"], fmt.Sprint(i["name"])))
	}
	content := "no matches"
	if len(lines) > 0 {
		content = strings.Join(lines, "\n")
	}
	return SidecarResult{Content: content, Data: map[string]any{"matches": items}}, nil
}

func (b *Browser) tWaitFor(ctx context.Context, c *bidiClient, args map[string]any) (SidecarResult, error) {
	_, tab, err := b.contextTab(args)
	if err != nil {
		return SidecarResult{}, err
	}
	secs := 10.0
	if t, ok := args["time"].(float64); ok {
		secs = t
	}
	timeoutMs := int(secs * 1000)
	if text, _ := args["text"].(string); text != "" {
		v, err := b.evalIn(ctx, c, tab, `async function(t, timeout){ const start=Date.now(); while(Date.now()-start<timeout){ if((document.body?.innerText||'').includes(t)) return true; await new Promise(r=>setTimeout(r,150)); } return false }`, []any{text, timeoutMs})
		if err != nil {
			return SidecarResult{}, err
		}
		if ok, _ := v.(bool); !ok {
			return SidecarResult{}, fmt.Errorf("text did not appear: %s", text)
		}
	} else if gone, _ := args["textGone"].(string); gone != "" {
		v, err := b.evalIn(ctx, c, tab, `async function(t, timeout){ const start=Date.now(); while(Date.now()-start<timeout){ if(!(document.body?.innerText||'').includes(t)) return true; await new Promise(r=>setTimeout(r,150)); } return false }`, []any{gone, timeoutMs})
		if err != nil {
			return SidecarResult{}, err
		}
		if ok, _ := v.(bool); !ok {
			return SidecarResult{}, fmt.Errorf("text did not disappear: %s", gone)
		}
	} else {
		time.Sleep(time.Duration(timeoutMs) * time.Millisecond)
	}
	return SidecarResult{Content: "wait condition satisfied", Data: map[string]any{"ok": true}}, nil
}

func (b *Browser) tResize(ctx context.Context, c *bidiClient, args map[string]any) (SidecarResult, error) {
	_, tab, err := b.contextTab(args)
	if err != nil {
		return SidecarResult{}, err
	}
	w, _ := args["width"].(float64)
	h, _ := args["height"].(float64)
	if _, err := c.send(ctx, "browsingContext.setViewport", map[string]any{"context": tab, "viewport": map[string]any{"width": int(w), "height": int(h)}}); err != nil {
		return SidecarResult{}, err
	}
	return SidecarResult{Content: fmt.Sprintf("viewport set to %dx%d", int(w), int(h)), Data: map[string]any{"width": int(w), "height": int(h)}}, nil
}

func (b *Browser) tTabs(ctx context.Context, c *bidiClient, args map[string]any) (SidecarResult, error) {
	id, _ := args["context_id"].(string)
	s, err := b.getSession(id)
	if err != nil {
		return SidecarResult{}, err
	}
	act, _ := args["action"].(string)
	if act == "" {
		act = "list"
	}
	raw, err := c.send(ctx, "browsingContext.getTree", map[string]any{})
	if err != nil {
		return SidecarResult{}, err
	}
	var tree struct {
		Contexts []struct {
			Context     string `json:"context"`
			URL         string `json:"url"`
			UserContext string `json:"userContext"`
		} `json:"contexts"`
	}
	_ = json.Unmarshal(raw, &tree)
	type tabInfo struct{ context, url string }
	var mine []tabInfo
	for _, t := range tree.Contexts {
		if t.UserContext == s.UserContext {
			mine = append(mine, tabInfo{t.Context, t.URL})
		}
	}
	b.mu.Lock()
	s.Tabs = s.Tabs[:0]
	for _, t := range mine {
		s.Tabs = append(s.Tabs, t.context)
	}
	b.mu.Unlock()
	switch act {
	case "list":
		var lines []string
		tabs := make([]map[string]any, 0, len(mine))
		for i, t := range mine {
			lines = append(lines, fmt.Sprintf("%d: %s", i, t.url))
			tabs = append(tabs, map[string]any{"index": i, "url": t.url, "active": t.context == s.Active})
		}
		return SidecarResult{Content: strings.Join(lines, "\n"), Data: map[string]any{"tabs": tabs}}, nil
	case "new":
		tr, err := c.send(ctx, "browsingContext.create", map[string]any{"type": "tab", "userContext": s.UserContext})
		if err != nil {
			return SidecarResult{}, err
		}
		var tab struct {
			Context string `json:"context"`
		}
		_ = json.Unmarshal(tr, &tab)
		b.mu.Lock()
		s.Tabs = append(s.Tabs, tab.Context)
		s.Active = tab.Context
		b.mu.Unlock()
		if u, _ := args["url"].(string); u != "" {
			_, _ = c.send(ctx, "browsingContext.navigate", map[string]any{"context": tab.Context, "url": u, "wait": "complete"})
		}
		u := b.pageURL(ctx, c, tab.Context)
		return SidecarResult{Content: fmt.Sprintf("opened tab %d %s", len(mine), u), Data: map[string]any{"index": len(mine), "url": u}}, nil
	case "select":
		idx := 0
		if v, ok := args["index"].(float64); ok {
			idx = int(v)
		}
		if idx < 0 || idx >= len(mine) {
			return SidecarResult{}, fmt.Errorf("tab index out of range")
		}
		c2 := mine[idx].context
		b.mu.Lock()
		s.Active = c2
		b.mu.Unlock()
		_, _ = c.send(ctx, "browsingContext.activate", map[string]any{"context": c2})
		return SidecarResult{Content: fmt.Sprintf("selected tab %d: %s", idx, mine[idx].url), Data: map[string]any{"url": mine[idx].url}}, nil
	case "close":
		idx := len(mine) - 1
		if v, ok := args["index"].(float64); ok {
			idx = int(v)
		}
		if len(mine) <= 1 {
			return SidecarResult{}, fmt.Errorf("cannot close last tab")
		}
		if idx < 0 || idx >= len(mine) {
			return SidecarResult{}, fmt.Errorf("tab index out of range")
		}
		_, err := c.send(ctx, "browsingContext.close", map[string]any{"context": mine[idx].context})
		if err != nil {
			return SidecarResult{}, err
		}
		b.mu.Lock()
		nt := make([]string, 0, len(s.Tabs))
		for _, t := range s.Tabs {
			if t != mine[idx].context {
				nt = append(nt, t)
			}
		}
		s.Tabs = nt
		if len(nt) > 0 {
			s.Active = nt[len(nt)-1]
		}
		b.mu.Unlock()
		return SidecarResult{Content: fmt.Sprintf("closed tab %d", idx), Data: map[string]any{"closed": idx}}, nil
	}
	return SidecarResult{}, fmt.Errorf("unknown tabs action: %s", act)
}

func (b *Browser) pointerActions(ctx context.Context, c *bidiClient, tab string, ops []map[string]any) error {
	_, err := c.send(ctx, "input.performActions", map[string]any{"context": tab, "actions": []any{
		map[string]any{"type": "pointer", "id": "mouse", "parameters": map[string]any{"pointerType": "mouse"}, "actions": ops},
	}})
	return err
}

func (b *Browser) tClick(ctx context.Context, c *bidiClient, args map[string]any) (SidecarResult, error) {
	_, tab, err := b.contextTab(args)
	if err != nil {
		return SidecarResult{}, err
	}
	target, _ := args["target"].(string)
	el, err := b.resolveElement(ctx, c, tab, target)
	if err != nil {
		return SidecarResult{}, err
	}
	btnNum := 0
	switch args["button"] {
	case "right":
		btnNum = 2
	case "middle":
		btnNum = 1
	}
	ops := []map[string]any{{"type": "pointerMove", "x": 0, "y": 0, "origin": map[string]any{"type": "element", "element": map[string]any{"sharedId": el}}}}
	if dc, _ := args["doubleClick"].(bool); dc {
		for i := 0; i < 2; i++ {
			ops = append(ops, map[string]any{"type": "pointerDown", "button": btnNum}, map[string]any{"type": "pointerUp", "button": btnNum})
		}
	} else {
		ops = append(ops, map[string]any{"type": "pointerDown", "button": btnNum}, map[string]any{"type": "pointerUp", "button": btnNum})
	}
	if err := b.pointerActions(ctx, c, tab, ops); err != nil {
		if _, cerr := c.send(ctx, "script.callFunction", map[string]any{
			"functionDeclaration": "function(el){ el.click(); }", "target": map[string]any{"context": tab},
			"arguments": []any{map[string]any{"sharedId": el}}, "awaitPromise": true, "resultOwnership": "none",
		}); cerr != nil {
			return SidecarResult{}, err
		}
	}
	return SidecarResult{Content: "clicked " + target, Data: map[string]any{"url": b.pageURL(ctx, c, tab)}}, nil
}

func (b *Browser) tType(ctx context.Context, c *bidiClient, args map[string]any) (SidecarResult, error) {
	_, tab, err := b.contextTab(args)
	if err != nil {
		return SidecarResult{}, err
	}
	target, _ := args["target"].(string)
	el, err := b.resolveElement(ctx, c, tab, target)
	if err != nil {
		return SidecarResult{}, err
	}
	text := fmt.Sprint(args["text"])
	sh := map[string]any{"sharedId": el}
	_, _ = c.send(ctx, "script.callFunction", map[string]any{
		"functionDeclaration": "function(el){ el.focus(); if(el.select) el.select(); }", "target": map[string]any{"context": tab},
		"arguments": []any{sh}, "awaitPromise": true, "resultOwnership": "none",
	})
	if text != "" {
		_, _ = c.send(ctx, "input.performActions", map[string]any{"context": tab, "actions": []any{
			map[string]any{"type": "key", "id": "kbd", "actions": []any{
				map[string]any{"type": "keyDown", "value": text[:1]}, map[string]any{"type": "keyUp", "value": text[:1]},
			}},
		}})
	}
	if _, err := b.callFunction(ctx, c, tab, `function(el, text){ const proto = el.tagName==='TEXTAREA' ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype; const setter = Object.getOwnPropertyDescriptor(proto, 'value')?.set; const own = Object.getOwnPropertyDescriptor(el, 'value'); if (own && (!own.set || own.set === setter)) { el.value = text } else if (setter && el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement) { setter.call(el, text) } else { el.value = text } el.dispatchEvent(new Event('input', {bubbles:true})); el.dispatchEvent(new Event('change', {bubbles:true})); }`, map[string]any{"sharedId": el}, text); err != nil {
		return SidecarResult{}, err
	}
	submitted := false
	if sub, _ := args["submit"].(bool); sub {
		submitted = true
		_, _ = b.callFunction(ctx, c, tab, `function(el){ const form = el.form; if (form && form.requestSubmit) form.requestSubmit(); else el.dispatchEvent(new KeyboardEvent('keydown', {key:'Enter', bubbles:true})); }`, map[string]any{"sharedId": el})
		time.Sleep(300 * time.Millisecond)
	}
	content := "typed into " + target
	if submitted {
		content += " and submitted"
	}
	return SidecarResult{Content: content, Data: map[string]any{"url": b.pageURL(ctx, c, tab)}}, nil
}

func (b *Browser) tHover(ctx context.Context, c *bidiClient, args map[string]any) (SidecarResult, error) {
	_, tab, err := b.contextTab(args)
	if err != nil {
		return SidecarResult{}, err
	}
	target, _ := args["target"].(string)
	el, err := b.resolveElement(ctx, c, tab, target)
	if err != nil {
		return SidecarResult{}, err
	}
	if err := b.pointerActions(ctx, c, tab, []map[string]any{{"type": "pointerMove", "x": 0, "y": 0, "origin": map[string]any{"type": "element", "element": map[string]any{"sharedId": el}}}}); err != nil {
		return SidecarResult{}, err
	}
	return SidecarResult{Content: "hovered " + target, Data: map[string]any{"url": b.pageURL(ctx, c, tab)}}, nil
}

func (b *Browser) tSelectOption(ctx context.Context, c *bidiClient, args map[string]any) (SidecarResult, error) {
	_, tab, err := b.contextTab(args)
	if err != nil {
		return SidecarResult{}, err
	}
	target, _ := args["target"].(string)
	el, err := b.resolveElement(ctx, c, tab, target)
	if err != nil {
		return SidecarResult{}, err
	}
	vals := []any{}
	if vs, ok := args["values"].([]any); ok {
		vals = vs
	}
	chosen, err := b.callFunction(ctx, c, tab, `function(el, vals){ const out=[]; for (const o of el.options) { if (vals.includes(o.value) || vals.includes(o.text)) { o.selected = true; out.push(o.value); } } el.dispatchEvent(new Event('change', {bubbles:true})); return out; }`, map[string]any{"sharedId": el}, vals)
	if err != nil {
		return SidecarResult{}, err
	}
	if chosen == nil {
		chosen = vals
	}
	return SidecarResult{Content: fmt.Sprintf("selected %s", mustJSON(chosen)), Data: map[string]any{"selected": chosen}}, nil
}

func (b *Browser) tPressKey(ctx context.Context, c *bidiClient, args map[string]any) (SidecarResult, error) {
	_, tab, err := b.contextTab(args)
	if err != nil {
		return SidecarResult{}, err
	}
	key, _ := args["key"].(string)
	parts := strings.Split(key, "+")
	modMap := map[string]string{"ctrl": "\uE009", "control": "\uE009", "alt": "\uE00A", "shift": "\uE008", "meta": "\uE03D"}
	var mods []string
	for _, m := range parts[:len(parts)-1] {
		if v, ok := modMap[strings.ToLower(m)]; ok {
			mods = append(mods, v)
		} else {
			mods = append(mods, m)
		}
	}
	k := parts[len(parts)-1]
	keyMap := map[string]string{"Enter": "\uE007", "Tab": "\uE004", "Escape": "\uE00C", "Backspace": "\uE003", "Delete": "\uE017", "ArrowUp": "\uE013", "ArrowDown": "\uE015", "ArrowLeft": "\uE012", "ArrowRight": "\uE014", "Home": "\uE011", "End": "\uE010", "PageUp": "\uE00E", "PageDown": "\uE00F", "Space": " "}
	val := k
	if v, ok := keyMap[k]; ok {
		val = v
	}
	var acts []any
	for _, m := range mods {
		acts = append(acts, map[string]any{"type": "keyDown", "value": m})
	}
	acts = append(acts, map[string]any{"type": "keyDown", "value": val}, map[string]any{"type": "keyUp", "value": val})
	for i := len(mods) - 1; i >= 0; i-- {
		acts = append(acts, map[string]any{"type": "keyUp", "value": mods[i]})
	}
	if _, err := c.send(ctx, "input.performActions", map[string]any{"context": tab, "actions": []any{
		map[string]any{"type": "key", "id": "kbd", "actions": acts},
	}}); err != nil {
		return SidecarResult{}, err
	}
	return SidecarResult{Content: "pressed " + key, Data: map[string]any{"url": b.pageURL(ctx, c, tab)}}, nil
}

func (b *Browser) tDrag(ctx context.Context, c *bidiClient, args map[string]any) (SidecarResult, error) {
	_, tab, err := b.contextTab(args)
	if err != nil {
		return SidecarResult{}, err
	}
	st, _ := args["startTarget"].(string)
	en, _ := args["endTarget"].(string)
	a, err := b.resolveElement(ctx, c, tab, st)
	if err != nil {
		return SidecarResult{}, err
	}
	z, err := b.resolveElement(ctx, c, tab, en)
	if err != nil {
		return SidecarResult{}, err
	}
	err = b.pointerActions(ctx, c, tab, []map[string]any{
		{"type": "pointerMove", "x": 0, "y": 0, "origin": map[string]any{"type": "element", "element": map[string]any{"sharedId": a}}},
		{"type": "pointerDown", "button": 0},
		{"type": "pointerMove", "x": 0, "y": 0, "origin": map[string]any{"type": "element", "element": map[string]any{"sharedId": z}}},
		{"type": "pointerUp", "button": 0},
	})
	if err != nil {
		return SidecarResult{}, err
	}
	return SidecarResult{Content: fmt.Sprintf("dragged %s -> %s", st, en), Data: map[string]any{"url": b.pageURL(ctx, c, tab)}}, nil
}

func (b *Browser) tFillForm(ctx context.Context, c *bidiClient, args map[string]any) (SidecarResult, error) {
	_, tab, err := b.contextTab(args)
	if err != nil {
		return SidecarResult{}, err
	}
	fields, _ := args["fields"].([]any)
	for _, rf := range fields {
		f, _ := rf.(map[string]any)
		target, _ := f["target"].(string)
		el, err := b.resolveElement(ctx, c, tab, target)
		if err != nil {
			return SidecarResult{}, err
		}
		sh := map[string]any{"sharedId": el}
		switch f["type"] {
		case "checkbox", "radio":
			want := f["value"] == true || fmt.Sprint(f["value"]) == "true"
			_, _ = b.callFunction(ctx, c, tab, `function(el, want){ if (!!el.checked !== want) el.click(); }`, sh, want)
		case "select":
			_, _ = b.callFunction(ctx, c, tab, `function(el, v){ el.value = v; el.dispatchEvent(new Event('change', {bubbles:true})); }`, sh, fmt.Sprint(f["value"]))
		default:
			_, _ = b.callFunction(ctx, c, tab, `function(el, text){ const proto = el.tagName==='TEXTAREA' ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype; const setter = Object.getOwnPropertyDescriptor(proto, 'value')?.set; if (setter) setter.call(el, text); else el.value = text; el.dispatchEvent(new Event('input', {bubbles:true})); el.dispatchEvent(new Event('change', {bubbles:true})); }`, sh, fmt.Sprint(f["value"]))
		}
	}
	return SidecarResult{Content: fmt.Sprintf("filled %d field(s)", len(fields)), Data: map[string]any{"url": b.pageURL(ctx, c, tab)}}, nil
}

func (b *Browser) tHandleDialog(ctx context.Context, c *bidiClient, args map[string]any) (SidecarResult, error) {
	id, _ := args["context_id"].(string)
	s, err := b.getSession(id)
	if err != nil {
		return SidecarResult{}, err
	}
	accept, _ := args["accept"].(bool)
	text, _ := args["promptText"].(string)
	b.mu.Lock()
	b.policy[s.UserContext] = promptPolicy{Accept: accept, Text: text}
	b.mu.Unlock()
	res := "dismissed"
	if accept {
		res = "accepted"
	}
	return SidecarResult{Content: "next dialog will be " + res, Data: map[string]any{"accept": accept}}, nil
}

func (b *Browser) evalScript(ctx context.Context, c *bidiClient, tab string, args map[string]any) (any, error) {
	fnStr, _ := args["function"].(string)
	expr := fnStr
	t := strings.TrimSpace(fnStr)
	if strings.HasPrefix(t, "function") || strings.Contains(t, "=>") {
		expr = "(" + fnStr + ")()"
	}
	return b.evalExpr(ctx, c, tab, expr)
}

func (b *Browser) runCodeScript(ctx context.Context, c *bidiClient, tab string, args map[string]any) (any, error) {
	code, _ := args["code"].(string)
	expr := `(async () => { const page = { evaluate: (f) => Promise.resolve(typeof f === 'function' ? f() : eval(f)), title: () => document.title, url: () => location.href, setViewportSize: async (v) => { window.__viewport = v } }; const context = page; ` + code + ` })()`
	return b.evalExpr(ctx, c, tab, expr)
}

func (b *Browser) tSubmitScript(ctx context.Context, c *bidiClient, tool string, args map[string]any, run func(context.Context, *bidiClient, string, map[string]any) (any, error)) (SidecarResult, error) {
	id, _ := args["context_id"].(string)
	s, err := b.getSession(id)
	if err != nil {
		return SidecarResult{}, err
	}
	tab, err := tabOf(s)
	if err != nil {
		return SidecarResult{}, err
	}
	b.mu.Lock()
	b.jobSeq++
	jobID := fmt.Sprintf("job_%d", b.jobSeq)
	b.jobs[jobID] = &scriptJob{ID: jobID, Tool: tool, ContextID: id, Status: "running"}
	b.mu.Unlock()
	go func() {
		ctx2, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		val, err := run(ctx2, c, tab, args)
		b.mu.Lock()
		j := b.jobs[jobID]
		if err == nil {
			j.Status, j.Result = "done", val
		} else {
			j.Status, j.Error = "error", err.Error()
		}
		b.mu.Unlock()
		payload := map[string]any{"job_id": jobID, "tool": tool, "ok": err == nil, "context_id": id}
		if err == nil {
			payload["result"] = val
		} else {
			payload["error"] = err.Error()
		}
		b.pushEvent(s, "script-result", payload)
	}()
	return SidecarResult{Content: fmt.Sprintf("accepted: job %s (result will arrive as a script-result event; poll with job-result)", jobID),
		Data: map[string]any{"accepted": true, "job_id": jobID, "status": "running", "tool": tool, "context_id": id}}, nil
}

func (b *Browser) tJobResult(args map[string]any) (SidecarResult, error) {
	id, _ := args["job_id"].(string)
	b.mu.Lock()
	j := b.jobs[id]
	b.mu.Unlock()
	if j == nil {
		return SidecarResult{}, fmt.Errorf("unknown job_id: %s", id)
	}
	switch j.Status {
	case "running":
		return SidecarResult{Content: fmt.Sprintf("job %s still running", id), Data: map[string]any{"job_id": id, "status": j.Status, "tool": j.Tool, "context_id": j.ContextID}}, nil
	case "error":
		return SidecarResult{Content: fmt.Sprintf("job %s failed: %s", id, j.Error), Data: map[string]any{"job_id": id, "status": j.Status, "tool": j.Tool, "context_id": j.ContextID, "error": j.Error}}, nil
	}
	res, _ := json.Marshal(j.Result)
	js := string(res)
	if len(js) > 4000 {
		js = js[:4000]
	}
	return SidecarResult{Content: fmt.Sprintf("job %s result: %s", id, js), Data: map[string]any{"job_id": id, "status": j.Status, "tool": j.Tool, "context_id": j.ContextID, "result": j.Result}}, nil
}

func (b *Browser) tConsoleMessages(args map[string]any) (SidecarResult, error) {
	id, _ := args["context_id"].(string)
	s, err := b.getSession(id)
	if err != nil {
		return SidecarResult{}, err
	}
	b.mu.Lock()
	arr := append([]consoleEntry(nil), s.Console...)
	b.mu.Unlock()
	if lv, _ := args["level"].(string); lv != "" && lv != "all" {
		f := make([]consoleEntry, 0, len(arr))
		for _, e := range arr {
			if e.Type == lv || (lv == "warning" && e.Type == "warn") {
				f = append(f, e)
			}
		}
		arr = f
	}
	if all, ok := args["all"].(bool); ok && !all && len(arr) > 50 {
		arr = arr[len(arr)-50:]
	}
	var lines []string
	msgs := make([]map[string]any, 0, len(arr))
	for _, e := range arr {
		lines = append(lines, fmt.Sprintf("[%s] %s", e.Type, e.Text))
		msgs = append(msgs, map[string]any{"type": e.Type, "text": e.Text})
	}
	content := "no console messages"
	if len(lines) > 0 {
		content = strings.Join(lines, "\n")
	}
	return SidecarResult{Content: content, Data: map[string]any{"messages": msgs}}, nil
}

func (b *Browser) tNetworkRequests(args map[string]any) (SidecarResult, error) {
	id, _ := args["context_id"].(string)
	s, err := b.getSession(id)
	if err != nil {
		return SidecarResult{}, err
	}
	static, _ := args["static"].(bool)
	filter, _ := args["filter"].(string)
	b.mu.Lock()
	arr := append([]netRequest(nil), s.Requests...)
	b.mu.Unlock()
	var out []netRequest
	var re *regexp.Regexp
	if filter != "" {
		re, _ = regexp.Compile("(?i)" + filter)
	}
	for _, r := range arr {
		if static && (r.ResourceType == "image" || r.ResourceType == "stylesheet" || r.ResourceType == "font" || r.ResourceType == "script") {
			continue
		}
		if re != nil && !re.MatchString(r.URL) {
			continue
		}
		out = append(out, r)
	}
	var lines []string
	reqs := make([]map[string]any, 0, len(out))
	for i, r := range out {
		lines = append(lines, fmt.Sprintf("%d %s %v %s", i, r.Method, r.Status, r.URL))
		reqs = append(reqs, map[string]any{"id": r.ID, "url": r.URL, "method": r.Method, "status": r.Status, "resourceType": r.ResourceType, "at": r.At, "headers": r.Headers})
	}
	content := "no requests"
	if len(lines) > 0 {
		content = strings.Join(lines, "\n")
	}
	return SidecarResult{Content: content, Data: map[string]any{"requests": reqs}}, nil
}

func (b *Browser) tNetworkRequest(args map[string]any) (SidecarResult, error) {
	id, _ := args["context_id"].(string)
	s, err := b.getSession(id)
	if err != nil {
		return SidecarResult{}, err
	}
	idx := 0
	if v, ok := args["index"].(float64); ok {
		idx = int(v)
	}
	b.mu.Lock()
	if idx < 0 || idx >= len(s.Requests) {
		b.mu.Unlock()
		return SidecarResult{}, fmt.Errorf("request index out of range")
	}
	r := s.Requests[idx]
	b.mu.Unlock()
	part, _ := args["part"].(string)
	if part == "headers" {
		return SidecarResult{Content: mustJSON(r.Headers), Data: map[string]any{"headers": r.Headers}}, nil
	}
	if part == "body" {
		return SidecarResult{Content: fmt.Sprintf("(body not collected by BiDi events; status %v)", r.Status), Data: map[string]any{"url": r.URL, "status": r.Status, "body": nil}}, nil
	}
	return SidecarResult{Content: mustJSON(r), Data: map[string]any{"id": r.ID, "url": r.URL, "method": r.Method, "status": r.Status, "resourceType": r.ResourceType, "headers": r.Headers}}, nil
}

func (b *Browser) tTakeScreenshot(ctx context.Context, c *bidiClient, args map[string]any) (SidecarResult, error) {
	_, tab, err := b.contextTab(args)
	if err != nil {
		return SidecarResult{}, err
	}
	format := map[string]any{"type": "image/png"}
	if t, _ := args["type"].(string); t == "jpeg" {
		format = map[string]any{"type": "image/jpeg", "quality": 0.9}
	}
	origin := "viewport"
	if fp, _ := args["fullPage"].(bool); fp {
		origin = "document"
	}
	raw, err := c.send(ctx, "browsingContext.captureScreenshot", map[string]any{"context": tab, "origin": origin, "format": format})
	if err != nil {
		return SidecarResult{}, err
	}
	var r struct {
		Data string `json:"data"`
	}
	_ = json.Unmarshal(raw, &r)
	buf, _ := base64.StdEncoding.DecodeString(r.Data)
	ext, mime := "png", "image/png"
	if t, _ := args["type"].(string); t == "jpeg" {
		ext, mime = "jpg", "image/jpeg"
	}
	typ := "png"
	if ext == "jpg" {
		typ = "jpeg"
	}
	return SidecarResult{Content: fmt.Sprintf("screenshot captured (%s, %d bytes)", ext, len(buf)),
		Data: map[string]any{"bytes": len(buf), "type": typ},
		File: &SidecarFile{Name: "screenshot." + ext, Base64: r.Data, Mime: mime}}, nil
}

func (b *Browser) tPDFSave(ctx context.Context, c *bidiClient, args map[string]any) (SidecarResult, error) {
	_, tab, err := b.contextTab(args)
	if err != nil {
		return SidecarResult{}, err
	}
	format := "A4"
	if f, _ := args["format"].(string); f != "" {
		format = f
	}
	bg := true
	if v, ok := args["printBackground"].(bool); ok {
		bg = v
	}
	landscape, _ := args["landscape"].(bool)
	raw, err := c.send(ctx, "browsingContext.print", map[string]any{"context": tab, "background": bg, "landscape": landscape, "format": format,
		"margin": map[string]any{"top": 1, "bottom": 1, "left": 1, "right": 1}})
	if err != nil {
		return SidecarResult{}, err
	}
	var r struct {
		Data string `json:"data"`
	}
	_ = json.Unmarshal(raw, &r)
	buf, _ := base64.StdEncoding.DecodeString(r.Data)
	return SidecarResult{Content: fmt.Sprintf("pdf captured (%d bytes)", len(buf)), Data: map[string]any{"bytes": len(buf)},
		File: &SidecarFile{Name: "page.pdf", Base64: r.Data, Mime: "application/pdf"}}, nil
}

func (b *Browser) tFileUpload(ctx context.Context, c *bidiClient, args map[string]any) (SidecarResult, error) {
	_, tab, err := b.contextTab(args)
	if err != nil {
		return SidecarResult{}, err
	}
	files, _ := args["files"].([]any)
	dir, err := os.MkdirTemp("", "ea-upload-")
	if err != nil {
		return SidecarResult{}, err
	}
	var local []string
	for i, rf := range files {
		f, _ := rf.(map[string]any)
		name, _ := f["name"].(string)
		if name == "" {
			name = fmt.Sprintf("file%d", i)
		}
		name = regexp.MustCompile(`[^\w.\-]`).ReplaceAllString(name, "_")
		p := filepath.Join(dir, name)
		data, _ := base64.StdEncoding.DecodeString(fmt.Sprint(f["base64"]))
		if err := os.WriteFile(p, data, 0600); err != nil {
			return SidecarResult{}, err
		}
		local = append(local, p)
	}
	target, _ := args["target"].(string)
	if target == "" {
		target = "input[type=file]"
	}
	el, err := b.resolveElement(ctx, c, tab, target)
	if err != nil {
		return SidecarResult{}, err
	}
	if _, err := c.send(ctx, "input.setFiles", map[string]any{"context": tab, "element": map[string]any{"sharedId": el}, "files": local}); err != nil {
		return SidecarResult{}, err
	}
	return SidecarResult{Content: fmt.Sprintf("uploaded %d file(s)", len(local)), Data: map[string]any{"count": len(local)}}, nil
}

func (b *Browser) tDrop(ctx context.Context, c *bidiClient, args map[string]any) (SidecarResult, error) {
	_, tab, err := b.contextTab(args)
	if err != nil {
		return SidecarResult{}, err
	}
	target, _ := args["target"].(string)
	el, err := b.resolveElement(ctx, c, tab, target)
	if err != nil {
		return SidecarResult{}, err
	}
	paths, _ := args["paths"].([]any)
	if _, err := b.callFunction(ctx, c, tab, `function(el, files) { const dt = new DataTransfer(); for (const f of files) { const bin=atob(f.base64||''); const arr=new Uint8Array(bin.length); for (let i=0;i<bin.length;i++) arr[i]=bin.charCodeAt(i); dt.items.add(new File([arr], f.name||'file')); } el.dispatchEvent(new DragEvent('drop', {dataTransfer: dt, bubbles:true, cancelable:true})); }`, map[string]any{"sharedId": el}, paths); err != nil {
		return SidecarResult{}, err
	}
	return SidecarResult{Content: "dropped", Data: map[string]any{"count": len(paths)}}, nil
}

func (b *Browser) tStorageState(ctx context.Context, c *bidiClient, args map[string]any) (SidecarResult, error) {
	s, tab, err := b.contextTab2(args)
	if err != nil {
		return SidecarResult{}, err
	}
	cookies := []any{}
	if raw, err := c.send(ctx, "storage.getCookies", map[string]any{"partition": map[string]any{"type": "storageKey", "userContext": s.UserContext}}); err == nil {
		var r struct {
			Cookies []any `json:"cookies"`
		}
		_ = json.Unmarshal(raw, &r)
		if r.Cookies != nil {
			cookies = r.Cookies
		}
	}
	lsRaw, _ := b.evalIn(ctx, c, tab, `function(){ const out=[]; for (let i=0;i<localStorage.length;i++){ const k=localStorage.key(i); out.push({name:k,value:localStorage.getItem(k)}) } return JSON.stringify({origin: location.origin, localStorage: out}) }`, nil)
	lsStr, _ := lsRaw.(string)
	var ls map[string]any
	_ = json.Unmarshal([]byte(lsStr), &ls)
	if ls == nil {
		ls = map[string]any{"origin": "", "localStorage": []any{}}
	}
	state := map[string]any{"cookies": cookies, "origins": []any{ls}}
	bj, _ := json.Marshal(state)
	js := string(bj)
	if len(js) > 4000 {
		js = js[:4000]
	}
	return SidecarResult{Content: js, Data: state}, nil
}

func (b *Browser) contextTab2(args map[string]any) (*browserSession, string, error) {
	id, _ := args["context_id"].(string)
	s, err := b.getSession(id)
	if err != nil {
		return nil, "", err
	}
	tab, err := tabOf(s)
	if err != nil {
		return nil, "", err
	}
	return s, tab, nil
}

func (b *Browser) tSetStorageState(ctx context.Context, c *bidiClient, args map[string]any) (SidecarResult, error) {
	s, tab, err := b.contextTab2(args)
	if err != nil {
		return SidecarResult{}, err
	}
	st, _ := args["state"].(map[string]any)
	if cookies, ok := st["cookies"].([]any); ok && len(cookies) > 0 {
		_, _ = c.send(ctx, "storage.setCookies", map[string]any{"cookies": cookies, "partition": map[string]any{"type": "storageKey", "userContext": s.UserContext}})
	}
	origins, _ := st["origins"].([]any)
	for _, ro := range origins {
		o, _ := ro.(map[string]any)
		origin, _ := o["origin"].(string)
		if origin != "" {
			_, _ = c.send(ctx, "browsingContext.navigate", map[string]any{"context": tab, "url": origin, "wait": "complete"})
		}
		items, _ := o["localStorage"].([]any)
		pairs := make([][]string, 0, len(items))
		for _, it := range items {
			im, _ := it.(map[string]any)
			pairs = append(pairs, []string{fmt.Sprint(im["name"]), fmt.Sprint(im["value"])})
		}
		_, _ = b.evalIn(ctx, c, tab, `function(items){ for (const it of items) localStorage.setItem(it[0], it[1]) }`, []any{pairs})
	}
	return SidecarResult{Content: "storage state applied", Data: map[string]any{"ok": true}}, nil
}

var _ = sort.Strings
