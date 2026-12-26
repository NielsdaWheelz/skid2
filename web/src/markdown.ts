type Block =
  | { kind: "p" | "h2" | "h3" | "blockquote" | "raw", text: string }
  | { kind: "pre", language: string, text: string }
  | { kind: "list", depth: number, marker: string, text: string }
  | { kind: "table", rows: string[][], alignments: string[] }

function indentWidth(prefix: string) {
  let n = 0
  for (const c of prefix) n += c === "\t" ? 4 - n % 4 : 1
  return n
}
function stripIndent(line: string, columns: number) {
  let i = 0, col = 0
  while (col < columns && (line[i] === " " || line[i] === "\t")) {
    col += line[i] === "\t" ? 4 - col % 4 : 1
    if (col <= columns) i++
  }
  return line.slice(i)
}

function cells(line: string, requirePipe = false) {
  const out: string[] = []
  let cell = ""
  for (let i = 0; i < line.length; i++) {
    const c = line[i]
    if (c === "|") { out.push(cell.trim()); cell = "" }
    else if (c === "\\" && i + 1 < line.length) cell += line[++i] === "|" ? "|" : "\\" + line[i]
    else cell += c
  }
  if (requirePipe && !out.length) return []
  out.push(cell.trim())
  if (!out[0]) out.shift()
  if (!out.at(-1)) out.pop()
  return out
}

const fence = /^( {0,3})(`{3,}(?=[^`]*$)|~{3,})(.*)$/
const heading = /^ {0,3}(#{1,6})(?:[ \t]+|$)(.*)$/
const quote = /^ {0,3}> ?(.*)$/
const list = /^[ \t]*(?:[-*+]|(\d+)[.)])(?:[ \t]+|$)/
const numeric = /^[+−-]?(?:[0-9]+(?:,[0-9]{3})*(?:\.[0-9]+)?|\.[0-9]+)%?$/

