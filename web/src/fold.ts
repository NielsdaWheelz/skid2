import type { HostInfo, Provider, Session, SessionEvent, UsageReading, QuotaWindow } from "./gen/skid"
import { i64, str } from "./wire"
import { accountKey } from "./store"

type Timing = { seq: bigint, startMs: number, endMs?: number, gapMs: number, runningAtBeatClose: boolean }
type Tool = Timing & { kind: "tool", name: string, object: string, intent: string, allSeqs: bigint[],
  state: "running" | "done" | "failed" | "stopped", status: string }
type Ask = Timing & { kind: "ask", object: string, held?: Tool, ownsSlot: boolean, status: string }
type Deed = Ask | Tool
export type Beat = { deeds: Deed[], allSeqs: bigint[], closedMs?: number }
export type Row = { event: SessionEvent, beat?: Beat, status?: string }
export type TurnView = { seq: bigint, id: string, startMs: number, rows: Row[], explicit: boolean, closed: boolean, users: number, live: boolean }
type Owner = { turn: TurnView, beat: Beat }
type ToolSlot = { kind: "suppressed" } | Owner & (
  { kind: "active", tool: Tool } | { kind: "awaiting", ask: Ask } | { kind: "accepted", minStartMs: number })

const clampEnd = (start: number, ms: number) => start <= 0 ? 0 : Math.max(start, ms)
export const durSec = (start: number, end: number | undefined, now: number) =>
  start <= 0 ? 0 : Math.max(0, ((end ?? now) - start) / 1000)
const seconds = (d: Timing, now = 0) => durSec(d.startMs, d.endMs, now)
function closeBeat(beat: Beat | undefined, ms: number) {
  if (!beat || beat.closedMs != null) return
  beat.closedMs = Math.max(0, ms)
  for (const deed of beat.deeds) if (deed.endMs == null) deed.runningAtBeatClose = true
}
function expire(ask: Ask) {
  ask.status = "expired"
  ask.endMs = ask.startMs
}
function closeTurn(turn: TurnView, ms: number, endRun = false) {
  for (const { beat } of turn.rows) {
    if (!beat) continue
    for (const deed of beat.deeds) {
      if (endRun && deed.kind === "ask" && deed.status === "open") expire(deed)
      const tool = deed.kind === "ask" ? deed.held : deed
      if (tool?.state === "running") {
        tool.state = "stopped"
        tool.endMs = clampEnd(tool.startMs, ms)
      }
    }
    closeBeat(beat, ms)
  }
  turn.closed = true
}

