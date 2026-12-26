import type { HostInfo, MessageRole, Session, SessionEvent, UsageAccount, WatchResponse } from "./gen/skid"
import { ConnectError, flag, i64, str, w64, type Wire } from "./wire"

export const accountKey = (p: UsageAccount) => JSON.stringify([p.provider, p.profileKey])
export function catalog() {
  return {
    hosts: new Map<string, HostInfo>(),
    usage: new Map<string, UsageAccount>(),
    sessions: new Map<string, Session>(),
  }
}

export function update(state: ReturnType<typeof catalog>, frame: WatchResponse) {
  const { hostUpdated: h, usageUpdated: a, sessionUpsert: s } = frame
  if (s) state.sessions.set(str(s.sessionId), s)
  if (a) state.usage.set(accountKey(a), a)
  if (h) {
    state.hosts.set(str(h.hostId), h)
    const keep = new Set<string>()
    for (const host of state.hosts.values()) for (const p of host.profiles ?? []) {
      const key = accountKey({ provider: p.provider, profileKey: p.key })
      keep.add(key)
    }
    for (const key of state.usage.keys()) if (!keep.has(key)) state.usage.delete(key)
  }
}

export function conversation() {
  return {
    events: [] as SessionEvent[],
    partials: new Map<MessageRole | undefined, SessionEvent>(),
    hasOlder: false,
  }
}

export type Conversation = ReturnType<typeof conversation>
export const lastSeq = (c: Conversation) => i64(c.events.at(-1)?.seq)

// History can overtake Watch. Even a duplicate commit closes its partial.
export function applyEvent(c: Conversation, event: SessionEvent) {
  const m = event.message
  if (m?.partialOffset !== undefined) {
    const previous = c.partials.get(m.role)
    const offset = i64(m.partialOffset)
    const prior = offset ? str(previous?.message?.text) : ""
    if (offset && (previous?.itemId !== event.itemId ||
        offset !== BigInt(new TextEncoder().encode(prior).length))) return
    c.partials.set(m.role, { ...event, message: { ...m, text: prior + str(m.text) } })
    return
  }
  if (m) c.partials.delete(m.role)
  if (event.sessionExited || event.turnLifecycle && !event.turnLifecycle.started) c.partials.clear()
  if (i64(event.seq) > lastSeq(c)) c.events.push(event)
}

export function canSend(s: Session) {
  return s.lifecycle === "LIFECYCLE_ENDED" || s.lifecycle === "LIFECYCLE_FAILED" ||
    s.lifecycle === "LIFECYCLE_ACTIVE" && !!s.nativeId && !s.activeTurnId && !flag(s.waiting) && !s.unconfirmedSubmissionId
}

export function currentPrompt(s: Session | undefined, event?: SessionEvent) {
  return !!s && !!event?.interactionOpened && s.lifecycle === "LIFECYCLE_ACTIVE" &&
    s.sessionId === event.sessionId && i64(s.run) === i64(event.run) &&
    i64(s.firstPendingSeq) > 0n && i64(s.firstPendingSeq) === i64(event.seq)
}

function unresolvable(e: unknown) {
  return e instanceof ConnectError && ["not_found", "permission_denied", "invalid_argument"].includes(e.code)
}

export class Store {
  state = catalog()
  selectedId = ""
  get selected() { return this.state.sessions.get(this.selectedId) }
  feed = conversation()
  pendingInteraction?: SessionEvent
  connected = false
  paging = false
  private stream?: AbortController
  private selectionEpoch = 0
  private syncQueue?: SessionEvent[]
  private unresolvableIds = new Set<string>()

  constructor(private wire: Wire, private ui: {
    render(): void, transcript(): void, error(e: unknown): void, keys(): string[],
    receipt(id: string): void, sync(id?: string): void,
  }) {}

  async watch() {
    let delay = 250
    while (!this.wire.halted) {
      const staged = catalog()
      this.stream = new AbortController()
      try {
        await this.wire.watchStream(this.stream, frame => {
          if (frame.resyncRequired) throw Error("resync")
          if (this.connected) return this.live(frame)
          update(staged, frame)
          if (!frame.snapshotReady) return
          delay = 250
          this.connected = true
          const previous = this.state.sessions
          this.state = staged
          this.hydrate(previous).catch(this.ui.error)
          this.startSync()
          this.ui.sync()
        })
      } catch (error) {
        if (error instanceof ConnectError) this.ui.error(error)
      }
      this.connected = false
      this.selectionEpoch++
      this.paging = false
      this.feed.partials.clear()
      this.ui.render()
      this.ui.transcript()
      if (this.wire.halted) return
      await new Promise(resolve => setTimeout(resolve, delay))
      delay = Math.min(5000, delay * 2)
    }
  }

