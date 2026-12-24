// Node sidecar owning the browser through WebDriver BiDi (no CDP, no Playwright).
// Starts a BiDi session via chromedriver (webSocketUrl:true), opens one
// "user context" (isolated BrowserContext) per create_context call, and exposes
// POST /tool {tool, args} -> {ok, content, data?, file?}.
import http from 'node:http'
import fs from 'node:fs'
import path from 'node:path'

const PORT = Number(process.argv[2] || process.env.PW_SIDECAR_PORT || 9222)
const CHROMEDRIVER = process.env.CHROMEDRIVER_URL || 'http://127.0.0.1:9515'
const IDLE_MS = Number(process.env.PW_IDLE_MS || 600000)
const MAX_CONTEXTS = Number(process.env.PW_MAX_CONTEXTS || 8)
const CHROME_BIN = process.env.CHROME_BIN || ''

async function createSession() {
  const body = {
    capabilities: {
      alwaysMatch: {
        browserName: 'chrome',
        webSocketUrl: true,
        'goog:chromeOptions': { args: ['--headless=new', '--no-sandbox', '--disable-dev-shm-usage', '--disable-gpu', ...(CHROME_BIN ? ['--binary=' + CHROME_BIN] : [])] },
      },
    },
  }
  const res = await fetch(CHROMEDRIVER + '/session', { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify(body) })
  const j = await res.json()
  if (!res.ok || !j.value) throw new Error('bidi session failed: ' + JSON.stringify(j).slice(0, 300))
  const wsUrl = j.value.capabilities?.webSocketUrl
  if (!wsUrl) throw new Error('chromedriver did not return a webSocketUrl (BiDi unavailable)')
  const sid = j.value.sessionId
  const ws = new WebSocket(wsUrl)
  await new Promise((resolve, reject) => { ws.onopen = resolve; ws.onerror = reject })
  let id = 0
  const pending = new Map()
  const listeners = []
  ws.onmessage = (ev) => {
    let m; try { m = JSON.parse(ev.data) } catch { return }
    if (m.id && pending.has(m.id)) { pending.get(m.id)(m); pending.delete(m.id) } else if (m.method) { for (const l of listeners) l(m) }
  }
  const send = (method, params = {}) => new Promise((resolve, reject) => {
    const i = ++id
    pending.set(i, (m) => { if (m.type === 'error') reject(new Error(m.message || JSON.stringify(m).slice(0, 200))); else resolve(m.result) })
    ws.send(JSON.stringify({ id: i, method, params }))
  })
  const close = async () => { try { await fetch(CHROMEDRIVER + '/session/' + sid, { method: 'DELETE' }) } catch {} ; try { ws.close() } catch {} }
  return { send, on: (fn) => listeners.push(fn), close, sid }
}

const eventLog = [] // { seq, type, user_context, payload, at }
let eventSeq = 0
function pushEvent(ctxSession, type, payload) {
  if (!ctxSession) return
  eventSeq++
  eventLog.push({ seq: eventSeq, type, user_context: ctxSession.id, payload, at: Date.now() })
  if (eventLog.length > 2000) eventLog.splice(0, eventLog.length - 2000)
}
// map a BiDi browsingContext (tab) id to its sidecar session
function sessionByTab(tabId) { for (const s of sessions.values()) if (s.tabs.includes(tabId)) return s; return null }
function sessionByUserContext(uc) { for (const s of sessions.values()) if (s.userContext === uc) return s; return null }

let bidi = null
async function getBidi() {
  if (!bidi) bidi = await createSession()
  return bidi
}

// userContext (= isolated browser context) -> session state
// { userContext, tabs: [contextId], active: contextId, lastUsed, console: [], requests: [], pendingPrompt: null }
const sessions = new Map()
const jobs = new Map() // job_id -> { id, tool, context_id, status, result?, error?, at }
let jobSeq = 0
let ctxSeq = 0
let promptPolicy = new Map() // userContext -> {accept, text}

function newId() { return 'ctx_' + (++ctxSeq) + '_' + Date.now().toString(36) }

async function setupSession() {
  const b = await getBidi()
  await b.send('session.subscribe', { events: ['log.entryAdded', 'network.beforeRequestSent', 'network.responseCompleted', 'browsingContext.userPromptOpened', 'browsingContext.load', 'browsingContext.navigationStarted'] }).catch(() => {})
  b.on((m) => {
    const p = m.params || {}
    try {
      if (m.method === 'log.entryAdded') {
        const l = p
        // attach to the userContext when present, else most recently used session
        let s = null
        for (const cand of sessions.values()) if (l.source?.context === cand.active || cand.tabs.includes(l.source?.context)) s = cand
        if (!s && sessions.size) s = [...sessions.values()].sort((a, b) => b.lastUsed - a.lastUsed)[0]
        if (s) { s.console.push({ type: l.level || 'log', text: (l.text || '').slice(0, 2000), at: Date.now() }); pushEvent(s, 'console-entry', { level: l.level || 'log', text: (l.text || '').slice(0, 2000) }) }
      } else if (m.method === 'network.beforeRequestSent') {
        let s = null
        for (const cand of sessions.values()) if (cand.tabs.includes(p.context)) s = cand
        if (s) { s.requests.push({ id: p.request?.request, url: p.request?.url, method: p.request?.method, status: null, resourceType: p.initiator?.type, at: Date.now(), headers: p.request?.headers }); pushEvent(s, 'network-request', { url: p.request?.url, method: p.request?.method, resource_type: p.initiator?.type, request_id: p.request?.request }) }
      } else if (m.method === 'network.responseCompleted') {
        for (const cand of sessions.values()) {
          const rec = cand.requests.find(x => x.id === p.request?.request || (!p.request?.request && x.url === p.request?.url))
          if (rec) { rec.status = p.response?.status; rec.headers = p.response?.headers || rec.headers; rec.resourceType = rec.resourceType || p.initiator?.type; pushEvent(cand, 'network-response', { url: p.request?.url || rec.url, status: p.response?.status, request_id: p.request?.request || rec.id }) }
        }
      } else if (m.method === 'browsingContext.navigationStarted') {
        const s = sessionByTab(p.context)
        if (s) pushEvent(s, 'navigation-started', { url: p.url, browsing_context: p.context })
      } else if (m.method === 'browsingContext.load') {
        const s = sessionByTab(p.context)
        if (s) pushEvent(s, 'loaded', { url: p.url, browsing_context: p.context })
      } else if (m.method === 'browsingContext.userPromptOpened') {
        let s = null
        for (const cand of sessions.values()) if (cand.tabs.includes(p.context)) s = cand
        if (s) {
          pushEvent(s, 'user-prompt-opened', { type: p.type, message: p.message, default_value: p.defaultValue, browsing_context: p.context })
          const pol = promptPolicy.get(s.userContext) || { accept: false, text: '' }
          promptPolicy.delete(s.userContext)
          b.send('browsingContext.handleUserPrompt', { context: p.context, accept: pol.accept, userText: pol.text || undefined }).catch(() => {})
        }
      }
    } catch {}
  })
}