export function fold(events: readonly SessionEvent[], partials: Iterable<SessionEvent>,
                     activeTurnId: string, pendingSeq: bigint) {
  const turns: TurnView[] = [], turnsByKey = new Map<string, TurnView>(), toolSlots = new Map<string, ToolSlot>()
  const asksByID = new Map<string, Row | Owner & { ask: Ask, cid: string }>()
  let currentRun = -1n, lastMs = 0, first = 0
  function release({ turn, beat }: Owner, tool: Tool, key: string, event: SessionEvent, after?: Ask) {
    if (beat.closedMs != null) {
      const i = turn.rows.findIndex(r => r.beat === beat)
      const moved = new Set(tool.allSeqs)
      beat.allSeqs = beat.allSeqs.filter(seq => !moved.has(seq))
      beat = { deeds: [tool], allSeqs: [...tool.allSeqs], closedMs: tool.startMs }
      tool.runningAtBeatClose = true
      turn.rows.splice(i + 1, 0, { event, beat })
    } else beat.deeds.splice(after ? beat.deeds.indexOf(after) + 1 : beat.deeds.length, 0, tool)
    if (key) toolSlots.set(key, { kind: "active", tool, beat, turn })
  }
  for (const e of [...events, ...partials]) {
    const run = i64(e.run), id = str(e.turnId), seq = i64(e.seq), ms = Number(i64(e.tsUnixMs))
    const key = (s?: string) => s ? run + ":" + s : ""
    const tail = turns.at(-1)
    if (run > currentRun || e.sessionExited) {
      for (const t of turns.slice(first)) closeTurn(t, ms, true)
      first = turns.length
      currentRun = run
      turnsByKey.clear()
      toolSlots.clear()
      asksByID.clear()
    }
    if (e.titleUpdated || e.usageUpdated || e.nativeIdBound || e.inputTaken || e.inputRefused) continue
    lastMs = ms
    const resolved = e.interactionResolved, card = e.interactionOpened, call = e.toolCall
    const req = key((resolved ?? card)?.providerRequestId)
    if (resolved) {
      const ref = asksByID.get(req)
      const status = String(resolved.disposition ?? "").replace("INTERACTION_DISPOSITION_", "").toLowerCase()
      if (!ref || !["accepted", "declined", "answered", "cancelled", "expired"].includes(status)) continue
      asksByID.delete(req)
      if ("event" in ref) { ref.status = status; continue }
      const { ask, cid, beat, turn } = ref
      beat.allSeqs.push(seq)
      ask.status = status
      ask.endMs = clampEnd(ask.startMs, ms)
      if (!ask.ownsSlot) continue
      if (status !== "accepted") toolSlots.set(cid, { kind: "suppressed" })
      else if (!ask.held) toolSlots.set(cid, { kind: "accepted", minStartMs: ask.endMs, beat, turn })
      else {
        const tool = ask.held
        delete ask.held
        if (tool.startMs > 0 && ask.endMs > 0)
          tool.startMs = Math.min(tool.endMs ?? Infinity, Math.max(tool.startMs, ask.endMs))
        release(ref, tool, cid, e, ask)
      }
      continue
    }
    const item = key(e.itemId), slot = call && toolSlots.get(item)
    if (slot?.kind === "suppressed") continue
    const bg = call || card || e.error
    const owner = bg && turnsByKey.get(key(id))
    const user = e.message?.role === "MESSAGE_ROLE_USER"
    let turn = slot?.turn ?? (!e.turnLifecycle?.started && owner || undefined)
    if (!turn && tail && turns.length > first && !e.turnLifecycle?.started) {
      if (!tail.closed && (!id || tail.id === id) || tail.id === id && user && !tail.users) turn = tail
      else if (bg && id && !owner && !tail.closed && tail.explicit && id !== tail.id) {
        // Only an open, explicitly started turn establishes that unseen work belongs before it.
        turn = { id, seq, startMs: ms, explicit: false, closed: true, users: 0, rows: [], live: false }
        turnsByKey.set(key(id), turn)
        turns.splice(turns.length - 1, 0, turn)
      }
    }
    if (!turn) {
      if (tail && !tail.closed) closeTurn(tail, ms)
      turn = { id, seq, startMs: ms, explicit: !!e.turnLifecycle?.started, closed: false, users: 0, rows: [], live: false }
      turns.push(turn)
      if (id) turnsByKey.set(key(id), turn)
    }
    let beat = slot?.beat ?? turn.rows.at(-1)?.beat
    const fresh = req && !asksByID.has(req)
    if (!call && (!card || card.planExit)) {
      if (e.turnLifecycle && !e.turnLifecycle.started || e.sessionExited) closeTurn(turn, ms)
      else closeBeat(beat, ms)
      if (user) turn.users++
      const row: Row = { event: e }
      if (card && fresh) asksByID.set(req, row)
      turn.rows.push(row)
      continue
    }
    if (!beat || !slot && beat.closedMs != null) {
      beat = { deeds: [], allSeqs: [] }
      turn.rows.push({ event: e, beat })
    }
    beat.allSeqs.push(seq)
    const prior = beat.deeds.at(-1)?.endMs
    const timing = { seq, startMs: ms, gapMs: prior ? Math.max(0, ms - prior) : 0, runningAtBeatClose: false }
    if (card) {
      const cid = fresh ? key(card.permission?.toolCallId) : "", existing = toolSlots.get(cid)
      const held = existing?.kind === "active" && existing.beat === beat ? existing.tool : undefined
      const ask: Ask = { ...timing, kind: "ask", status: "open", held, ownsSlot: !!cid && (!existing || !!held),
        object: card.permission?.summary || card.question?.message || card.question?.items?.[0]?.prompt || "Request" }
      if (held) {
        ask.gapMs = held.gapMs
        held.gapMs = 0
        beat.deeds[beat.deeds.indexOf(held)] = ask
      } else beat.deeds.push(ask)
      if (fresh) asksByID.set(req, { ask, beat, turn, cid })
      if (ask.ownsSlot) toolSlots.set(cid, { kind: "awaiting", ask, turn, beat })
    } else if (call) {
      const tool: Tool = (slot?.kind === "active" ? slot.tool : slot?.kind === "awaiting" ? slot.ask.held : null) ??
        { ...timing, kind: "tool", name: "", object: "", intent: "", state: "running", status: "", allSeqs: [] }
      tool.allSeqs.push(seq)
      tool.name ||= str(call.toolName)
      tool.intent ||= str(call.intent)
      tool.object = call.summary || tool.object
      tool.status = String(call.status ?? "").replace("TOOL_CALL_STATUS_", "").toLowerCase()
      if (slot?.kind === "accepted") tool.startMs = Math.max(ms, slot.minStartMs)
      if (tool.status === "completed" || tool.status === "failed" || tool.status === "stopped") {
        tool.state = tool.status === "completed" ? "done" : tool.status
        tool.endMs = clampEnd(tool.startMs, ms)
      }
      if (slot?.kind === "awaiting") { tool.gapMs = 0; slot.ask.held = tool }
      else if (slot?.kind !== "active") release({ turn, beat }, tool, item, e)
    }
  }
  const tail = turns.at(-1)
  if (tail) tail.live = !!activeTurnId && !tail.closed && tail.id === activeTurnId
  for (const t of turns) {
    for (const { beat } of t.rows) if (beat) {
      for (const d of beat.deeds)
        if (d.kind === "ask" && d.status === "open" && (d.seq !== pendingSeq || !pendingSeq)) expire(d)
      if (t.closed && beat.deeds.length && beat.deeds.every(d => d.endMs != null))
        closeBeat(beat, Math.max(...beat.deeds.map(d => d.endMs!)))
    }
    if (!activeTurnId && !pendingSeq) closeTurn(t, lastMs)
  }
  return turns
}

