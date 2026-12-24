// Node sidecar owning the browser (playwright-core). One HTTP endpoint: POST /tool
// {tool, args, imagePath?} -> {ok, content, data?, file?: {name, base64, mime}}.
// Contexts are keyed by context_id (one per browser resource). Idle reaping.
import http from 'node:http'
import { chromium } from 'playwright-core'
import fs from 'node:fs'

const PORT = Number(process.argv[2] || process.env.PW_SIDECAR_PORT || 9222)
const IDLE_MS = Number(process.env.PW_IDLE_MS || 600000)
const MAX_CONTEXTS = Number(process.env.PW_MAX_CONTEXTS || 8)

const browser = await chromium.launch({
  headless: true,
  args: ['--no-sandbox', '--disable-dev-shm-usage'],
})

/** context_id -> { context, pages: Page[], active: number, lastUsed: number, dialogQueue: [], console: [], requests: [] } */
const sessions = new Map()
let seq = 0
function newContextId() { return 'ctx_' + (++seq) + '_' + Date.now().toString(36) }

function reap() {
  const now = Date.now()
  for (const [id, s] of sessions) {
    if (now - s.lastUsed > IDLE_MS) { closeSession(id) }
  }
  while (sessions.size > MAX_CONTEXTS) {
    let oldest = null, oid = null
    for (const [id, s] of sessions) if (!oldest || s.lastUsed < oldest.lastUsed) { oldest = s; oid = id }
    if (!oid) break
    closeSession(oid)
  }
}
setInterval(reap, 30000).unref()

async function closeSession(id) {
  const s = sessions.get(id)
  if (!s) return false
  sessions.delete(id)
  try { await s.context.close() } catch {}
  return true
}

async function getSession(id) {
  const s = sessions.get(id)
  if (!s) throw new Error('unknown context_id ' + id + ' (call create_context first)')
  s.lastUsed = Date.now()
  return s
}

function pageOf(s, pageIndex = 0) {
  const p = s.pages[pageIndex] ?? s.pages[s.pages.length - 1]
  if (!p) throw new Error('no page in context')
  return p
}

/** Resolve a target: snapshot ref (e.g. e12) or a Playwright selector. */
function locator(page, target) {
  if (!target) throw new Error('target/selector is required')
  // ref from snapshot: tagged on the element as data-ai-ref
  if (/^e\d+$/.test(String(target))) return page.locator(`[data-ai-ref="${target}"]`)
  return page.locator(String(target))
}