async function createUserContext() {
  const b = await getBidi()
  await setupSession()
  const { userContext } = await b.send('browser.createUserContext', {})
  return userContext
}

function closeSession(id) {
  const s = sessions.get(id)
  if (!s) return Promise.resolve(false)
  sessions.delete(id)
  pushEvent(s, 'context-closed', { user_context: id })
  return getBidi().then(b => b.send('browser.removeUserContext', { userContext: s.userContext }).catch(() => {})).then(() => true)
}

async function getSession(id) {
  const s = sessions.get(id)
  if (!s) throw new Error('unknown context_id ' + id + ' (call create-context first)')
  s.lastUsed = Date.now()
  return s
}

function tabOf(s) {
  const c = s.active || s.tabs[s.tabs.length - 1]
  if (!c) throw new Error('no page in context')
  return c
}

async function evalIn(b, context, fnDecl, args = []) {
  const r = await b.send('script.evaluate', {
    expression: `(${fnDecl})(...${JSON.stringify(args)})`,
    target: { context },
    awaitPromise: true,
    resultOwnership: 'none',
  })
  if (r.type === 'exception') throw new Error(r.exceptionDetails?.text || 'evaluate exception')
  return r.result?.value === undefined ? null : r.result.value
}

// Run a JS function in the page by passing args through a serialized expression.
async function callIn(b, context, fnDecl, args = []) {
  const expr = `(${fnDecl})(...${JSON.stringify(args)})`
  const r = await b.send('script.evaluate', { expression: expr, target: { context }, awaitPromise: true, resultOwnership: 'none' })
  if (r.type === 'exception') throw new Error(r.exceptionDetails?.text || 'evaluate exception')
  return r.result
}

// Convert a BiDi RemoteValue back into a plain JS value (objects arrive as
// [key, RemoteValue] pairs and arrays as RemoteValue lists).
function plain(v) {
  if (v === null || v === undefined) return null
  switch (v.type) {
    case 'undefined': case 'null': return null
    case 'string': case 'number': case 'boolean': case 'bigint': return v.value
    case 'array': return (v.value || []).map(plain)
    case 'object': return Object.fromEntries((v.value || []).map(([k, x]) => [k, plain(x)]))
    case 'set': return (v.value || []).map(plain)
    case 'map': return Object.fromEntries((v.value || []).map(([k, x]) => [plain(k), plain(x)]))
    case 'date': return v.value
    default: return v.value !== undefined ? v.value : null
  }
}

// Convert a plain JS value into a WebDriver BiDi RemoteValue argument.
function rv(v) {
  if (v === null || v === undefined) return { type: 'undefined' }
  if (typeof v === 'string') return { type: 'string', value: v }
  if (typeof v === 'number') return { type: 'number', value: v }
  if (typeof v === 'boolean') return { type: 'boolean', value: v }
  if (Array.isArray(v)) return { type: 'array', value: v.map(rv) }
  if (typeof v === 'object') return { type: 'object', value: Object.entries(v).map(([k, x]) => [k, rv(x)]) }
  return { type: 'string', value: String(v) }
}
const rvs = (args) => args.map(rv)
async function evalJSON(b, context, fnDecl, args = []) {
  const expr = `(${JSON.stringify(fnDecl)})(...${JSON.stringify(args)})`
  const r = await b.send('script.evaluate', { expression: expr, target: { context }, awaitPromise: true, resultOwnership: 'none' })
  if (r.type === 'exception') throw new Error(r.exceptionDetails?.text || 'evaluate exception')
  const j = r.result?.value
  return j === undefined ? null : j
}

// Resolve an element in the active tab: snapshot ref (eN -> [data-ai-ref="eN"])
// or a selector (CSS; //xpath; text=...). Returns sharedId usable by input.*.
async function resolveElement(b, context, target) {
  const t = String(target)
  const selector = /^e\d+$/.test(t) ? `[data-ai-ref="${t}"]` : null
  const expr = selector
    ? `document.querySelector(${JSON.stringify(selector)})`
    : t.startsWith('//') || t.startsWith('xpath=')
      ? `document.evaluate(${JSON.stringify(t.replace(/^xpath=/, ''))}, document, null, XPathResult.FIRST_ORDERED_NODE_TYPE, null).singleNodeValue`
      : t.startsWith('text=') || t.startsWith('role=')
        ? `(() => { const q=${JSON.stringify(t)}; const m=q.match(/^(text|role)=(.+?)(?:\\[(\\w+)\\])?$/); if(!m) return null; const all=[...document.querySelectorAll('*')]; return all.find(el => m[1]==='text' ? (el.innerText||'').trim()===m[2] : el.getAttribute('role')===m[2]) || null })()`
        : `(() => { try { return document.querySelector(${JSON.stringify(t)}) } catch { return null } })()`
  const r = await b.send('script.evaluate', { expression: expr, target: { context }, awaitPromise: true, resultOwnership: 'none', serializationOptions: { maxDomDepth: 0, maxObjectDepth: 0 } })
  if (r.type === 'exception') throw new Error('bad selector: ' + (r.exceptionDetails?.text || ''))
  const sharedId = r.result?.sharedId
  if (!sharedId) throw new Error('element not found: ' + t)
  return sharedId
}

