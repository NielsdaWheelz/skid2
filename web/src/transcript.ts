import { fold, beatReadout, coalesceLedgerRows, hasLiveClock, layoutStrip, type Beat, type Row, type TurnView } from "./fold"
import { element, renderMarkdown } from "./markdown"
import { i64, str } from "./wire"
import { lastSeq, type Store } from "./store"

export function chrome<T extends HTMLElement>(el: T) {
  el.dataset.chrome = ""
  return el
}

// Cloning a range can leave only the interior of a tr or td. Reconstruct
// separators from the children actually selected, never from the full table.
function plain(node: Node): string {
  if (node.nodeType === Node.TEXT_NODE) return node.textContent ?? ""
  if (node instanceof Element && node.hasAttribute("data-chrome")) return ""
  const rows = [...node.childNodes].filter(n => n instanceof HTMLTableRowElement)
  if (rows.length) return rows.map(plain).join("\n")
  const cells = [...node.childNodes].filter(n => n instanceof HTMLTableCellElement)
  if (cells.length) return cells.map(plain).join("\t")
  let text = ""
  for (const child of node.childNodes) {
    const line = child instanceof Element && child.matches("article,section,div,p,h2,h3,pre,blockquote,details,table,tbody,tr,br")
    const part = plain(child)
    if (line && part && text) text += "\n"
    text += part
  }
  return text
}

export function readingPane() {
  return document.querySelector<HTMLElement>("#reading > div:not([hidden])")!
}

export function copySelection(event: ClipboardEvent) {
  const selection = getSelection()
  if (!event.clipboardData || !selection || selection.isCollapsed) return
  const pane = readingPane()
  const bounds = document.createRange()
  bounds.selectNodeContents(pane)
  const parts: string[] = []
  let intersects = false
  let previousRow: Element | null = null
  for (let i = 0; i < selection.rangeCount; i++) {
    const range = selection.getRangeAt(i).cloneRange()
    if (range.collapsed || !range.intersectsNode(pane)) continue
    if (range.compareBoundaryPoints(Range.START_TO_START, bounds) < 0) range.setStart(pane, 0)
    if (range.compareBoundaryPoints(Range.END_TO_END, bounds) > 0) range.setEnd(pane, pane.childNodes.length)
    if (range.collapsed) continue
    intersects = true
    const node = range.commonAncestorContainer
    const el = node instanceof Element ? node : node.parentElement!
    if (el.closest("[data-chrome]")) continue
    const row = el.closest("tr")
    if (parts.length) parts.push(row && row === previousRow ? "\t" : "\n")
    parts.push(plain(range.cloneContents()))
    previousRow = row
  }
  if (!intersects) return
  event.clipboardData.setData("text/plain", parts.join(""))
  event.preventDefault()
}

function renderRow({ event: e, status }: Row) {
  const m = e.message, row = element("div")
  row.dataset.seq = String(i64(e.seq))
  if (m) {
    row.className = m.role === "MESSAGE_ROLE_USER" ? "user" : m.role === "MESSAGE_ROLE_THOUGHT" ? "thought" :
      m.role === "MESSAGE_ROLE_ASSISTANT" ? "answer" : "record"
    renderMarkdown(row, str(m.text))
    for (const f of m.attachments ?? []) row.append(element("div", f.filename, "file"))
  } else if (e.interactionOpened?.planExit) {
    row.append(chrome(element("span", status === "accepted" ? "approved" : status === "declined" ? "rejected" : status || "plan", "record")))
    renderMarkdown(row, str(e.interactionOpened.planExit.planMarkdown))
  } else if (e.error || e.sessionExited) {
    row.className = e.error || !e.sessionExited?.ok ? "failure" : "record"
    row.append(e.error?.message || e.sessionExited?.reason || (e.sessionExited?.ok ? "Ended" : "Failed"))
  } else if (e.turnLifecycle?.failed || e.turnLifecycle?.stopped)
    row.append(chrome(element("span", e.turnLifecycle.failed ? "failed" : "stopped", "record")))
  return row
}