// Snapshot uses Chromium's REAL accessibility tree via CDP
// (Accessibility.getFullAXTree) — Playwright exposes it through a CDP session.
// Playwright's high-level page.accessibility was removed in recent versions, so
// we talk CDP directly; the returned AX nodes carry backendDOMNodeId, which we
// resolve to DOM elements to tag them with data-ai-ref (so locators can use the
// ref). No framework JS is injected into the site; the only script is the
// CDP Runtime.callFunctionOn that sets the attribute + reads a few fields.
async function a11yTree(page, context) {
  const cdp = await context.newCDPSession(page)
  try {
    const { nodes } = await cdp.send('Accessibility.getFullAXTree')
    const byId = new Map()
    for (const n of nodes) byId.set(n.nodeId, n)
    // children index
    const children = new Map()
    for (const n of nodes) {
      for (const cid of n.childIds || []) {
        if (!children.has(n.nodeId)) children.set(n.nodeId, [])
        children.get(n.nodeId).push(byId.get(cid))
      }
    }
    const INTERACTIVE = new Set(['button','link','textbox','searchbox','checkbox','radio','combobox','listbox','menuitem','tab','switch','slider'])
    const lines = []
    const elements = []
    let refN = 0
    const INTERESTING = new Set(['button','link','textbox','searchbox','checkbox','radio','combobox','listbox','heading','menuitem','tab','switch','slider','image','StaticText'])
    async function tag(node) {
      if (!node.backendDOMNodeId) return null
      try {
        const { object } = await cdp.send('DOM.resolveNode', { backendNodeId: node.backendDOMNodeId })
        const { result } = await cdp.send('Runtime.callFunctionOn', {
          objectId: object.objectId,
          returnByValue: true,
          functionDeclaration: `function () {
            const el = this; const tag = el.tagName ? el.tagName.toLowerCase() : ''
            return { tag, href: el.getAttribute ? el.getAttribute('href') : null, type: el.getAttribute ? el.getAttribute('type') : null, value: 'value' in el ? el.value : undefined }
          }`,
        })
        return result.value || {}
      } catch { return null }
    }
    async function walk(node, depth) {
      if (!node) return
      const role = node.role?.value || ''
      const name = (node.name?.value || '').trim()
      const value = node.value?.value
      let ref = ''
      if (INTERESTIVE_HAS(role) || (role === 'generic' && node.backendDOMNodeId)) {
        // tag only interactive-ish roles
      }
      if (INTERACTIVE.has(role)) {
        const info = await tag(node)
        if (info) {
          refN++
          ref = 'e' + refN
          const obj = await cdp.send('DOM.resolveNode', { backendNodeId: node.backendDOMNodeId }).catch(() => null)
          if (obj?.object?.objectId) {
            await cdp.send('Runtime.callFunctionOn', {
              objectId: obj.object.objectId, returnByValue: true,
              functionDeclaration: `function (ref) { this.setAttribute('data-ai-ref', ref); return true }`,
              arguments: [{ value: ref }],
            }).catch(() => {})
          }
          elements.push({ ref, role, name, tag: info.tag, type: info.type || undefined, value: value ?? info.value, href: info.href || undefined })
        }
      } else if (INTERESTING.has(role) && (name || value !== undefined)) {
        elements.push({ ref: '', role, name, value: value ?? undefined })
      }
      if (role && (INTERESTING.has(role) || INTERACTIVE.has(role)) && (name || value !== undefined || ref)) {
        const pad = '  '.repeat(Math.min(depth, 8))
        lines.push(`${pad}${role}${name ? ' ' + JSON.stringify(name) : ''}${value !== undefined && value !== '' ? ' value=' + JSON.stringify(value) : ''}${ref ? ' [' + ref + ']' : ''}`)
      }
      for (const c of children.get(node.nodeId) || []) await walk(c, depth + (role && (INTERESTING.has(role) || INTERACTIVE.has(role)) ? 1 : 0))
    }
    await walk(nodes.find(n => !n.parentId), 0)
    return { lines, elements }
  } finally {
    await cdp.detach().catch(() => {})
  }
}
function INTERESTIVE_HAS() { return false }

async function snapshot(page, context, depth) {
  const { lines, elements } = await a11yTree(page, context)
  return { content: lines.join('\n'), elements }
}