export function hasLiveClock(turns: TurnView[], session: Session) {
  return session.lifecycle === "LIFECYCLE_ACTIVE" && turns.some(t => t.rows.some(r =>
    r.beat?.deeds.some(d => d.startMs > 0 && (d.kind === "tool" ? d.state === "running" && !!session.activeTurnId :
      d.status === "open" && d.seq === i64(session.firstPendingSeq)))))
}
const verbs = new Map(Object.entries({ read: "read", grep: "search", glob: "search", bash: "run",
  edit: "edit", web: "fetch", agent: "spawn" }))
const verb = (d: Deed) => d.kind === "ask" ? "ask" : verbs.get(d.name.toLowerCase()) ?? "call"
const label = (d: Deed) => d.kind === "tool" && verb(d) === "call" ? [d.name, d.object].filter(Boolean).join(" ") : d.object
const px = (s: number) => Math.round(2 * Math.sqrt(Math.max(0, s)))
function mark(d: Deed, end: number, summary: boolean, gap = 0) {
  const ask = d.kind === "ask", stopped = !ask && d.state === "stopped"
  const hollow = ask || stopped, edit = !hollow && verb(d) === "edit"
  const small = !hollow && !edit && !["run", "spawn"].includes(verb(d))
  const floor = hollow && !(stopped && summary && d.runningAtBeatClose) ? 4 : 2
  const width = Math.min(ask ? 24 : 40, Math.max(floor, px(durSec(d.startMs, end, end))))
  const tone = !ask && d.state === "failed" ? "bad" : !ask && d.state === "running" ? "good" :
    small || stopped ? "mid" : "ink"
  return { width, height: edit ? 13 : small ? 4 : 10, tone, hollow, gap }
}
export function layoutStrip(beat: Beat, now: number) {
  return beat.deeds.map((d, i) => {
    let end = d.endMs ?? now
    const next = beat.deeds[i + 1], closed = beat.closedMs
    if (closed != null) end = d.runningAtBeatClose ? closed : Math.min(closed, end)
    if (next && next.startMs >= d.startMs) end = Math.min(end, next.startMs)
    if (d.kind === "ask" && d.status === "expired" && d.endMs === d.startMs) end = d.startMs
    return mark(d, end, true, i ? Math.min(24, Math.max(1, px(d.gapMs / 1000))) : 0)
  })
}