function setText(el: Element, value: string) {
  if (el.textContent !== value) el.textContent = value
}
function updateMark(el: HTMLElement, m: ReturnType<typeof layoutStrip>[number]) {
  el.classList.toggle("hollow", m.hollow)
  el.style.width = m.width + "px"
  el.style.height = m.height + "px"
  el.style.top = m.height === 13 ? "3px" : "0"
  el.style.color = "var(--" + m.tone + ")"
  el.style.marginLeft = m.gap + "px"
}
function patchBeat(el: HTMLDetailsElement, beat: Beat, start: number, now: number) {
  const seqs = beat.allSeqs.join(" ")
  if (el.dataset.seqs !== seqs) el.dataset.seqs = seqs
  const [summary, ledger] = el.children, [strip, readout] = summary.children
  const result = beatReadout(beat, now)
  setText(readout, typeof result === "string" ? result : [result.count, ...result.exceptions].join(" · "))
  const marks = layoutStrip(beat, now)
  for (const [i, mark] of marks.entries()) {
    if (!strip.children[i]) strip.append(element("i", "", "mark"))
    updateMark(strip.children[i] as HTMLElement, mark)
  }
  while (strip.childElementCount > marks.length) strip.lastChild!.remove()
  const rows = coalesceLedgerRows(beat.deeds, start, now)
  for (const [i, r] of rows.entries()) {
    if (!ledger.children[i]) {
      const line = element("div"), path = element("span", "", "path")
      path.append(element("span", "", "directory"), element("span"), element("span", "", "intent"))
      line.append(element("i", "", "mark"), element("span"), path, element("span"), element("span", "", "elapsed"))
      ledger.append(line)
    }
    const line = ledger.children[i] as HTMLElement
    if (line.dataset.state !== r.state) line.dataset.state = r.state
    const [mark, verb, path, status, clock] = line.children
    updateMark(mark as HTMLElement, r.mark)
    setText(verb, r.verb)
    setText(path.children[0], r.directory)
    setText(path.children[1], r.object)
    setText(path.children[2], r.intent && " " + r.intent)
    setText(status, r.status)
    setText(clock, r.elapsedClock)
  }
  while (ledger.childElementCount > rows.length) ledger.lastChild!.remove()
}

function article(turn: TurnView, open: Set<string>, now: number, prior?: { turn: TurnView, el: Element }) {
  const el = prior?.el ?? element("article", "", "turn")
  if (!prior) el.setAttribute("data-seq", String(turn.seq))
  el.classList.toggle("live", turn.live)
  const existing = new Map([...el.children].map((node, i) => [node.getAttribute("data-seq"), { node, row: prior!.turn.rows[i] }]))
  let cursor = el.firstElementChild
  for (const row of turn.rows) {
    const seq = String(i64(row.event.seq)), old = existing.get(seq)
    let node = old?.node
    if (row.beat) {
      if (!(node instanceof HTMLDetailsElement)) {
        const details = chrome(element("details", "", "beat")), summary = element("summary")
        summary.append(element("span", "", "strip"), element("span", "", "readout"))
        details.append(summary, element("div", "", "ledger"))
        details.dataset.seq = seq
        details.open = row.beat.allSeqs.some(n => open.has(String(n)))
        node = details
      }
      patchBeat(node as HTMLDetailsElement, row.beat, turn.startMs, now)
    } else if (!old || old.row.event !== row.event || old.row.status !== row.status) node = renderRow(row)
    if (node !== cursor) el.insertBefore(node!, cursor)
    cursor = node!.nextElementSibling
  }
  while (el.childElementCount > turn.rows.length) el.lastElementChild!.remove()
  return el
}

export class Transcript {
  private following = true
  private touchCount = 0
  private isMotionActive = false
  private lastProgrammaticScrollTop?: number
  private hasDetachedNewOutput = false
  private savedScroll = new Map<string, { top: number, epoch: bigint }>()
  private previous: TurnView[] = []
  private epoch = 0n
  private settleTimer?: number
  private clock?: number
  private frame = 0
  private initial = true