export function parseMarkdown(text: string) {
  const lines = text.split(/\r\n|[\n\r\v\f\u0085\u2028\u2029]/)
  if (!lines.at(-1)) lines.pop()
  const blocks: Block[] = [], contentIndents: number[] = [], paragraph: string[] = []
  let marker = ""
  function flush() {
    if (!paragraph.length) return
    const text = paragraph.join("\n")
    blocks.push(marker ? { kind: "list", depth: contentIndents.length - 1, marker, text } : { kind: "p", text })
    paragraph.length = 0
    marker = ""
  }
  for (let i = 0; i < lines.length;) {
    const line = lines[i++]
    if (!line.trim()) { flush(); continue }
    const indent = indentWidth(/^[ \t]*/.exec(line)![0])
    while (contentIndents.at(-1)! > indent) {
      if (marker) flush()
      contentIndents.pop()
    }
    const item = list.exec(line)
    if (item) {
      flush()
      marker = item[1] ? item[1] + "." : "–"
      contentIndents.push(indentWidth(item[0]))
      paragraph.push(line.slice(item[0].length))
      continue
    }
    const base = contentIndents.at(-1) ?? 0, local = stripIndent(line, base)
    const next = () => stripIndent(lines[i] ?? "", base)
    const open = fence.exec(local), h = heading.exec(local), q = quote.exec(local)
    if (open) {
      flush()
      const code: string[] = []
      while (i < lines.length) {
        const close = fence.exec(next())
        if (close?.[2].startsWith(open[2]) && !close[3].trim()) { i++; break }
        code.push(stripIndent(lines[i++], base + open[1].length))
      }
      blocks.push({ kind: "pre", language: open[3].trim().split(/\s+/, 1)[0], text: code.join("\n") })
    } else if (h) {
      flush()
      blocks.push({ kind: h[1].length < 3 ? "h2" : "h3", text: h[2].replace(/(?:^|[ \t]+)#+[ \t]*$/, "") })
    } else if (q) {
      flush()
      const rows = [q[1]]
      while (quote.test(next())) { rows.push(next().replace(quote, "$1")); i++ }
      blocks.push({ kind: "blockquote", text: rows.join("\n") })
    } else {
      const rules = next().includes("-") ? cells(next()) : []
      const titles = rules.length && rules.every(c => /^:?-+:?$/.test(c)) ? cells(local, !next().includes("|")) : []
      if (!titles.length || titles.length !== rules.length) { paragraph.push(marker ? local : line); continue }
      flush()
      i++
      const rows = [titles]
      while (next().trim() && ![fence, heading, quote, list].some(re => re.test(next()))) {
        rows.push(cells(next()))
        i++
      }
      // Count supplied cells before clipping even one oversize body row.
      const width = rows.reduce((w, r) => Math.max(w, r.length), 0)
      if (width > 12 || width * rows.length > 512)
        blocks.push({ kind: "raw", text: rows.map(r => r.join("\t")).join("\n") })
      else {
        for (const row of rows) if (row.length > rules.length) row.length = rules.length
        const alignments = rules.map((rule, col) => {
          const values = rows.slice(1).map(row => row[col]).filter(Boolean)
          if (rule.startsWith(":")) return rule.endsWith(":") ? "center" : "left"
          return rule.endsWith(":") || values.length && values.every(v => numeric.test(v)) ? "right" : "left"
        })
        blocks.push({ kind: "table", rows, alignments })
      }
    }
  }
  flush()
  return blocks
}

export function element<K extends keyof HTMLElementTagNameMap>(tag: K, text = "", cls = "") {
  const el = document.createElement(tag)
  if (cls) el.className = cls
  if (text) el.textContent = text
  return el
}

type Run = string | { tag: "a" | "code" | "strong" | "del" | "em", children: Run[], href?: string }
type Opener = { char: string, len: number, origLen: number, canClose: boolean, at: number }
export const parseInline = (text: string) => parseRuns(text, 16, new WeakMap<object, number>())
function parseRuns(text: string, depth: number, heights: WeakMap<object, number>): Run[] {
  if (!depth) return [text]
  const runs: Run[] = [], stack: Opener[] = [], bottom = new Map<string, number>()
  const height = (body: Run[]) => body.reduce((h, r) => typeof r === "string" ? h : Math.max(h, heights.get(r)!), 0)
  function push(run: Exclude<Run, string>, childHeight = height(run.children)) {
    heights.set(run, 1 + childHeight)
    runs.push(run)
  }
  const tokens = /\\([!-/:-@[-`{-~])|(`+)|\[([^\]\n]+)\]\(((?:[^()\s]|\([^()\s]*\))+)\)|\*+|_+|~~/gu
  let at = 0, m
  while ((m = tokens.exec(text))) {
    if (at < m.index) runs.push(text.slice(at, m.index))
    at = tokens.lastIndex
    if (m[1]) runs.push(m[1])
    else if (m[2]) {
      const close = new RegExp("(?<!`)`{" + m[2].length + "}(?!`)", "g")
      close.lastIndex = at
      const end = close.exec(text)
      if (!end) runs.push(m[0])
      else {
        let code = text.slice(at, end.index).replaceAll("\n", " ")
        if (code.startsWith(" ") && code.endsWith(" ") && code.trim()) code = code.slice(1, -1)
        push({ tag: "code", children: [code] })
        tokens.lastIndex = at = close.lastIndex
      }
    } else if (m[4]) {
      const url = URL.canParse(m[4]) && new URL(m[4])
      if (url && ["https:", "http:", "mailto:"].includes(url.protocol))
        push({ tag: "a", children: parseRuns(m[3], depth - 1, heights), href: url.href })
      else runs.push(m[0])
    } else {
      const prev = text[m.index - 1] || " ", next = text[at] || " "
      const space = /\s/u, punct = /[\p{P}\p{S}]/u
      const left = !space.test(next) && (!punct.test(next) || space.test(prev) || punct.test(prev))
      const right = !space.test(prev) && (!punct.test(prev) || space.test(next) || punct.test(next))
      const char = m[0][0], origLen = m[0].length
      const canOpen = left && (char !== "_" || !right || punct.test(prev))
      const canClose = right && (char !== "_" || !left || punct.test(next))
      const matches = (o: Opener) => o.char === char && (char === "~" || !(canOpen || o.canClose) ||
        (o.origLen + origLen) % 3 !== 0 || o.origLen % 3 === 0)
      function find(min: number) {
        const key = char + min + (origLen % 3) + Number(canOpen)
        for (let j = stack.length - 1, floor = bottom.get(key) ?? 0; j >= floor; j--)
          if (stack[j].len >= min && matches(stack[j])) return j
        bottom.set(key, stack.length)
        return -1
      }
      let len = origLen
      while (canClose && len) {
        let i = len % 2 === 0 ? find(2) : -1
        if (i < 0) i = find(1)
        if (i < 0) break
        // Consume identical pairs together. An odd leftover may still wrap this span.
        const open = stack[i], count = Math.min(open.len, len), used = count === 1 ? 1 : count - count % 2
        const tag = char === "~" ? "del" : used === 1 ? "em" : "strong"
        const body = runs.slice(open.at + 1), maxChildHeight = height(body)
        if (maxChildHeight >= depth) { stack.length = 0; bottom.clear(); break }
        len -= used
        open.len -= used
        stack.length = open.len ? i + 1 : i
        for (const [k, b] of bottom) if (b > i) bottom.set(k, i)
        runs.length = open.at
        if (open.len) runs.push(char.repeat(open.len))
        const only = body.length === 1 ? body[0] : null
        if (only && typeof only !== "string" && only.tag === tag) runs.push(only)
        else push({ tag, children: maxChildHeight ? body : [body.join("")] }, maxChildHeight)
      }
      if (len && canOpen) stack.push({ char, len, origLen, canClose, at: runs.length })
      if (len) runs.push(char.repeat(len))
    }
  }
  if (at < text.length) runs.push(text.slice(at))
  return runs
}

function inline(parent: HTMLElement, runs: Run[]) {
  const stack = [{ parent, cursor: runs.values() }]
  while (stack.length) {
    const { parent, cursor } = stack.at(-1)!
    const { done, value: run } = cursor.next()
    if (done) { stack.pop(); continue }
    if (typeof run === "string") { parent.append(run); continue }
    const el = element(run.tag)
    if (el instanceof HTMLAnchorElement) {
      el.href = run.href!
      el.target = "_blank"
      el.rel = "noopener noreferrer"
    }
    parent.append(el)
    stack.push({ parent: el, cursor: run.children.values() })
  }
}

export function renderMarkdown(parent: HTMLElement, text: string) {
  for (const b of parseMarkdown(text)) {
    if (b.kind === "table") {
      const table = element("table")
      for (const [i, row] of b.rows.entries()) {
        const tr = table.insertRow()
        for (const [j, value] of (row.length ? row : [""]).entries()) {
          const cell = element(i ? "td" : "th", "", "align-" + b.alignments[j])
          inline(cell, parseInline(value))
          tr.append(cell)
        }
      }
      parent.append(table)
    } else if (b.kind === "pre" || b.kind === "raw") {
      const pre = element("pre", b.text, b.kind === "raw" ? "md-raw-table" : "")
      if (b.kind === "pre" && b.language) {
        const badge = element("span", b.language, "lang")
        badge.dataset.chrome = ""
        pre.prepend(badge)
      }
      parent.append(pre)
    } else {
      const block = b.kind === "list" ? element("div", b.marker + " ", "list-item") : element(b.kind)
      if (b.kind === "list") block.style.setProperty("--depth", String(b.depth))
      inline(block, parseInline(b.text))
      parent.append(block)
    }
  }
}