const clock = (s: number, sep: string) => Math.floor(s / 60) + sep + String(s % 60).padStart(2, "0")
function duration(seconds: number) {
  const n = Math.max(1, Math.round(seconds))
  return (n < 60 ? n : clock(n, "m")) + "s"
}
export function beatReadout(beat: Beat, now: number) {
  const { deeds } = beat
  if (beat.closedMs != null && deeds.every(d => d.endMs != null)) {
    const exceptions: string[] = [], edits = new Set<string>(), slow: string[] = []
    for (const d of deeds) {
      if (d.kind === "ask") continue
      const target = label(d), dur = duration(seconds(d))
      const cut = (n: number) => target.length > n ? target.slice(0, n - 1) + "…" : target
      if (d.state === "failed" || d.state === "stopped")
        exceptions.push([d.state, cut(36), d.state === "stopped" && "after", dur].filter(Boolean).join(" "))
      else if (verb(d) === "edit") {
        for (const path of target.split(", ")) if (path && !path.endsWith("/")) edits.add(path.split("/").at(-1)!)
      } else if (seconds(d) >= 8) slow.push([cut(30), dur].filter(Boolean).join(" "))
    }
    if (edits.size) exceptions.push("edit " + [...edits].slice(0, 3).join(", ") + (edits.size > 3 ? " +" + (edits.size - 3) : ""))
    exceptions.push(...slow)
    if (exceptions.length > 3) exceptions.splice(3, Infinity, "+" + (exceptions.length - 3))
    return { count: String(deeds.length), exceptions }
  }
  const waiting = deeds.find(d => d.kind === "ask" && d.status === "open")
  if (waiting) return "waiting " + waiting.object
  const running = deeds.find(d => d.kind === "tool" && d.state === "running" && seconds(d, now) >= 3)
  if (running) return [label(running), duration(seconds(running, now))].filter(Boolean).join(" ")
  const failed = deeds.findLast(d => d.kind === "tool" && d.state === "failed")
  return failed ? "failed " + label(failed) : ""
}

function statusText(d: Deed, now: number) {
  const s = seconds(d, now), dur = duration(s)
  if (d.kind === "ask") return d.status === "open" ? "waiting" : d.status === "accepted" ? "allowed after " + dur :
    d.status === "declined" ? "denied" : d.status
  const status = d.state === "failed" ? "failed " + dur : d.state === "stopped" ? "stopped after " + dur :
    d.state === "done" && s < 1 ? "" : dur
  return /^\d+$/.test(d.status) ? d.status + " " + status : status
}

export function coalesceLedgerRows(deeds: Deed[], startMs: number, now: number) {
  const rows = []
  const split = (d: Deed) => ["read", "edit"].includes(verb(d)) && !/\s|\/$/.test(d.object) ? d.object.lastIndexOf("/") + 1 : 0
  const read = (d: Deed) => d.kind === "tool" && verb(d) === "read" && d.state === "done" && !d.runningAtBeatClose && !d.intent
  for (let i = 0; i < deeds.length;) {
    const first = deeds[i++], path = label(first), directory = path.slice(0, split(first))
    let object = path.slice(directory.length), longest = first, endMs = first.endMs
    if (directory && read(first)) {
      const names = new Map([[object, 1]])
      for (let n = 1; n < 6 && i < deeds.length; n++) {
        const next = deeds[i]
        if (!read(next) || next.object.slice(0, split(next)) !== directory) break
        i++
        const name = next.object.slice(directory.length)
        names.set(name, (names.get(name) ?? 0) + 1)
        if (seconds(next) > seconds(longest)) longest = next
        endMs = Math.max(endMs!, next.endMs!)
      }
      object = [...names].map(([name, n]) => n === 1 ? name : name + "×" + n).join(", ")
    }
    const elapsedClock = startMs > 0 && endMs != null && endMs >= startMs ? clock(Math.floor((endMs - startMs) / 1000), ":") : ""
    rows.push({ verb: verb(first), directory, object, elapsedClock, endMs, mark: mark(longest, longest.endMs ?? now, false),
      status: statusText(longest, now), state: first.kind === "ask" ? first.status : first.state,
      intent: first.kind === "ask" ? "" : first.intent })
  }
  return rows
}

export const needsYou = (s: Session) => !!s.waiting || !!i64(s.firstPendingSeq) || i64(s.attentionSeq) > i64(s.ackSeq)
export const terminal = (s: Session) => s.lifecycle === "LIFECYCLE_ENDED" || s.lifecycle === "LIFECYCLE_FAILED"

export interface Branch {
  session: Session
  children: Branch[]
  pinned: boolean
  failed: number
}