  constructor(private store: Store, private view: HTMLElement, private body: HTMLElement, private jump: HTMLButtonElement,
              private older: HTMLElement) {
    const settle = () => {
      if (this.touchCount || !this.isMotionActive) return
      clearTimeout(this.settleTimer)
      this.isMotionActive = false
      this.following = view.scrollHeight - view.clientHeight - view.scrollTop <= 1
      this.paint()
    }
    const motion = () => {
      clearTimeout(this.clock)
      this.isMotionActive = true
      this.lastProgrammaticScrollTop = undefined
      clearTimeout(this.settleTimer)
      if (!this.touchCount) this.settleTimer = window.setTimeout(settle, 120)
    }
    for (const type of ["touchstart", "touchend", "touchcancel"] as const)
      view.addEventListener(type, event => { this.touchCount = event.touches.length; motion() }, { passive: true })
    view.addEventListener("wheel", motion, { passive: true })
    view.addEventListener("scroll", () => {
      if (this.lastProgrammaticScrollTop !== view.scrollTop) motion()
    })
    view.addEventListener("scrollend", settle)
    jump.onclick = () => {
      this.following = true
      this.paint()
    }
  }

  visibility() {
    clearTimeout(this.clock)
    if (!document.hidden) this.paint()
  }

  switchSession() {
    clearTimeout(this.clock)
    if (!this.initial) this.savedScroll.set(this.store.selectedId, { top: this.view.scrollTop, epoch: this.epoch })
    this.epoch = 0n
    this.initial = this.following = true
    this.isMotionActive = this.hasDetachedNewOutput = false
    this.touchCount = 0
    this.previous = []
    this.body.replaceChildren()
    this.older.hidden = true
    this.jump.hidden = true
  }

  schedule() {
    clearTimeout(this.clock)
    if (!this.frame) this.frame = requestAnimationFrame(() => {
      this.frame = 0
      this.paint()
    })
  }

  private paint() {
    clearTimeout(this.clock)
    const { feed, selected: s, selectedId } = this.store
    const view = this.view
    if (this.isMotionActive || !s || !view.clientHeight) return
    const turns = fold(feed.events, feed.partials.values(), str(s.activeTurnId), i64(s.firstPendingSeq))
    if (this.initial && !turns.length && !feed.hasOlder) return
    if (!document.hidden && hasLiveClock(turns, s)) this.clock = window.setTimeout(() => this.paint(), 1000)
    const now = Date.now()
    const old = new Map(this.previous.map((turn, i) => [turn.seq, { turn, el: this.body.children[i] }]))
    const top = view.scrollTop
    const anchor = !this.following && [...this.body.children].find(el => el.getBoundingClientRect().bottom > view.getBoundingClientRect().top)
    const offset = anchor && anchor.getBoundingClientRect().top
    this.older.hidden = !feed.hasOlder
    const open = new Set([...this.body.querySelectorAll<HTMLDetailsElement>("details.beat[open]")].flatMap(d => d.dataset.seqs!.split(" ")))
    let cursor = this.body.firstElementChild
    for (const turn of turns) {
      const node = article(turn, open, now, old.get(turn.seq))
      if (node !== cursor) this.body.insertBefore(node, cursor)
      cursor = node.nextElementSibling
    }
    while (cursor) {
      const next = cursor.nextElementSibling
      cursor.remove()
      cursor = next
    }
    const latest = lastSeq(feed)
    if (!this.following && (latest > this.epoch || feed.partials.size)) this.hasDetachedNewOutput = true
    this.previous = turns
    this.epoch = latest
    if (this.initial) {
      const saved = this.savedScroll.get(selectedId)
      const answer = [...this.body.querySelectorAll<HTMLElement>(".answer")].at(-1)
      if (saved && saved.epoch >= i64(s.attentionSeq)) view.scrollTop = saved.top
      else if (!s.waiting && !s.activeTurnId && answer && answer.offsetHeight > view.clientHeight)
        view.scrollTop += answer.getBoundingClientRect().top - view.getBoundingClientRect().top
      else view.scrollTop = view.scrollHeight
      this.following = view.scrollHeight - view.clientHeight - view.scrollTop <= 1
      this.initial = false
    } else if (this.following) view.scrollTop = view.scrollHeight
    else if (anchor && anchor.isConnected) view.scrollTop = top + anchor.getBoundingClientRect().top - Number(offset)
    if (this.following) this.hasDetachedNewOutput = false
    this.jump.hidden = !this.hasDetachedNewOutput
    this.lastProgrammaticScrollTop = view.scrollTop
  }
}
