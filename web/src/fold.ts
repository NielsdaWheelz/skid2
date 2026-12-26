import type { HostInfo, Provider, Session, SessionEvent, UsageReading, QuotaWindow } from "./gen/skid"
import { i64, str } from "./wire"
import { accountKey } from "./store"

export interface Row {
  event: SessionEvent
  status?: string
}
export interface TurnView {
  seq: bigint
  id: string
  rows: Row[]
  closed: boolean
  users: number
  live: boolean
}

export function fold(events: readonly SessionEvent[], partials: Iterable<SessionEvent>,
                     activeTurnId: string, pendingSeq: bigint) {
  const turns: TurnView[] = []
  const tools = new Map<string, Row>()
  const asks = new Map<string, Row>()
  for (const e of [...events, ...partials]) {
    const run = i64(e.run)
    const id = str(e.turnId)
    const user = e.message?.role === "MESSAGE_ROLE_USER"
    let turn = turns.at(-1)
    // A receipt can join only the immediately preceding occurrence.
    const late = user && turn?.closed && !turn.users
    if (!turn || turn.id !== id || i64(turn.rows[0]?.event.run) !== run ||
        e.turnLifecycle?.started || turn.closed && !late) {
      turn = { id, seq: i64(e.seq), closed: false, users: 0, rows: [], live: false }
      turns.push(turn)
    }
    if (user) turn.users++
    if (e.turnLifecycle && !e.turnLifecycle.started || e.sessionExited) turn.closed = true
    const row: Row = { event: e }
    const tool = e.toolCall
    if (tool) {
      const k = run + ":" + e.itemId
      const prior = e.itemId && tools.get(k)
      const status = str(String(tool.status ?? "")).replace("TOOL_CALL_STATUS_", "").toLowerCase()
      if (prior) {
        prior.status = status
        prior.event = { ...prior.event, toolCall: { ...prior.event.toolCall, ...tool } }
        continue
      }
      tools.set(k, row)
      row.status = status
    }
    if (e.interactionOpened) {
      asks.set(run + ":" + e.interactionOpened.providerRequestId, row)
      row.status = i64(e.seq) === pendingSeq ? "pending" : "cleared"
    }
    if (e.interactionResolved) {
      const request = asks.get(run + ":" + e.interactionResolved.providerRequestId)
      if (request) request.status = String(e.interactionResolved.disposition ?? "resolved")
        .replace("INTERACTION_DISPOSITION_", "").toLowerCase()
    }
    turn.rows.push(row)
  }
  const tail = turns.at(-1)
  if (tail && !tail.closed && tail.id === activeTurnId && activeTurnId) tail.live = true
  return turns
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