// Script execution (evaluate / run-code) is asynchronous: the tool call returns
// a job_id immediately and the script runs in the background. When it finishes
// the result is recorded in `jobs` (poll with job-result) AND pushed onto the
// event log as a `script-result` event so subscribers get it in their inbox.
function submitScript(tool, args, run) {
  const s = sessions.get(args.context_id)
  if (!s) throw new Error('unknown context_id ' + args.context_id + ' (call create-context first)')
  const id = 'job_' + (++jobSeq) + '_' + Date.now().toString(36)
  const job = { id, tool, context_id: s.id, status: 'running', at: Date.now() }
  jobs.set(id, job)
  s.lastUsed = Date.now()
  ;(async () => {
    try {
      const b = await getBidi(); const c = tabOf(s)
      const val = await run(b, c)
      job.status = 'done'; job.result = val
      pushEvent(s, 'script-result', { job_id: id, tool, ok: true, result: val, context_id: s.id })
    } catch (e) {
      job.status = 'error'; job.error = String(e?.message || e)
      pushEvent(s, 'script-result', { job_id: id, tool, ok: false, error: job.error, context_id: s.id })
    }
  })()
  return { content: `accepted: job ${id} (result will arrive as a script-result event; poll with job-result)`, data: { accepted: true, job_id: id, status: 'running', tool, context_id: s.id } }
}

// i18n: localize tool result content for the invoke language (args.lang:
// 'zh' | 'en', injected by the Go service from ctx.Language).
function loc(lang) { return String(lang || '').toLowerCase().startsWith('zh') ? 'zh' : 'en' }
const L10N = [
  [/^accepted: job (\S+) \(result will arrive as a script-result event; poll with job-result\)$/, '已接受：任务 $1（结果会以 script-result 事件返回；也可用 job-result 轮询）'],
  [/^browser context created: (\S+)$/, '浏览器上下文已创建：$1'],
  [/^all browser contexts closed$/, '已关闭全部浏览器上下文'],
  [/^unknown context_id: (.*)$/, '未知的 context_id：$1'],
  [/^browser context closed: (\S+)$/, '浏览器上下文已关闭：$1'],
  [/^navigated to (.*)$/, '已导航到 $1'],
  [/^back to (.*)$/, '已后退到 $1'],
  [/^no matches$/, '没有匹配项'],
  [/^wait condition satisfied$/, '等待条件已满足'],
  [/^viewport set to (\d+x\d+)$/, '视口已设置为 $1'],
  [/^opened tab (\d+) (.*)$/, '已打开标签页 $1：$2'],
  [/^selected tab (\d+): (.*)$/, '已切换到标签页 $1：$2'],
  [/^closed tab (\d+)$/, '已关闭标签页 $1'],
  [/^clicked (.*)$/, '已点击 $1'],
  [/^typed into (.*)$/, '已输入到 $1'],
  [/^hovered (.*)$/, '已悬停 $1'],
  [/^selected (.*)$/, '已选择 $1'],
  [/^pressed (.*)$/, '已按键 $1'],
  [/^dragged (.*) -> (.*)$/, '已拖拽 $1 -> $2'],
  [/^filled (\d+) field\(s\)$/, '已填写 $1 个字段'],
  [/^next dialog will be (accepted|dismissed)$/, '下一个对话框将被处理：$1'],
  [/^job (\S+) still running$/, '任务 $1 仍在运行'],
  [/^job (\S+) failed: (.*)$/, '任务 $1 失败：$2'],
  [/^job (\S+) result: (.*)$/, '任务 $1 结果：$2'],
  [/^no console messages$/, '没有控制台消息'],
  [/^no requests$/, '没有网络请求'],
  [/^screenshot captured \((.*)\)$/, '已截图（$1）'],
  [/^pdf captured \((.*)\)$/, '已生成 PDF（$1）'],
  [/^uploaded (\d+) file\(s\)$/, '已上传 $1 个文件'],
  [/^dropped$/, '已放置文件'],
  [/^storage state applied$/, '存储状态已应用'],
  [/^\(body not collected by BiDi events; status (\d+)\)$/, '（BiDi 事件不收集响应体；状态 $1）'],
  [/^Page: (.*)$/, '页面：$1'],
]
function localizeContent(lang, text) {
  if (loc(lang) !== 'zh' || typeof text !== 'string') return text
  for (const [re, zh] of L10N) {
    if (re.test(text)) return text.replace(re, zh)
  }
  return text
}

