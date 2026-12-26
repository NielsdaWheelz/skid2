import { fold, type Row, type TurnView } from "./fold"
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
  const m = e.message, tool = e.toolCall, ask = e.interactionOpened
  const work = !!(tool || ask || m?.role === "MESSAGE_ROLE_THOUGHT")
  const row = work ? element("details", "", "work") : element("div")
  row.dataset.seq = String(i64(e.seq))
  if (work) row.append(chrome(element("summary", [tool?.toolName || (ask ? "Request" : "Thought"), status].filter(Boolean).join(" · "))))
  if (m) {
    if (!work) row.className = m.role === "MESSAGE_ROLE_USER" ? "user" :
      m.role === "MESSAGE_ROLE_ASSISTANT" ? "answer" : "record"
    renderMarkdown(row, str(m.text))
    for (const f of m.attachments ?? []) row.append(element("div", f.filename, "file"))
  } else if (ask) {
    renderMarkdown(row, ask.planExit?.planMarkdown || ask.question?.message || ask.permission?.summary ||
      ask.question?.items?.map(i => i.prompt).join("\n") || "Request")
  } else if (tool) row.append(element("pre", [tool.intent, tool.summary].filter(Boolean).join("\n")))
  else if (e.error || e.sessionExited) {
    row.className = e.error || !e.sessionExited?.ok ? "failure" : "record"
    row.append(e.error?.message || e.sessionExited?.reason || (e.sessionExited?.ok ? "Ended" : "Failed"))
  } else if (e.turnLifecycle?.failed || e.turnLifecycle?.stopped)
    row.append(chrome(element("span", e.turnLifecycle.failed ? "Failed" : "Stopped", "record")))
  return row
}

// A tool update folds into the opening row. Compare what is displayed,
// since a fresh merged event need not represent a change in the document.
function sameRow(a: Row | undefined, b: Row) {
  if (!a || a.status !== b.status) return false
  if (a.event === b.event) return true
  const x = a.event.toolCall, y = b.event.toolCall
  return x && y && a.event.seq === b.event.seq && x.toolName === y.toolName &&
    x.intent === y.intent && x.summary === y.summary
}

function article(turn: TurnView, open: Set<string>, prior?: { turn: TurnView, el: Element }) {
  const el = prior?.el ?? element("article", "", "turn")
  if (!prior) el.setAttribute("data-seq", String(turn.seq))
  el.classList.toggle("live", turn.live)
  for (const [i, row] of turn.rows.entries()) {
    if (sameRow(prior?.turn.rows[i], row)) continue
    const node = renderRow(row)
    if (node instanceof HTMLDetailsElement && open.has(node.dataset.seq!)) node.open = true
    if (i < el.childElementCount) el.children[i].replaceWith(node)
    else el.append(node)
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

  switchSession() {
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
    if (!this.frame) this.frame = requestAnimationFrame(() => {
      this.frame = 0
      this.paint()
    })
  }

  private paint() {
    const { feed, selected: s, selectedId } = this.store
    const view = this.view
    if (this.isMotionActive || !s || !view.clientHeight) return
    const turns = fold(feed.events, feed.partials.values(), str(s.activeTurnId), i64(s.firstPendingSeq))
    if (this.initial && !turns.length) return
    const old = new Map(this.previous.map((turn, i) => [turn.seq, { turn, el: this.body.children[i] }]))
    const top = view.scrollTop
    const anchor = !this.following && [...this.body.children].find(el => el.getBoundingClientRect().bottom > view.getBoundingClientRect().top)
    const offset = anchor && anchor.getBoundingClientRect().top
    this.older.hidden = !feed.hasOlder
    const open = new Set([...this.body.querySelectorAll<HTMLDetailsElement>("details.work[open]")].map(d => d.dataset.seq!))
    let cursor = this.body.firstElementChild
    for (const turn of turns) {
      const node = article(turn, open, old.get(turn.seq))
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
