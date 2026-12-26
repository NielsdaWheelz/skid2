type Block =
  | { kind: "p" | "pre" | "h2" | "h3" | "blockquote" | "raw", text: string }
  | { kind: "table", rows: string[][] }

function cells(line: string) {
  return line.trim().replace(/^\||(?<!\\)\|$/g, "").split(/(?<!\\)\|/).map(c => c.trim().replaceAll("\\|", "|"))
}

export function parseMarkdown(text: string) {
  const lines = text.replace(/\r\n?/g, "\n").split("\n")
  const blocks: Block[] = []
  let i = 0
  while (i < lines.length) {
    const line = lines[i++]
    if (!line.trim()) continue
    const fence = /^ {0,3}(`{3,}(?=[^`]*$)|~{3,})/.exec(line)
    if (fence) {
      const marker = fence[1], indent = fence[0].length - marker.length
      const close = new RegExp("^ {0,3}" + marker[0] + "{" + marker.length + ",}\\s*$")
      const strip = new RegExp("^ {0," + indent + "}")
      const code: string[] = []
      while (i < lines.length && !close.test(lines[i])) code.push(lines[i++].replace(strip, ""))
      if (i < lines.length) i++
      blocks.push({ kind: "pre", text: code.join("\n") })
      continue
    }
    const header = /(?<!\\)\|/.test(line) && cells(line)
    const delim = header && lines[i] && cells(lines[i])
    if (header && delim && delim.length === header.length && delim.every(c => /^:?-{3,}:?$/.test(c))) {
      const rows = [header]
      i++
      while (i < lines.length && lines[i].trim() && !/^ {0,3}(#{1,6}(\s|$)|>\s*|`{3,}(?=[^`]*$)|~{3,})/.test(lines[i]))
        rows.push(cells(lines[i++]))
      const width = rows.reduce((w, r) => Math.max(w, r.length), 0)
      if (width > 12 || width * rows.length > 512)
        blocks.push({ kind: "raw", text: rows.map(r => r.join("\t")).join("\n") })
      else blocks.push({ kind: "table", rows })
    } else {
      const heading = /^ {0,3}(#{1,6}(?=\s|$)|>)\s*(.*)$/.exec(line)
      if (heading) blocks.push({ kind: heading[1] === ">" ? "blockquote" : heading[1].length > 1 ? "h3" : "h2", text: heading[2] })
      else blocks.push({ kind: "p", text: line })
    }
  }
  return blocks
}

export function element<K extends keyof HTMLElementTagNameMap>(tag: K, text = "", cls = "") {
  const el = document.createElement(tag)
  if (cls) el.className = cls
  if (text) el.textContent = text
  return el
}

function inline(parent: HTMLElement, text: string) {
  const spans = /(?<!`)(`+)(?!`)([^\n]+?)(?<!`)\1(?!`)|\*\*([^*]+)\*\*|\[([^\]]+)\]\(([^)]+)\)/g
  let at = 0
  for (const m of text.matchAll(spans)) {
    parent.append(text.slice(at, m.index))
    if (m[2]) parent.append(element("code", m[2]))
    else if (m[3]) parent.append(element("strong", m[3]))
    else {
      const url = URL.canParse(m[5]) ? new URL(m[5]) : undefined
      if (url && ["https:", "http:", "mailto:"].includes(url.protocol)) {
        const a = element("a", m[4])
        a.href = url.href
        a.target = "_blank"
        a.rel = "noopener noreferrer"
        parent.append(a)
      } else parent.append(m[0])
    }
    at = m.index! + m[0].length
  }
  parent.append(text.slice(at))
}

export function renderMarkdown(parent: HTMLElement, text: string) {
  for (const b of parseMarkdown(text)) {
    if (b.kind === "table") {
      const table = element("table")
      for (const [i, row] of b.rows.entries()) {
        const tr = table.insertRow()
        for (const value of row) {
          const cell = element(i ? "td" : "th")
          inline(cell, value)
          tr.append(cell)
        }
      }
      parent.append(table)
    } else if (b.kind === "pre" || b.kind === "raw")
      parent.append(element("pre", b.text, b.kind === "raw" ? "md-raw-table" : ""))
    else {
      const block = element(b.kind)
      inline(block, b.text)
      parent.append(block)
    }
  }
}