const TOOLS = {
  async create_context(args) {
    const b = await getBidi()
    const userContext = await createUserContext()
    const tab = await b.send('browsingContext.create', { type: 'tab', userContext })
    const context = tab.context
    const id = newId()
    const s = { id, userContext, tabs: [context], active: context, lastUsed: Date.now(), console: [], requests: [] }
    sessions.set(id, s)
    if (args.width && args.height) await b.send('browsingContext.setViewport', { context, viewport: { width: args.width, height: args.height } }).catch(() => {})
    return { content: `browser context created: ${id}`, data: { context_id: id } }
  },
  async close_context(args) {
    if (args.all || !args.context_id) {
      for (const id of [...sessions.keys()]) await closeSession(id)
      return { content: 'all browser contexts closed', data: { closed: 'all' } }
    }
    const s = sessions.get(args.context_id)
    if (!s) return { content: 'unknown context_id: ' + args.context_id, data: { closed: args.context_id, ok: false } }
    await closeSession(args.context_id)
    return { content: `browser context closed: ${args.context_id}`, data: { closed: args.context_id, ok: true } }
  },
  async navigate(args) {
    const b = await getBidi(); const s = await getSession(args.context_id); const c = tabOf(s)
    await b.send('browsingContext.navigate', { context: c, url: args.url, wait: 'complete', ...(args.timeout ? {} : {}) })
    const url = await evalIn(b, c, `function(){ return location.href }`)
    const title = await evalIn(b, c, `function(){ return document.title }`)
    return { content: `navigated to ${url}`, data: { url, title } }
  },
  async navigate_back(args) {
    const b = await getBidi(); const s = await getSession(args.context_id); const c = tabOf(s)
    await b.send('browsingContext.traverseHistory', { context: c, delta: -1 })
    await new Promise(r => setTimeout(r, 300))
    const url = await evalIn(b, c, `function(){ return location.href }`)
    return { content: `back to ${url}`, data: { url } }
  },
  async snapshot(args) {
    const b = await getBidi(); const s = await getSession(args.context_id); const c = tabOf(s)
    // No native accessibility tree in BiDi: compute an accessibility-style view
    // in the page (roles, accessible-ish names, interactive markers) and tag
    // interactive elements with data-ai-ref so refs resolve later.
    let snap = await evalIn(b, c, `function(maxDepth) {
      const out = []; let n = 0;
      const roleOf = (el) => el.getAttribute('role') || (el.tagName==='A'?'link':el.tagName==='BUTTON'?'button':el.tagName==='INPUT'?(el.type==='checkbox'?'checkbox':el.type==='radio'?'radio':el.type==='submit'?'button':'textbox'):el.tagName==='TEXTAREA'?'textbox':el.tagName==='SELECT'?'combobox':el.tagName==='H1'||el.tagName==='H2'||el.tagName==='H3'||el.tagName==='H4'?'heading':el.tagName==='IMG'?'image':'generic');
      const nameOf = (el) => (el.getAttribute('aria-label') || el.getAttribute('placeholder') || (el.tagName==='INPUT' ? (el.value || '') : (el.innerText || '')) || '').trim().replace(/\\s+/g,' ').slice(0,160);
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
    }`, [args.depth || 8])
    snap = JSON.parse(snap)
    const lines = snap.elements.map(e => `${e.ref} ${e.role} ${JSON.stringify(e.name)}${e.level ? ' [level=' + e.level + ']' : ''}${e.type ? ' type=' + e.type : ''}${e.value !== undefined && e.value !== '' ? ' value=' + JSON.stringify(e.value) : ''}${e.href ? ' href=' + e.href : ''}`)
    return { content: `Page: ${snap.title} (${snap.url})\n` + lines.join('\n'), data: { url: snap.url, title: snap.title, elements: snap.elements } }
  },
  async find(args) {
    const b = await getBidi(); const s = await getSession(args.context_id); const c = tabOf(s)
    const text = String(args.text || '')
    const re = args.regex ? new RegExp(text, 'i') : null
    let items = []
    try { items = JSON.parse(await evalIn(b, c, `function(maxDepth, text, regexSrc) {
      const found = []; const re = regexSrc ? new RegExp(regexSrc, 'i') : null;
      for (const el of document.querySelectorAll('[data-ai-ref]')) { const name=(el.innerText||el.value||el.getAttribute('aria-label')||'').trim().slice(0,160); if (re ? re.test(name) : name.toLowerCase().includes(text.toLowerCase())) found.push({ref: el.getAttribute('data-ai-ref'), role: el.getAttribute('role') || el.tagName.toLowerCase(), name}); }
      return JSON.stringify(found);
    }`, [8, text, args.regex ? text : ''])) } catch { items = [] }
    // if no refs yet, take a snapshot first
    let list = items
    if (!list.length) {
      const snap = await TOOLS.snapshot({ context_id: args.context_id, depth: 8 })
      const els = snap.data.elements || []
      list = els.filter(e => re ? re.test(e.name || '') : (e.name || '').toLowerCase().includes(text.toLowerCase()))
    }
    return { content: list.map(i => `${i.ref} ${i.role} ${JSON.stringify(i.name)}`).join('\n') || 'no matches', data: { matches: list } }
  },
  async wait_for(args) {
    const b = await getBidi(); const s = await getSession(args.context_id); const c = tabOf(s)
    const timeout = (args.time ?? 10) * 1000
    if (args.text) {
      const r = await evalIn(b, c, `async function(t, timeout){ const start=Date.now(); while(Date.now()-start<timeout){ if((document.body?.innerText||'').includes(t)) return true; await new Promise(r=>setTimeout(r,150)); } return false }`, [args.text, timeout])
      if (!r) throw new Error('text did not appear: ' + args.text)
    } else if (args.textGone) {
      const r = await evalIn(b, c, `async function(t, timeout){ const start=Date.now(); while(Date.now()-start<timeout){ if(!(document.body?.innerText||'').includes(t)) return true; await new Promise(r=>setTimeout(r,150)); } return false }`, [args.textGone, timeout])
      if (!r) throw new Error('text did not disappear: ' + args.textGone)
    } else {
      await new Promise(r => setTimeout(r, timeout))
    }
    return { content: 'wait condition satisfied', data: { ok: true } }
  },
  async resize(args) {
    const b = await getBidi(); const s = await getSession(args.context_id); const c = tabOf(s)
    await b.send('browsingContext.setViewport', { context: c, viewport: { width: args.width, height: args.height } })
    return { content: `viewport set to ${args.width}x${args.height}`, data: { width: args.width, height: args.height } }
  },
  async tabs(args) {
    const b = await getBidi(); const s = await getSession(args.context_id)
    const act = args.action || 'list'
    const tree = await b.send('browsingContext.getTree', {})
    const mine = (tree.contexts || []).filter(c => c.userContext === s.userContext)
    s.tabs = mine.map(c => c.context)
    if (act === 'list') return { content: mine.map((c, i) => `${i}: ${c.url}`).join('\n'), data: { tabs: mine.map((c, i) => ({ index: i, url: c.url, active: c.context === s.active })) } }
    if (act === 'new') {
      const tab = await b.send('browsingContext.create', { type: 'tab', userContext: s.userContext })
      s.tabs.push(tab.context); s.active = tab.context
      if (args.url) await b.send('browsingContext.navigate', { context: tab.context, url: args.url, wait: 'complete' })
      const url = await evalIn(b, tab.context, `function(){ return location.href }`)
      return { content: `opened tab ${s.tabs.length - 1} ${url}`, data: { index: s.tabs.length - 1, url } }
    }
    if (act === 'select') {
      const c = mine[args.index].context
      s.active = c
      await b.send('browsingContext.activate', { context: c })
      return { content: `selected tab ${args.index}: ${mine[args.index].url}`, data: { url: mine[args.index].url } }
    }
    if (act === 'close') {
      const i = args.index ?? (mine.length - 1)
      if (mine.length <= 1) throw new Error('cannot close last tab')
      await b.send('browsingContext.close', { context: mine[i].context })
      s.tabs = s.tabs.filter(x => x !== mine[i].context)
      s.active = s.tabs[s.tabs.length - 1]
      return { content: `closed tab ${i}`, data: { closed: i } }
    }
    throw new Error('unknown tabs action: ' + act)
  },
  async click(args) {
    const b = await getBidi(); const s = await getSession(args.context_id); const c = tabOf(s)
    const el = await resolveElement(b, c, args.target)
    const button = args.button || 'left'
    const btnNum = button === 'right' ? 2 : button === 'middle' ? 1 : 0
    const ops = [{ type: 'pointerMove', x: 0, y: 0, origin: { type: 'element', element: el } }]
    if (args.doubleClick) { ops.push({ type: 'pointerDown', button: btnNum }, { type: 'pointerUp', button: btnNum }, { type: 'pointerDown', button: btnNum }, { type: 'pointerUp', button: btnNum }) }
    else { ops.push({ type: 'pointerDown', button: btnNum }, { type: 'pointerUp', button: btnNum }) }
    try {
      await b.send('input.performActions', { context: c, actions: [{ type: 'pointer', id: 'mouse', parameters: { pointerType: 'mouse' }, actions: ops }] })
    } catch (e) {
      // fallback to a DOM click
      await b.send('script.callFunction', { functionDeclaration: 'function(el){ el.click(); }', target: { context: c }, arguments: [{ sharedId: el }], awaitPromise: true, resultOwnership: 'none' })
    }
    const url = await evalIn(b, c, `function(){ return location.href }`)
    return { content: `clicked ${args.target}`, data: { url } }
  },
  async type(args) {
    const b = await getBidi(); const s = await getSession(args.context_id); const c = tabOf(s)
    const el = await resolveElement(b, c, args.target)
    // focus + select all + insert text via input actions, then verify via JS value
    await b.send('script.callFunction', { functionDeclaration: 'function(el){ el.focus(); if(el.select) el.select(); }', target: { context: c }, arguments: [{ sharedId: el }], awaitPromise: true, resultOwnership: 'none' })
    const text = String(args.text ?? '')
    if (text) {
      await b.send('input.performActions', { context: c, actions: [{ type: 'key', id: 'kbd', actions: [{ type: 'keyDown', value: text[0] }, { type: 'keyUp', value: text[0] }] }] }).catch(() => {})
    }
    // reliable fill via JS dispatch (works for React/Vue controlled inputs too)
    await b.send('script.callFunction', {
      functionDeclaration: `function(el, text){ const proto = el.tagName==='TEXTAREA' ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype; const setter = Object.getOwnPropertyDescriptor(proto, 'value')?.set; if (setter) setter.call(el, text); else el.value = text; el.dispatchEvent(new Event('input', {bubbles:true})); el.dispatchEvent(new Event('change', {bubbles:true})); }`,
      target: { context: c }, arguments: [{ sharedId: el }, rv(text)], awaitPromise: true, resultOwnership: 'none',
    })
    if (args.submit) {
      await b.send('script.callFunction', { functionDeclaration: `function(el){ const form = el.form; if (form && form.requestSubmit) form.requestSubmit(); else el.dispatchEvent(new KeyboardEvent('keydown', {key:'Enter', bubbles:true})); }`, target: { context: c }, arguments: [{ sharedId: el }], awaitPromise: true, resultOwnership: 'none' })
      await new Promise(r => setTimeout(r, 300))
    }
    const url = await evalIn(b, c, `function(){ return location.href }`)
    return { content: `typed into ${args.target}${args.submit ? ' and submitted' : ''}`, data: { url } }
  },
  async hover(args) {
    const b = await getBidi(); const s = await getSession(args.context_id); const c = tabOf(s)
    const el = await resolveElement(b, c, args.target)
    await b.send('input.performActions', { context: c, actions: [{ type: 'pointer', id: 'mouse', parameters: { pointerType: 'mouse' }, actions: [{ type: 'pointerMove', x: 0, y: 0, origin: { type: 'element', element: el } }] }] })
    return { content: `hovered ${args.target}`, data: { url: await evalIn(b, c, `function(){ return location.href }`) } }
  },
  async select_option(args) {
    const b = await getBidi(); const s = await getSession(args.context_id); const c = tabOf(s)
    const el = await resolveElement(b, c, args.target)
    const vals = Array.isArray(args.values) ? args.values : [args.values]
    const chosen = await b.send('script.callFunction', {
      functionDeclaration: `function(el, vals){ const out=[]; for (const o of el.options) { if (vals.includes(o.value) || vals.includes(o.text)) { o.selected = true; out.push(o.value); } } el.dispatchEvent(new Event('change', {bubbles:true})); return out; }`,
      target: { context: c }, arguments: [{ sharedId: el }, rv(vals)], awaitPromise: true, resultOwnership: 'none',
    })
    return { content: `selected ${JSON.stringify(chosen.result?.value ?? vals)}`, data: { selected: chosen.result?.value ?? vals } }
  },
  async press_key(args) {
    const b = await getBidi(); const s = await getSession(args.context_id); const c = tabOf(s)
    const key = String(args.key)
    const parts = key.split('+')
    const mods = parts.slice(0, -1).map(m => ({ ctrl: '\uE009', control: '\uE009', alt: '\uE00A', shift: '\uE008', meta: '\uE03D' }[m.toLowerCase()] || m))
    const k = parts[parts.length - 1]
    const keyMap = { Enter: '\uE007', Tab: '\uE004', Escape: '\uE00C', Backspace: '\uE003', Delete: '\uE017', ArrowUp: '\uE013', ArrowDown: '\uE015', ArrowLeft: '\uE012', ArrowRight: '\uE014', Home: '\uE011', End: '\uE010', PageUp: '\uE00E', PageDown: '\uE00F', Space: ' ' }
    const val = keyMap[k] || k
    const actions = []
    for (const m of mods) actions.push({ type: 'keyDown', value: m })
    actions.push({ type: 'keyDown', value: val }, { type: 'keyUp', value: val })
    for (const m of mods.reverse()) actions.push({ type: 'keyUp', value: m })
    await b.send('input.performActions', { context: c, actions: [{ type: 'key', id: 'kbd', actions }] })
    return { content: `pressed ${key}`, data: { url: await evalIn(b, c, `function(){ return location.href }`) } }
  },
  async drag(args) {
    const b = await getBidi(); const s = await getSession(args.context_id); const c = tabOf(s)
    const a = await resolveElement(b, c, args.startTarget)
    const z = await resolveElement(b, c, args.endTarget)
    await b.send('input.performActions', { context: c, actions: [{ type: 'pointer', id: 'mouse', parameters: { pointerType: 'mouse' }, actions: [
      { type: 'pointerMove', x: 0, y: 0, origin: { type: 'element', element: a } },
      { type: 'pointerDown', button: 0 },
      { type: 'pointerMove', x: 0, y: 0, origin: { type: 'element', element: z } },
      { type: 'pointerUp', button: 0 },
    ] }] })
    return { content: `dragged ${args.startTarget} -> ${args.endTarget}`, data: { url: await evalIn(b, c, `function(){ return location.href }`) } }
  },
  async fill_form(args) {
    const b = await getBidi(); const s = await getSession(args.context_id); const c = tabOf(s)
    for (const f of args.fields || []) {
      const el = await resolveElement(b, c, f.target)
      if (f.type === 'checkbox' || f.type === 'radio') {
        const want = f.value === true || f.value === 'true'
        await b.send('script.callFunction', { functionDeclaration: `function(el, want){ if (!!el.checked !== want) el.click(); }`, target: { context: c }, arguments: [{ sharedId: el }, rv(want)], awaitPromise: true, resultOwnership: 'none' })
      } else if (f.type === 'select') {
        await b.send('script.callFunction', { functionDeclaration: `function(el, v){ el.value = v; el.dispatchEvent(new Event('change', {bubbles:true})); }`, target: { context: c }, arguments: [{ sharedId: el }, rv(String(f.value ?? ''))], awaitPromise: true, resultOwnership: 'none' })
      } else {
        await b.send('script.callFunction', { functionDeclaration: `function(el, text){ const proto = el.tagName==='TEXTAREA' ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype; const setter = Object.getOwnPropertyDescriptor(proto, 'value')?.set; if (setter) setter.call(el, text); else el.value = text; el.dispatchEvent(new Event('input', {bubbles:true})); el.dispatchEvent(new Event('change', {bubbles:true})); }`, target: { context: c }, arguments: [{ sharedId: el }, rv(String(f.value ?? ''))], awaitPromise: true, resultOwnership: 'none' })
      }
    }
    return { content: `filled ${args.fields?.length || 0} field(s)`, data: { url: await evalIn(b, c, `function(){ return location.href }`) } }
  },
  async handle_dialog(args) {
    const b = await getBidi(); const s = await getSession(args.context_id); const c = tabOf(s)
    // set policy for the next prompt; if a prompt is already open, handle now
    promptPolicy.set(s.userContext, { accept: !!args.accept, text: args.promptText || '' })
    const open = await b.send('script.evaluate', { expression: '1', target: { context: c }, awaitPromise: true, resultOwnership: 'none' }).then(() => null).catch(() => null)
    void open
    return { content: 'next dialog will be ' + (args.accept ? 'accepted' : 'dismissed'), data: { accept: !!args.accept } }
  },
  async evaluate(args) {
    return submitScript('evaluate', args, async (b, c) => {
      const fnStr = String(args.function || '')
      const expr = fnStr.trim().startsWith('function') || fnStr.includes('=>') ? `(${fnStr})()` : fnStr
      const r = await b.send('script.evaluate', { expression: expr, target: { context: c }, awaitPromise: true, resultOwnership: 'none' })
      if (r.type === 'exception') throw new Error(r.exceptionDetails?.text || 'evaluate exception')
      return plain(r.result)
    })
  },
  async run_code(args) {
    return submitScript('run-code', args, async (b, c) => {
      // BiDi has no Playwright; run the snippet as async JS in the page. `page`
      // is a tiny compatibility shim over DOM; prefer real evaluate/click methods.
      const code = String(args.code || '')
      const expr = `(async () => { const page = { evaluate: (f) => Promise.resolve(typeof f === 'function' ? f() : eval(f)), title: () => document.title, url: () => location.href, setViewportSize: async (v) => { window.__viewport = v } }; const context = page; ${code} })()`
      const r = await b.send('script.evaluate', { expression: expr, target: { context: c }, awaitPromise: true, resultOwnership: 'none' })
      if (r.type === 'exception') throw new Error(r.exceptionDetails?.text || 'run_code exception')
      return plain(r.result)
    })
  },
  async job_result(args) {
    const j = jobs.get(String(args.job_id || ''))
    if (!j) throw new Error('unknown job_id: ' + args.job_id)
    if (j.status === 'running') return { content: `job ${j.id} still running`, data: { job_id: j.id, status: j.status, tool: j.tool, context_id: j.context_id } }
    if (j.status === 'error') return { content: `job ${j.id} failed: ${j.error}`, data: { job_id: j.id, status: j.status, tool: j.tool, context_id: j.context_id, error: j.error } }
    return { content: `job ${j.id} result: ` + (JSON.stringify(j.result) ?? 'null').slice(0, 4000), data: { job_id: j.id, status: j.status, tool: j.tool, context_id: j.context_id, result: j.result } }
  },
  async console_messages(args) {
    const s = await getSession(args.context_id)
    let arr = s.console
    if (args.level && args.level !== 'all') arr = arr.filter(c => c.type === args.level || (args.level === 'warning' && c.type === 'warn'))
    if (args.all === false) arr = arr.slice(-50)
    return { content: arr.map(c => `[${c.type}] ${c.text}`).join('\n') || 'no console messages', data: { messages: arr } }
  },
  async network_requests(args) {
    const s = await getSession(args.context_id)
    const arr = s.requests.filter(r => !args.static || !['image', 'stylesheet', 'font', 'script'].includes(r.resourceType))
    if (args.filter) { const re = new RegExp(args.filter, 'i'); const f = arr.filter(r => re.test(r.url)); return { content: f.map((r, i) => `${i} ${r.method} ${r.status ?? ''} ${r.url}`).join('\n'), data: { requests: f } } }
    return { content: arr.map((r, i) => `${i} ${r.method} ${r.status ?? ''} ${r.url}`).join('\n') || 'no requests', data: { requests: arr } }
  },
  async network_request(args) {
    const s = await getSession(args.context_id)
    const r = s.requests[args.index]; if (!r) throw new Error('request index out of range')
    if (args.part === 'headers') return { content: JSON.stringify(r.headers || {}), data: r.headers || {} }
    if (args.part === 'body') {
      // BiDi does not expose response bodies in events by default; re-fetch via page.
      return { content: '(body not collected by BiDi events; status ' + r.status + ')', data: { url: r.url, status: r.status, body: null } }
    }
    return { content: JSON.stringify(r), data: r }
  },
  async take_screenshot(args) {
    const b = await getBidi(); const s = await getSession(args.context_id); const c = tabOf(s)
    const format = args.type === 'jpeg' ? { type: 'image/jpeg', quality: 0.9 } : { type: 'image/png' }
    let res
    if (args.target) {
      const el = await resolveElement(b, c, args.target)
      res = await b.send('browsingContext.captureScreenshot', { context: c, origin: 'viewport', format })
      void el
    } else {
      res = await b.send('browsingContext.captureScreenshot', { context: c, origin: args.fullPage ? 'document' : 'viewport', format })
    }
    const buf = Buffer.from(res.data, 'base64')
    const ext = args.type === 'jpeg' ? 'jpg' : 'png'
    return { content: `screenshot captured (${ext}, ${buf.length} bytes)`, data: { bytes: buf.length, type: args.type || 'png' }, file: { name: 'screenshot.' + ext, base64: res.data, mime: 'image/' + (args.type === 'jpeg' ? 'jpeg' : 'png') } }
  },
  async pdf_save(args) {
    const b = await getBidi(); const s = await getSession(args.context_id); const c = tabOf(s)
    const res = await b.send('browsingContext.print', { context: c, background: args.printBackground !== false, landscape: !!args.landscape, format: args.format || 'A4', margin: { top: 1, bottom: 1, left: 1, right: 1 } })
    const buf = Buffer.from(res.data, 'base64')
    return { content: `pdf captured (${buf.length} bytes)`, data: { bytes: buf.length }, file: { name: 'page.pdf', base64: res.data, mime: 'application/pdf' } }
  },
  async file_upload(args) {
    const b = await getBidi(); const s = await getSession(args.context_id); const c = tabOf(s)
    const files = Array.isArray(args.files) ? args.files : []
    const local = []
    const dir = fs.mkdtempSync(path.join('/tmp', 'pw-upload-'))
    for (const f of files) {
      const p = path.join(dir, (f.name || 'file').replace(/[^\w.\-]/g, '_'))
      fs.writeFileSync(p, Buffer.from(f.base64 || '', 'base64'))
      local.push(p)
    }
    const el = await resolveElement(b, c, args.target || 'input[type=file]')
    await b.send('input.setFiles', { context: c, element: el, files: local })
    return { content: `uploaded ${local.length} file(s)`, data: { count: local.length } }
  },
  async drop(args) {
    const b = await getBidi(); const s = await getSession(args.context_id); const c = tabOf(s)
    const el = await resolveElement(b, c, args.target)
    await b.send('script.callFunction', {
      functionDeclaration: `function(el, files) { const dt = new DataTransfer(); for (const f of files) { const bin=atob(f.base64||''); const arr=new Uint8Array(bin.length); for (let i=0;i<bin.length;i++) arr[i]=bin.charCodeAt(i); dt.items.add(new File([arr], f.name||'file')); } el.dispatchEvent(new DragEvent('drop', {dataTransfer: dt, bubbles:true, cancelable:true})); }`,
      target: { context: c }, arguments: [{ sharedId: el }, rv(args.paths || [])], awaitPromise: true, resultOwnership: 'none',
    })
    return { content: 'dropped', data: { count: args.paths?.length || 0 } }
  },
  async storage_state(args) {
    const b = await getBidi(); const s = await getSession(args.context_id); const c = tabOf(s)
    const cookies = await b.send('storage.getCookies', { partition: { type: 'storageKey', userContext: s.userContext } }).then(r => r.cookies || []).catch(() => [])
    const ls = JSON.parse(await evalIn(b, c, `function(){ const out=[]; for (let i=0;i<localStorage.length;i++){ const k=localStorage.key(i); out.push({name:k,value:localStorage.getItem(k)}) } return JSON.stringify({origin: location.origin, localStorage: out}) }`))
    return { content: JSON.stringify({ cookies, origins: [ls] }).slice(0, 4000), data: { cookies, origins: [ls] } }
  },
  async set_storage_state(args) {
    const b = await getBidi(); const s = await getSession(args.context_id); const c = tabOf(s)
    const st = args.state || {}
    if (Array.isArray(st.cookies) && st.cookies.length) await b.send('storage.setCookies', { cookies: st.cookies, partition: { type: 'storageKey', userContext: s.userContext } }).catch(() => {})
    for (const o of st.origins || []) {
      await b.send('browsingContext.navigate', { context: c, url: o.origin, wait: 'complete' }).catch(() => {})
      try { await evalIn(b, c, `function(items){ for (const it of items) localStorage.setItem(it[0], it[1]) }`, [(o.localStorage || []).map(x => [x.name, x.value])]) } catch {}
    }
    return { content: 'storage state applied', data: { ok: true } }
  },
}