export function tree(sessions: Map<string, Session>, unsent: Set<string>) {
  const nodes = new Map<string, Branch>()
  let needYouCount = 0
  for (const [id, s] of sessions) {
    if (needsYou(s)) needYouCount++
    nodes.set(id, { session: s, children: [], pinned: !terminal(s) || needsYou(s) || unsent.has(id),
      failed: Number(s.lifecycle === "LIFECYCLE_FAILED") })
  }
  const roots: Branch[] = []
  for (const node of nodes.values())
    (nodes.get(str(node.session.parentId))?.children ?? roots).push(node)
  function order(group: Branch[]) {
    for (const node of group) {
      order(node.children)
      for (const c of node.children) {
        node.pinned ||= c.pinned
        node.failed += c.failed
      }
    }
    group.sort((a, b) => Number(b.pinned) - Number(a.pinned) ||
      Number(i64(b.session.updatedMs) - i64(a.session.updatedMs)))
  }
  order(roots)
  return { roots, needYouCount }
}

export function finishedLabel(group: Branch[]) {
  const failed = group.reduce((n, c) => n + c.failed, 0)
  return group.length + " finished" + (failed ? " · " + failed + " failed" : "")
}

function bytes(a: string, b: string) {
  const encoder = new TextEncoder()
  const x = encoder.encode(a), y = encoder.encode(b)
  for (let i = 0; i < Math.min(x.length, y.length); i++) if (x[i] !== y[i]) return x[i] - y[i]
  return x.length - y.length
}

export function accounts(hosts: Map<string, HostInfo>) {
  const all = new Map<string, { name: string, key: string, provider?: Provider }>()
  for (const id of [...hosts.keys()].sort(bytes)) {
    for (const p of hosts.get(id)?.profiles ?? []) {
      const key = str(p.key), account = accountKey({ provider: p.provider, profileKey: key })
      if (!all.has(account)) all.set(account, { name: p.label || key, key, provider: p.provider })
    }
  }
  const rank = (p?: Provider) => p === "PROVIDER_CLAUDE" ? 0 : p === "PROVIDER_CODEX" ? 1 : 2
  const names = new Intl.Collator("en-US", { numeric: true, sensitivity: "accent" })
  return [...all].sort(([, a], [, b]) => rank(a.provider) - rank(b.provider) ||
    names.compare(a.name, b.name) || bytes(a.key, b.key))
}

export function projection(reading: UsageReading | undefined, now: number) {
  const hour = 3600000
  let nextUsageTickMs = 60000
  function until(deadline: number) {
    if (deadline > now) nextUsageTickMs = Math.min(nextUsageTickMs, deadline - now)
  }
  function window(q?: QuotaWindow, fallback?: QuotaWindow) {
    if (!q) return
    const reset = Number(i64(q.resetsAtUnixMs) || i64(fallback?.resetsAtUnixMs))
    if (reset && reset <= now) return
    until(reset)
    const remaining = 100000 - (q.usedMilliPercent ?? 0)
    const left = remaining * 6048
    const gap = left - (reset - now)
    const pace = reset && reset - now <= 168 * hour ? Math.sign(gap) * Math.round(Math.abs(gap) / hour) : null
    return { reset, pace, percent: remaining / 1000, short: !!reset && gap < 0,
      width: left ? Math.max(2, left / hour) : 0, clock: reset ? Math.min(168, (reset - now) / hour) : null }
  }
  const week = window(reading?.week), five = window(reading?.fiveHour)
  const fable = window(reading?.fable, reading?.week)
  const age = Number(i64(reading?.readAtUnixMs))
  const live = !!(week || five || fable)
  if (age && live) until(age + 900000)
  const stale = live && !!age && now - age >= 900000
  let blocked = ""
  if (week?.percent === 0 || five?.percent === 0) {
    const w = week?.percent === 0 ? week.reset : -1
    const h = five?.percent === 0 ? five.reset : -1
    const unknown = w === 0 || h === 0
    const label = unknown ? (w < 0 ? "5h " : "") : h > w ? "5h " : "week "
    blocked = label + (unknown ? "out" : Math.ceil((Math.max(w, h) - now) / 60000) + "m")
  }
  return { week, five, fable, blocked, stale, age: age ? Math.floor((now - age) / 60000) : null, nextUsageTickMs }
}
