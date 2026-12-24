package playwright

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// bidiClient is a small WebDriver BiDi WebSocket client: it correlates command
// ids with responses and fans out events to registered handlers. No driver SDK,
// no CDP — just the JSON wire protocol over a WebSocket.
type bidiClient struct {
	conn *websocket.Conn

	writeMu sync.Mutex

	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan bidiResp
	onEvent []func(method string, params json.RawMessage)

	closed     chan struct{}
	closeOnce  sync.Once
	closeErrMu sync.Mutex
	closeErr   error
}

type bidiResp struct {
	Type    string          `json:"type"`
	ID      int64           `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   string          `json:"error"`
	Message string          `json:"message"`
}

func dialBidi(wsURL string) (*bidiClient, error) {
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("bidi dial %s: %w", wsURL, err)
	}
	c := &bidiClient{conn: conn, pending: map[int64]chan bidiResp{}, closed: make(chan struct{})}
	go c.readLoop()
	return c, nil
}

func (c *bidiClient) readLoop() {
	defer c.finishClose()
	for {
		_, data, err := c.conn.ReadMessage()
		if err != nil {
			c.setCloseErr(err)
			return
		}
		var m bidiResp
		if jerr := json.Unmarshal(data, &m); jerr != nil {
			continue
		}
		switch m.Type {
		case "success", "error":
			c.mu.Lock()
			ch := c.pending[m.ID]
			delete(c.pending, m.ID)
			c.mu.Unlock()
			if ch != nil {
				select {
				case ch <- m:
				default:
				}
			}
		default:
			if m.Method != "" {
				c.mu.Lock()
				hs := append([]func(string, json.RawMessage){}, c.onEvent...)
				c.mu.Unlock()
				for _, h := range hs {
					h(m.Method, m.Params)
				}
			}
		}
	}
}

func (c *bidiClient) setCloseErr(err error) {
	c.closeErrMu.Lock()
	if c.closeErr == nil {
		c.closeErr = err
	}
	c.closeErrMu.Unlock()
}

func (c *bidiClient) finishClose() {
	c.closeOnce.Do(func() {
		close(c.closed)
		c.mu.Lock()
		for id, ch := range c.pending {
			select {
			case ch <- bidiResp{Type: "error", ID: id, Error: "disconnected", Message: "bidi connection closed"}:
			default:
			}
			delete(c.pending, id)
		}
		c.mu.Unlock()
	})
}

func (c *bidiClient) on(fn func(method string, params json.RawMessage)) {
	c.mu.Lock()
	c.onEvent = append(c.onEvent, fn)
	c.mu.Unlock()
}

// send runs one BiDi command and returns its `result` object as raw JSON.
func (c *bidiClient) send(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if params == nil {
		params = map[string]any{}
	}
	body, err := json.Marshal(map[string]any{"id": 0, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	// allocate id and patch it into the object (cheap, avoids a second struct)
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(body, &raw)

	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan bidiResp, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	raw["id"], _ = json.Marshal(id)
	body, _ = json.Marshal(raw)

	c.writeMu.Lock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(120 * time.Second))
	err = c.conn.WriteMessage(websocket.TextMessage, body)
	c.writeMu.Unlock()
	if err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, fmt.Errorf("bidi %s write: %w", method, err)
	}
	select {
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, ctx.Err()
	case resp := <-ch:
		if resp.Type == "error" {
			msg := resp.Message
			if msg == "" {
				msg = resp.Error
			} else if resp.Error != "" {
				msg = resp.Error + ": " + resp.Message
			}
			return nil, fmt.Errorf("bidi %s: %s", method, msg)
		}
		return resp.Result, nil
	case <-c.closed:
		return nil, fmt.Errorf("bidi %s: connection closed", method)
	}
}

func (c *bidiClient) close() {
	c.mu.Lock()
	hs := c.onEvent
	c.onEvent = nil
	c.mu.Unlock()
	_ = hs
	c.finishClose()
	_ = c.conn.Close()
}

// plain converts a BiDi RemoteValue into a plain Go JSON value (objects arrive
// as [key, RemoteValue] pairs, arrays as RemoteValue lists).
func plainRV(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	var v map[string]any
	if err := json.Unmarshal(raw, &v); err != nil || v == nil {
		return nil
	}
	return plainMap(v)
}

func plainMap(v map[string]any) any {
	if v == nil {
		return nil
	}
	typ, _ := v["type"].(string)
	val, has := v["value"]
	switch typ {
	case "undefined", "null":
		return nil
	case "string", "number", "boolean", "bigint", "date":
		if has {
			return val
		}
		return nil
	case "array", "set":
		arr, _ := val.([]any)
		out := make([]any, 0, len(arr))
		for _, e := range arr {
			if em, ok := e.(map[string]any); ok {
				out = append(out, plainMap(em))
			} else {
				out = append(out, e)
			}
		}
		return out
	case "object":
		out := map[string]any{}
		if pairs, ok := val.([]any); ok {
			for _, p := range pairs {
				kv, ok := p.([]any)
				if !ok || len(kv) != 2 {
					continue
				}
				key, _ := kv[0].(string)
				if km, ok := kv[0].(map[string]any); ok {
					key = fmt.Sprint(plainMap(km))
				}
				if vm, ok := kv[1].(map[string]any); ok {
					out[key] = plainMap(vm)
				} else {
					out[key] = kv[1]
				}
			}
		}
		return out
	case "map":
		out := map[string]any{}
		if pairs, ok := val.([]any); ok {
			for _, p := range pairs {
				kv, ok := p.([]any)
				if !ok || len(kv) != 2 {
					continue
				}
				var key string
				if km, ok := kv[0].(map[string]any); ok {
					key = fmt.Sprint(plainMap(km))
				} else {
					key = fmt.Sprint(kv[0])
				}
				if vm, ok := kv[1].(map[string]any); ok {
					out[key] = plainMap(vm)
				} else {
					out[key] = kv[1]
				}
			}
		}
		return out
	default:
		if has {
			return plainAny(val)
		}
		return nil
	}
}

func plainAny(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return plainMap(x)
	case []any:
		out := make([]any, 0, len(x))
		for _, e := range x {
			out = append(out, plainAny(e))
		}
		return out
	default:
		return v
	}
}

// rv converts a plain Go value into a BiDi RemoteValue argument.
func rv(v any) map[string]any {
	switch x := v.(type) {
	case nil:
		return map[string]any{"type": "undefined"}
	case string:
		return map[string]any{"type": "string", "value": x}
	case bool:
		return map[string]any{"type": "boolean", "value": x}
	case float64, float32:
		return map[string]any{"type": "number", "value": x}
	case int, int64, int32, uint64, uint32:
		return map[string]any{"type": "number", "value": x}
	case []string:
		arr := make([]any, 0, len(x))
		for _, s := range x {
			arr = append(arr, rv(s))
		}
		return map[string]any{"type": "array", "value": arr}
	case []any:
		arr := make([]any, 0, len(x))
		for _, s := range x {
			arr = append(arr, rv(s))
		}
		return map[string]any{"type": "array", "value": arr}
	case map[string]any:
		// already a BiDi remote reference / remote value: pass through as-is
		if _, ok := x["sharedId"]; ok {
			return x
		}
		if _, ok := x["handle"]; ok {
			return x
		}
		if t, ok := x["type"].(string); ok {
			switch t {
			case "string", "number", "boolean", "undefined", "null", "array", "object", "set", "map", "bigint", "date", "symbol":
				return x
			}
		}
		pairs := make([]any, 0, len(x))
		for k, val := range x {
			pairs = append(pairs, []any{k, rv(val)})
		}
		return map[string]any{"type": "object", "value": pairs}
	default:
		return map[string]any{"type": "string", "value": fmt.Sprint(v)}
	}
}

func rvs(args []any) []any {
	out := make([]any, 0, len(args))
	for _, a := range args {
		out = append(out, rv(a))
	}
	return out
}