// BiDi-native method names (also accept the previous names as aliases).
const ALIASES = {
  'job-result': 'job_result', 'job-result-get': 'job_result',
  'browsing-context-create': 'create_context',
  'browsing-context-close': 'close_context',
  'browsing-context-list': 'list_contexts',
  'browsing-context-navigate': 'navigate',
  'browsing-context-traverse-history': 'navigate_back',
  'browsing-context-set-viewport': 'resize',
  'browsing-context-tabs': 'tabs',
  'browsing-context-handle-user-prompt': 'handle_dialog',
  'browsing-context-capture-screenshot': 'take_screenshot',
  'browsing-context-print': 'pdf_save',
  'input-click': 'click',
  'input-type': 'type',
  'input-hover': 'hover',
  'input-select-option': 'select_option',
  'input-press-key': 'press_key',
  'input-drag': 'drag',
  'input-fill-form': 'fill_form',
  'input-set-files': 'file_upload',
  'input-drop': 'drop',
  'script-evaluate': 'evaluate',
  'script-call-function': 'run_code',
  'page-snapshot': 'snapshot',
  'page-find': 'find',
  'page-wait-for': 'wait_for',
  'log-entries': 'console_messages',
  'network-request-list': 'network_requests',
  'network-request-get': 'network_request',
  'storage-state-get': 'storage_state',
  'storage-state-set': 'set_storage_state',
  'create-context': 'create_context', 'close-context': 'close_context', 'list-contexts': 'list_contexts',
  'navigate': 'navigate', 'navigate-back': 'navigate_back', 'wait-for': 'wait_for', 'resize': 'resize',
  'tabs': 'tabs', 'click': 'click', 'type': 'type', 'hover': 'hover', 'select-option': 'select_option',
  'press-key': 'press_key', 'drag': 'drag', 'fill-form': 'fill_form', 'handle-dialog': 'handle_dialog',
  'evaluate': 'evaluate', 'run-code': 'run_code', 'take-screenshot': 'take_screenshot', 'pdf-save': 'pdf_save',
  'file-upload': 'file_upload', 'drop': 'drop', 'set-storage-state': 'set_storage_state',
  'snapshot': 'snapshot', 'find': 'find', 'console-messages': 'console_messages',
  'network-requests': 'network_requests', 'network-request': 'network_request', 'storage-state': 'storage_state',
}
function normalizeArgs(args) {
  args = args || {}
  if (args.user_context && !args.context_id) { args.context_id = args.user_context; delete args.user_context }
  return args
}
function lookupTool(name) {
  const n = String(name || '')
  const key = ALIASES[n] || n.replace(/-/g, '_')
  return TOOLS[key] || TOOLS[n] || null
}