  private live(frame: WatchResponse) {
    const e = frame.event
    if (e) {
      if (e.message?.role === "MESSAGE_ROLE_USER" && e.message.inputId) this.ui.receipt(e.message.inputId)
      if (e.sessionId !== this.selectedId) return
      if (this.syncQueue) this.syncQueue.push(e)
      else {
        applyEvent(this.feed, e)
        this.ui.transcript()
      }
      return
    }
    update(this.state, frame)
    const s = frame.sessionUpsert
    if (s) {
      this.ui.sync(s.sessionId)
      if (s.parentId && !this.state.sessions.has(s.parentId)) this.hydrate().catch(this.ui.error)
      if (s.sessionId === this.selectedId) {
        void this.prompt()
        this.ui.transcript()
      }
    }
    this.ui.render()
  }

  async hydrate(previous?: Map<string, Session>) {
    if (!this.connected) return
    const { sessions } = this.state
    const ids = new Set([this.selectedId, ...this.ui.keys()])
    for (const s of sessions.values()) if (s.parentId) ids.add(s.parentId)
    const refresh = new Set<string>()
    for (const id of ids) {
      const old = previous?.get(id)
      if (old && !sessions.has(id)) {
        sessions.set(id, old)
        refresh.add(id)
        if (old.parentId) ids.add(old.parentId)
      }
    }
    for (const id of ids) {
      if (!id || this.unresolvableIds.has(id)) continue
      const prior = sessions.get(id)
      if (!prior || refresh.has(id)) {
        try {
          const { session } = await this.wire.call("Lookup", { sessionId: id })
          if (this.state.sessions !== sessions || !this.connected) return
          if (session && sessions.get(id) === prior) sessions.set(id, session)
        } catch (e) {
          if (!unresolvable(e)) throw e
          this.unresolvableIds.add(id)
          if (sessions.get(id) === prior) sessions.delete(id)
        }
        if (id === this.selectedId) {
          void this.prompt()
          this.ui.transcript()
        }
        this.ui.render()
      }
      const parent = sessions.get(id)?.parentId
      if (parent) ids.add(parent)
    }
  }

  select(id: string) {
    if (this.selectedId === id) return
    this.selectedId = id
    this.feed = conversation()
    this.pendingInteraction = undefined
    this.hydrate().catch(this.ui.error)
    this.startSync()
  }

  private startSync() {
    const epoch = ++this.selectionEpoch
    this.paging = false
    this.syncQueue = []
    this.ui.render()
    if (!this.connected || !this.selectedId || this.wire.halted) return
    this.sync(epoch).catch(error => {
      if (epoch !== this.selectionEpoch) return
      this.ui.error(error)
      if (unresolvable(error)) {
        this.unresolvableIds.add(this.selectedId)
        this.syncQueue = undefined
        return
      }
      this.stream?.abort()
    })
    void this.prompt()
  }

  private async sync(epoch: number) {
    const sessionId = this.selectedId
    do {
      const after = lastSeq(this.feed)
      const cursor = after ? { afterSeq: w64(after) } : { beforeSeq: w64(9223372036854775807n) }
      const page = await this.wire.call("History", { sessionId, ...cursor, limit: 500 })
      if (epoch !== this.selectionEpoch || !this.connected || this.wire.halted) return
      for (const e of page.events ?? []) applyEvent(this.feed, e)
      if (!after) this.feed.hasOlder = flag(page.hasMore)
      if (!after || !page.hasMore) break
    } while (true)
    for (const e of this.syncQueue!) applyEvent(this.feed, e)
    this.syncQueue = undefined
    void this.prompt()
    this.ui.transcript()
    this.ui.render()
  }

  async older() {
    if (!this.connected || this.paging || this.syncQueue || !this.feed.hasOlder) return
    const epoch = this.selectionEpoch
    this.paging = true
    this.ui.render()
    try {
      const page = await this.wire.call("History", {
        sessionId: this.selectedId, beforeSeq: this.feed.events[0].seq, limit: 500,
      })
      if (epoch !== this.selectionEpoch) return
      this.feed.events.unshift(...page.events ?? [])
      this.feed.hasOlder = flag(page.hasMore)
      void this.prompt()
      this.ui.transcript()
    } finally {
      if (epoch === this.selectionEpoch) this.paging = false
      this.ui.render()
    }
  }

  private async prompt() {
    const s = this.selected
    if (currentPrompt(s, this.pendingInteraction)) return
    this.pendingInteraction = undefined
    const seq = i64(s?.firstPendingSeq)
    if (!this.connected || !seq || s?.lifecycle !== "LIFECYCLE_ACTIVE") return
    const epoch = this.selectionEpoch
    try {
      const event = this.feed.events.find(e => i64(e.seq) === seq) ??
        (await this.wire.call("History", { sessionId: s.sessionId, afterSeq: w64(seq - 1n),
          beforeSeq: w64(seq + 1n), limit: 1 })).events?.[0]
      if (epoch === this.selectionEpoch && currentPrompt(this.selected, event)) {
        this.pendingInteraction = event
        this.ui.render()
      }
    } catch (error) {
      if (epoch !== this.selectionEpoch || this.pendingInteraction ||
          i64(this.selected?.firstPendingSeq) !== seq || i64(this.selected?.run) !== i64(s.run)) return
      this.ui.error(error)
      if (!unresolvable(error)) this.stream?.abort()
    }
  }
}