const TOOLS = {
  async create_context(args) {
    const ctx = await browser.newContext({
      viewport: args.width && args.height ? { width: args.width, height: args.height } : undefined,
      ignoreHTTPSErrors: true,
    })
    const page = await ctx.newPage()
    const id = newContextId()
    const s = { context: ctx, pages: [page], active: 0, lastUsed: Date.now(), dialogQueue: [], console: [], requests: [], dialogs: [] }
    ctx.on('console', m => s.console.push({ type: m.type(), text: m.text().slice(0, 2000), at: Date.now() }))
    page.on('request', r => s.requests.push({ url: r.url(), method: r.method(), resourceType: r.resourceType(), at: Date.now() }))
    page.on('requestfinished', async r => {
      try { const resp = await r.response(); if (resp) { const rec = s.requests.find(x => x.url === r.url()); if (rec) rec.status = resp.status() } } catch {}
    })
    await page.goto('about:blank')
    sessions.set(id, s)
    return { content: `browser context created: ${id}`, data: { context_id: id } }
  },
  async close_context(args) {
    if (args.all || !args.context_id) {
      for (const id of [...sessions.keys()]) await closeSession(id)
      return { content: 'all browser contexts closed', data: { closed: 'all' } }
    }
    const ok = await closeSession(args.context_id)
    return { content: ok ? 'context closed: ' + args.context_id : 'unknown context: ' + args.context_id, data: { closed: args.context_id, ok } }
  },
  async navigate(args) {
    const s = await getSession(args.context_id); const p = pageOf(s)
    const resp = await p.goto(args.url, { waitUntil: 'domcontentloaded', timeout: args.timeout || 30000 })
    return { content: `navigated to ${p.url()} (status ${resp?.status() ?? '?'})`, data: { url: p.url(), status: resp?.status(), title: await p.title() } }
  },
  async navigate_back(args) {
    const s = await getSession(args.context_id); const p = pageOf(s)
    await p.goBack({ waitUntil: 'domcontentloaded' })
    return { content: `back to ${p.url()}`, data: { url: p.url(), title: await p.title() } }
  },
  async snapshot(args) {
    const s = await getSession(args.context_id); const p = pageOf(s)
    const snap = await snapshot(p, s.context, args.depth)
    const text = `Page: ${await p.title()} (${p.url()})\n` + snap.content
    return { content: text, data: { url: p.url(), title: await p.title(), elements: snap.elements } }
  },
  async find(args) {
    const s = await getSession(args.context_id); const p = pageOf(s)
    const re = args.regex ? new RegExp(args.text, 'i') : null
    const snap = await snapshot(p, s.context, 8)
    const items = snap.elements.filter(i => re ? re.test(i.name || '') : (i.name || '').toLowerCase().includes(String(args.text).toLowerCase()))
    return { content: items.map(i => `${i.ref} ${i.role} ${JSON.stringify(i.name)}`).join('\n') || 'no matches', data: { matches: items } }
  },
  async wait_for(args) {
    const s = await getSession(args.context_id); const p = pageOf(s)
    const timeout = (args.time || 10) * 1000
    if (args.text) await p.getByText(args.text).first().waitFor({ state: 'visible', timeout })
    else if (args.textGone) await p.getByText(args.textGone).first().waitFor({ state: 'hidden', timeout })
    else await p.waitForTimeout(timeout)
    return { content: 'wait condition satisfied', data: { ok: true } }
  },
  async resize(args) {
    const s = await getSession(args.context_id); const p = pageOf(s)
    await p.setViewportSize({ width: args.width, height: args.height })
    return { content: `viewport set to ${args.width}x${args.height}`, data: { width: args.width, height: args.height } }
  },
  async tabs(args) {
    const s = await getSession(args.context_id)
    const act = args.action || 'list'
    if (act === 'list') return { content: s.pages.map((p, i) => `${i}: ${p.url()}`).join('\n'), data: { tabs: s.pages.map((p, i) => ({ index: i, url: p.url() })) } }
    if (act === 'new') {
      const p = await s.context.newPage(); s.pages.push(p)
      if (args.url) await p.goto(args.url, { waitUntil: 'domcontentloaded' })
      return { content: `opened tab ${s.pages.length - 1} ${p.url()}`, data: { index: s.pages.length - 1, url: p.url() } }
    }
    if (act === 'select') {
      const p = s.pages[args.index]; if (!p) throw new Error('tab index out of range')
      s.pages = [p, ...s.pages.filter(x => x !== p)]
      await p.bringToFront()
      return { content: `selected tab ${args.index}: ${p.url()}`, data: { url: p.url() } }
    }
    if (act === 'close') {
      const i = args.index ?? s.pages.length - 1
      const p = s.pages[i]; if (!p || s.pages.length <= 1) throw new Error('cannot close last tab')
      await p.close(); s.pages.splice(i, 1)
      return { content: `closed tab ${i}`, data: { closed: i } }
    }
    throw new Error('unknown tabs action: ' + act)
  },
  async click(args) {
    const s = await getSession(args.context_id); const p = pageOf(s)
    const loc = locator(p, args.target)
    await loc.click({ button: args.button || 'left', clickCount: args.doubleClick ? 2 : 1, modifiers: Array.isArray(args.modifiers) ? args.modifiers : undefined, timeout: 5000 })
    return { content: `clicked ${args.target}`, data: { url: p.url(), title: await p.title() } }
  },
  async type(args) {
    const s = await getSession(args.context_id); const p = pageOf(s)
    const loc = locator(p, args.target)
    await loc.fill(args.text ?? '', { timeout: 5000 })
    if (args.submit) await loc.press('Enter')
    return { content: `typed into ${args.target}${args.submit ? ' and submitted' : ''}`, data: { url: p.url() } }
  },
  async hover(args) {
    const s = await getSession(args.context_id); const p = pageOf(s)
    await locator(p, args.target).hover({ timeout: 5000 })
    return { content: `hovered ${args.target}`, data: { url: p.url() } }
  },
  async select_option(args) {
    const s = await getSession(args.context_id); const p = pageOf(s)
    const vals = Array.isArray(args.values) ? args.values : [args.values]
    const chosen = await locator(p, args.target).selectOption(vals, { timeout: 15000 })
    return { content: `selected ${JSON.stringify(chosen)}`, data: { selected: chosen } }
  },
  async press_key(args) {
    const s = await getSession(args.context_id); const p = pageOf(s)
    await p.keyboard.press(args.key)
    return { content: `pressed ${args.key}`, data: { url: p.url() } }
  },
  async drag(args) {
    const s = await getSession(args.context_id); const p = pageOf(s)
    await locator(p, args.startTarget).dragTo(locator(p, args.endTarget), { timeout: 15000 })
    return { content: `dragged ${args.startTarget} -> ${args.endTarget}`, data: { url: p.url() } }
  },
  async fill_form(args) {
    const s = await getSession(args.context_id); const p = pageOf(s)
    for (const f of args.fields || []) {
      const loc = locator(p, f.target)
      if (f.type === 'checkbox' || f.type === 'radio') { if (f.value === true || f.value === 'true') await loc.check(); else await loc.uncheck() }
      else if (f.type === 'select') await loc.selectOption(f.value)
      else await loc.fill(String(f.value ?? ''))
    }
    return { content: `filled ${args.fields?.length || 0} field(s)`, data: { url: p.url() } }
  },
  async handle_dialog(args) {
    const s = await getSession(args.context_id); const p = pageOf(s)
    // set up a one-shot handler for the next dialog
    p.once('dialog', async d => { if (args.accept) await d.accept(args.promptText || ''); else await d.dismiss() })
    return { content: 'next dialog will be ' + (args.accept ? 'accepted' : 'dismissed'), data: { accept: !!args.accept } }
  },
  async evaluate(args) {
    const s = await getSession(args.context_id); const p = pageOf(s)
    let out
    try { out = await p.evaluate(args.function) } catch (e1) { out = await p.evaluate(args.function.startsWith('(') ? args.function : '(' + args.function + ')') }
    const sOut = JSON.stringify(out === undefined ? null : out)
    return { content: 'evaluated: ' + (sOut === undefined ? 'null' : String(sOut).slice(0, 2000)), data: { result: out === undefined ? null : out } }
  },
  async run_code(args) {
    const s = await getSession(args.context_id); const p = pageOf(s)
    const fn = new Function('page', 'context', 'return (async () => { ' + args.code + ' })()')
    const out = await fn(p, s.context)
    const sOut = JSON.stringify(out === undefined ? null : out) || 'null'
    return { content: 'result: ' + sOut.slice(0, 4000), data: { result: out === undefined ? null : out } }
  },
  async console_messages(args) {
    const s = await getSession(args.context_id)
    let arr = s.console
    if (args.level && args.level !== 'all') arr = arr.filter(c => c.type === args.level)
    if (args.all === false) arr = arr.slice(-50)
    return { content: arr.map(c => `[${c.type}] ${c.text}`).join('\n') || 'no console messages', data: { messages: arr } }
  },
  async network_requests(args) {
    const s = await getSession(args.context_id)
    const arr = s.requests.filter(r => !args.static || !['image', 'stylesheet', 'font', 'script'].includes(r.resourceType))
    if (args.filter) { const re = new RegExp(args.filter, 'i'); return { content: JSON.stringify(arr.filter(r => re.test(r.url))), data: { requests: arr.filter(r => re.test(r.url)) } } }
    return { content: arr.map((r, i) => `${i} ${r.method} ${r.status ?? ''} ${r.url}`).join('\n') || 'no requests', data: { requests: arr } }
  },
  async network_request(args) {
    const s = await getSession(args.context_id); const p = pageOf(s)
    const r = s.requests[args.index]; if (!r) throw new Error('request index out of range')
    if (args.part === 'headers' || args.part === 'body') {
      const resp = await p.request.get(r.url)
      const body = args.part === 'body' ? (await resp.body()).toString('utf8').slice(0, 100000) : undefined
      return { content: JSON.stringify({ status: resp.status(), headers: resp.headers(), body }), data: { status: resp.status(), headers: resp.headers(), body } }
    }
    return { content: JSON.stringify(r), data: r }
  },
  async take_screenshot(args) {
    const s = await getSession(args.context_id); const p = pageOf(s)
    const type = args.type === 'jpeg' ? 'jpeg' : 'png'
    let buf
    if (args.target) buf = await locator(p, args.target).screenshot({ type })
    else buf = await p.screenshot({ type, fullPage: !!args.fullPage })
    return { content: `screenshot captured (${type}, ${buf.length} bytes)`, data: { bytes: buf.length, type }, file: { name: 'screenshot.' + (type === 'jpeg' ? 'jpg' : 'png'), base64: buf.toString('base64'), mime: 'image/' + type } }
  },
  async pdf_save(args) {
    const s = await getSession(args.context_id); const p = pageOf(s)
    const buf = await p.pdf({ landscape: !!args.landscape, printBackground: args.printBackground !== false, format: args.format || 'A4' })
    return { content: `pdf captured (${buf.length} bytes)`, data: { bytes: buf.length }, file: { name: 'page.pdf', base64: buf.toString('base64'), mime: 'application/pdf' } }
  },
  async file_upload(args) {
    const s = await getSession(args.context_id); const p = pageOf(s)
    const files = Array.isArray(args.files) ? args.files : []
    const local = []
    for (const f of files) {
      const tmp = '/tmp/pw-upload-' + Date.now() + '-' + Math.random().toString(36).slice(2) + '-' + (f.name || 'file')
      fs.writeFileSync(tmp, Buffer.from(f.base64 || '', 'base64'))
      local.push(tmp)
    }
    if (local.length === 0 && Array.isArray(args.paths)) local.push(...args.paths)
    const input = p.locator('input[type=file]').first()
    await input.setInputFiles(local, { timeout: 15000 })
    return { content: `uploaded ${local.length} file(s)`, data: { count: local.length } }
  },
  async drop(args) {
    const s = await getSession(args.context_id); const p = pageOf(s)
    const files = args.paths || []
    await locator(p, args.target).evaluate((el, files) => {
      const dt = new DataTransfer()
      for (const f of files) {
        const bin = atob(f.base64 || ''); const arr = new Uint8Array(bin.length)
        for (let i = 0; i < bin.length; i++) arr[i] = bin.charCodeAt(i)
        dt.items.add(new File([arr], f.name || 'file'))
      }
      el.dispatchEvent(new DragEvent('drop', { dataTransfer: dt, bubbles: true, cancelable: true }))
    }, files)
    return { content: 'dropped', data: { count: files.length } }
  },
  async storage_state(args) {
    const s = await getSession(args.context_id)
    const st = await s.context.storageState()
    return { content: JSON.stringify(st).slice(0, 4000), data: st }
  },
  async set_storage_state(args) {
    const s = await getSession(args.context_id)
    // apply cookies + localStorage via a fresh page
    const p = pageOf(s)
    if (args.state) {
      for (const c of args.state.cookies || []) { try { await s.context.addCookies([c]) } catch {} }
      for (const o of args.state.origins || []) {
        await p.goto(o.origin, { waitUntil: 'domcontentloaded' }).catch(() => {})
        await p.evaluate((items) => { for (const [k, v] of items) localStorage.setItem(k, v) }, o.localStorage.map(x => [x.name, x.value])).catch(() => {})
      }
    }
    return { content: 'storage state applied', data: { ok: true } }
  },
}

const server = http.createServer(async (req, res) => {
  if (req.method === 'GET' && req.url === '/healthz') {
    res.writeHead(200, { 'content-type': 'application/json' }); res.end(JSON.stringify({ ok: true, contexts: sessions.size })); return
  }
  if (req.method === 'POST' && req.url === '/tool') {
    let body = ''
    for await (const c of req) body += c
    let out
    try {
      const j = JSON.parse(body || '{}')
      const fn = TOOLS[j.tool]
      if (!fn) throw new Error('unknown tool ' + j.tool)
      out = await fn(j.args || {})
      out.ok = true
    } catch (e) {
      out = { ok: false, error: String(e?.message || e) }
    }
    res.writeHead(200, { 'content-type': 'application/json' })
    res.end(JSON.stringify(out))
    return
  }
  res.writeHead(404); res.end('not found')
})

server.listen(PORT, '127.0.0.1', () => console.log('playwright sidecar listening on', PORT, 'contexts max', MAX_CONTEXTS, 'idle ms', IDLE_MS))