function reap() {
  const now = Date.now()
  for (const [id, s] of sessions) if (now - s.lastUsed > IDLE_MS) closeSession(id)
  while (sessions.size > MAX_CONTEXTS) {
    let oldest = null, oid = null
    for (const [id, s] of sessions) if (!oldest || s.lastUsed < oldest.lastUsed) { oldest = s; oid = id }
    if (!oid) break
    closeSession(oid)
  }
}
setInterval(reap, 30000).unref()

const server = http.createServer(async (req, res) => {
  if (req.method === 'GET' && req.url === '/healthz') {
    let ready = true
    try { await getBidi() } catch (e) { ready = false }
    res.writeHead(200, { 'content-type': 'application/json' }); res.end(JSON.stringify({ ok: true, protocol: 'webdriver-bidi', ready, contexts: sessions.size })); return
  }
  if (req.method === 'POST' && req.url === '/tool') {
    let body = ''
    for await (const c of req) body += c
    let out
    try {
      const j = JSON.parse(body || '{}')
      const name = String(j.tool || '')
      const fn = lookupTool(name)
      if (!fn) throw new Error('unknown tool ' + name)
      const a = normalizeArgs(j.args || {})
      out = await fn(a)
      if (out && typeof out.content === 'string') out.content = localizeContent(a.lang, out.content)
      out.ok = true
    } catch (e) {
      out = { ok: false, error: String(e?.message || e) }
    }
    res.writeHead(200, { 'content-type': 'application/json' })
    res.end(JSON.stringify(out))
    return
  }
  if (req.method === 'GET' && req.url.startsWith('/events')) {
    const u = new URL(req.url, 'http://x')
    const after = Number(u.searchParams.get('after') || 0)
    const evs = eventLog.filter(e => e.seq > after)
    const last = evs.length ? evs[evs.length - 1].seq : after
    res.writeHead(200, { 'content-type': 'application/json' })
    res.end(JSON.stringify({ events: evs, last }))
    return
  }
  res.writeHead(404); res.end('not found')
})

server.listen(PORT, '127.0.0.1', () => console.log('playwright sidecar (webdriver-bidi) listening on', PORT, 'chromedriver', CHROMEDRIVER))
