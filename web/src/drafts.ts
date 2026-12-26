import type { NewSession, Outcome, Session } from "./gen/skid"
import { bytesToBase64, isConnectRefusal, str, w64, type Wire } from "./wire"

export const NEW = "__new__"
const prefix = "skid:draft:"
type Target = { new: NewSession } | { session: string }
export interface SessionDraft extends NewSession {
  rev: string
  text: string
  model?: string
  effort?: string
}
export interface Upload {
  id: string
  filename: string
  mimeType: string
  data: Uint8Array
}
interface Claiming { entry: OutboxEntry, hadFiles: boolean }
interface Composer { draft: SessionDraft, files: Upload[], claiming?: Claiming }
interface Saved { draft?: SessionDraft, claiming?: Claiming }
const emptyDraft = (): SessionDraft => ({ rev: "", text: "" })
export interface OutboxEntry {
  submissionId: string
  originatingKey: string
  sessionId: string | null
  status: "sending" | "refused" | "unconfirmed_exited" | "interrupted"
  reason: string
  payload: { target: Target, prompt: string, attachments: Upload[], model: string, effort?: string }
}

export function checkSize(files: Upload[], more: (File | Upload)[]) {
  if (files.length + more.length > 8 || [...files, ...more].reduce((sum, f) =>
    sum + ("data" in f ? f.data.byteLength : f.size), 0) > 12 * 1024 ** 2)
    throw Error("Maximum 8 files and 12 MiB total")
}
export function combined(files: Upload[], more: Upload[]) {
  checkSize(files, more)
  const all = files.concat(more)
  if (all.some(f => /[/\\]/.test(f.filename))) throw Error("Invalid filename")
  return all
}

export function claim(key: string, draft: SessionDraft, attachments: Upload[], target: Target, submissionId: string): OutboxEntry {
  return {
    submissionId, originatingKey: key, sessionId: "session" in target ? target.session : null,
    status: "sending", reason: "",
    payload: { target, prompt: draft.text, attachments, model: str(draft.model), effort: draft.effort },
  }
}

export function reconcile(entry: OutboxEntry, outcome: Outcome, recovery = false): OutboxEntry | null {
  const sessionId = outcome.sessionId || entry.sessionId
  const reason = outcome.answer || "send interrupted before hub receipt"
  switch (outcome.submissionState) {
    case "SUBMISSION_STATE_TAKEN": return null
    case "SUBMISSION_STATE_REFUSED": return { ...entry, sessionId, status: "refused", reason }
    case "SUBMISSION_STATE_UNCONFIRMED":
      if (!recovery && outcome.turnOutcome === "TURN_OUTCOME_FAILED")
        return { ...entry, sessionId, status: "unconfirmed_exited", reason }
      return { ...entry, sessionId, status: "sending", reason: recovery ? reason : "" }
    default: return { ...entry, sessionId, status: "interrupted", reason }
  }
}

export function retry(entry: OutboxEntry): OutboxEntry | undefined {
  if (entry.status === "interrupted") return { ...entry, status: "sending", reason: "" }
}

export const probeable = (e: OutboxEntry) => e.status === "sending" || e.status === "unconfirmed_exited"

export function restored(current: SessionDraft, { payload }: OutboxEntry, rev: string): SessionDraft {
  const original = "new" in payload.target ? payload.target.new : {}
  const overrides = Object.fromEntries(Object.entries(current).filter(([, v]) => v !== undefined && v !== ""))
  return { ...original, model: payload.model, effort: payload.effort, ...overrides, rev,
    text: current.text ? current.text + "\n\n" + payload.prompt : payload.prompt }
}

function load(key: string): Composer {
  const saved: Saved = JSON.parse(sessionStorage.getItem(prefix + key)!)
  return { draft: saved.draft ?? emptyDraft(), claiming: saved.claiming, files: [] }
}

function persist(key: string, { draft, claiming }: Saved) {
  const edited = draft && Object.entries(draft).some(([k, value]) => k !== "rev" && value)
  if (edited || claiming) sessionStorage.setItem(prefix + key, JSON.stringify({ draft: edited ? draft : undefined, claiming }))
  else sessionStorage.removeItem(prefix + key)
}

export function recoverClaim({ entry, hadFiles }: Claiming, outcome: Outcome) {
  if (hadFiles && (!outcome.submissionState || outcome.submissionState === "SUBMISSION_STATE_NOT_FOUND"))
    return { ...entry, status: "refused" as const, reason: "tab closed before attachment finished saving — re-attach file" }
  return reconcile(entry, outcome, true)
}

function openOutbox() {
  return new Promise<IDBDatabase>((resolve, reject) => {
    const request = indexedDB.open("skid-v8", 1)
    request.onupgradeneeded = () => request.result.createObjectStore("inFlight", { keyPath: "submissionId" })
    request.onsuccess = () => resolve(request.result)
    request.onerror = () => reject(request.error)
  })
}

const locked = <T>(id: string, fn: () => Promise<T>) => navigator.locks.request("skid:submit:" + id, fn)

// The lock covers the remote operation. The transaction only covers local
// storage. A user receipt can remove an entry even while Submit is pending.
export class Drafts {
  private db = openOutbox()
  private channel = new BroadcastChannel("skid-outbox")
  private queuedProbes = new Set<string>()
  private reprobeAfter = new Set<string>()
  // Only live writes can still own file bytes. A claim loaded from storage cannot.
  private claimingKeys = new Set<string>()
  readonly composers = new Map<string, Composer>()
  entries: OutboxEntry[] = []

  constructor(private wire: Wire, private ui: {
    changed(): void, loaded(): void, error(e: unknown): void, select(id: string): void, session(id: string): Session | undefined
  }) {
    this.channel.onmessage = () => this.refresh().catch(ui.error)
    try {
      for (const name of Object.keys(sessionStorage)) {
        if (!name.startsWith(prefix)) continue
        const key = name.slice(prefix.length)
        const c = load(key)
        this.composers.set(key, c)
        const pending = c.claiming
        if (pending) this.find(pending.entry.submissionId).then(stored => {
          if (stored && c.claiming === pending) this.release(key, c)
        }).catch(ui.error)
      }
    } catch (error) { ui.error(error) }
    this.refresh().catch(ui.error)
  }

  get hasVolatileFiles() {
    for (const [key, c] of this.composers)
      if (c.files.length || c.claiming?.hadFiles && this.claimingKeys.has(key)) return true
    return false
  }

  get(key: string) {
    if (!this.composers.has(key)) this.composers.set(key, { draft: emptyDraft(), files: [] })
    return this.composers.get(key)!
  }

  // The editable draft may fall back to memory. Never leave an old draft
  // behind or discard a claim when the new text would exceed the quota.
  private saveEdit(key: string, c: Composer) {
    try {
      persist(key, c)
    } catch (error) {
      this.ui.error(error)
      try { persist(key, { claiming: c.claiming }) } catch (failure) { this.ui.error(failure) }
    }
    this.ui.changed()
  }

  edit(key: string, change: Partial<SessionDraft>) {
    const c = this.get(key)
    c.draft = { ...c.draft, ...change, rev: crypto.randomUUID() }
    this.saveEdit(key, c)
  }

  private async read<T>(request: (s: IDBObjectStore) => IDBRequest<T>) {
    const db = await this.db
    return new Promise<T>((resolve, reject) => {
      const r = request(db.transaction("inFlight").objectStore("inFlight"))
      r.onsuccess = () => resolve(r.result)
      r.onerror = () => reject(r.error)
    })
  }

  private find(id: string) { return this.read<OutboxEntry | undefined>(s => s.get(id)) }

  private async refresh() {
    this.entries = await this.read<OutboxEntry[]>(s => s.getAll())
    if (this.entries.some(e => e.sessionId && !this.ui.session(e.sessionId))) this.ui.loaded()
    this.ui.changed()
  }

  private async write(id: string, value: OutboxEntry | null, add = false) {
    const db = await this.db
    await new Promise<void>((resolve, reject) => {
      const tx = db.transaction("inFlight", "readwrite", { durability: "strict" })
      const s = tx.objectStore("inFlight")
      tx.oncomplete = () => resolve()
      tx.onabort = () => reject(tx.error)
      if (!value) s.delete(id)
      else if (add) s.add(value)
      else {
        const r = s.getKey(id)
        r.onsuccess = () => { if (r.result !== undefined) s.put(value) }
      }
    })
    this.channel.postMessage(id)
    this.refresh().catch(this.ui.error)
  }

  receipt(id: string) { this.write(id, null).catch(this.ui.error) }

  private async wait(id: string) {
    const res = await this.wire.call("Wait", { submissionIds: [id], timeoutMs: w64(0n) })
    const outcome = res.outcomes?.find(o => o.submissionId === id)
    if (!outcome) throw Error("Missing submission outcome")
    return outcome
  }

  private async probeWaitLocked(entry: OutboxEntry) {
    const id = entry.submissionId
    await this.write(id, reconcile(entry, await this.wait(id)))
  }

  async sync(sessionId?: string) {
    if (!sessionId) {
      for (const [key, c] of this.composers) {
        if (c.claiming && !this.claimingKeys.has(key)) this.recover(key, c, c.claiming).catch(this.ui.error)
      }
    }
    for (const entry of await this.read<OutboxEntry[]>(s => s.getAll())) {
      if (!probeable(entry) || sessionId && entry.sessionId && entry.sessionId !== sessionId ||
          sessionId && this.ui.session(sessionId)?.unconfirmedSubmissionId === entry.submissionId) continue
      const id = entry.submissionId
      if (this.queuedProbes.has(id)) this.reprobeAfter.add(id)
      else this.queueProbe(id).catch(this.ui.error)
    }
  }

  private async queueProbe(id: string) {
    this.queuedProbes.add(id)
    try {
      await locked(id, async () => {
        const entry = await this.find(id)
        if (entry && probeable(entry)) await this.probeWaitLocked(entry)
      })
    } finally {
      this.queuedProbes.delete(id)
      if (this.reprobeAfter.delete(id)) this.queueProbe(id).catch(this.ui.error)
    }
  }

  private release(key: string, c: Composer) {
    c.claiming = undefined
    this.claimingKeys.delete(key)
    this.saveEdit(key, c)
  }

  private async recover(key: string, c: Composer, pending: Claiming) {
    const id = pending.entry.submissionId
    await locked(id, async () => {
      const stored = await this.find(id)
      if (c.claiming !== pending) return
      if (!stored) {
        const entry = recoverClaim(pending, await this.wait(id))
        if (entry) await this.write(id, entry, true)
      }
      this.release(key, c)
    })
  }

  async send(key: string, target: Target) {
    const c = this.get(key)
    const { draft, files } = c
    if (c.claiming || !draft.text.trim() && !files.length) return
    const id = crypto.randomUUID()
    const entry = claim(key, draft, combined([], files), target, id)
    // Only the outbox can hold file bytes. Record the missing-file risk
    // before yielding control, and give subsequent edits their own draft.
    c.claiming = { entry: { ...entry, payload: { ...entry.payload, attachments: [] } }, hadFiles: files.length > 0 }
    c.draft = emptyDraft()
    c.files = []
    try {
      persist(key, c)
    } catch (error) {
      c.claiming = undefined
      c.draft = draft
      c.files = files
      throw error
    }
    this.claimingKeys.add(key)
    this.ui.changed()
    let committed = false
    try {
      await locked(id, async () => {
        await this.write(id, entry, true)
        committed = true
        this.release(key, c)
        await this.submit(entry)
      })
    } finally {
      if (!committed) {
        c.draft = c.draft.rev ? restored(c.draft, entry, crypto.randomUUID()) : draft
        c.files = files.concat(c.files)
        this.release(key, c)
      }
    }
  }

  private async submit(entry: OutboxEntry) {
    const { submissionId: id, payload: p } = entry
    const attachments = p.attachments.map(f => ({
      filename: f.filename, mimeType: f.mimeType, data: bytesToBase64(f.data),
    }))
    let res
    try {
      res = await this.wire.call("Submit", { submissionId: id, ...p.target, prompt: p.prompt,
        model: p.model, effort: p.effort, attachments })
    } catch (error) {
      if (isConnectRefusal(error))
        return this.write(id, { ...entry, status: "refused", reason: (error as Error).message })
      return this.probeWaitLocked(entry)
    }
    const sessionId = str(res.session?.sessionId)
    const updated = { ...entry, sessionId }
    if (res.submissionState === "SUBMISSION_STATE_TAKEN") await this.write(id, null)
    else if (res.submissionState === "SUBMISSION_STATE_UNCONFIRMED")
      await this.write(id, updated)
    else return this.probeWaitLocked(updated)
    this.ui.select(sessionId)
    if (res.submissionState === "SUBMISSION_STATE_UNCONFIRMED" &&
        this.ui.session(sessionId)?.unconfirmedSubmissionId !== id) await this.probeWaitLocked(updated)
  }

  act(id: string, action: "Restore" | "Retry" | "Dismiss") {
    return locked(id, async () => {
      const cur = await this.find(id)
      if (!cur) return
      if (action === "Retry") {
        const entry = retry(cur)
        if (!entry) return
        await this.write(id, entry)
        return this.submit(entry)
      }
      if (action === "Restore") {
        if (cur.status === "sending") return
        const key = cur.originatingKey
        if (this.claimingKeys.has(key)) throw Error("Draft is being sent")
        const c = this.get(key)
        const files = combined(c.files, cur.payload.attachments)
        const draft = restored(c.draft, cur, crypto.randomUUID())
        persist(key, { draft, claiming: c.claiming })
        c.draft = draft
        c.files = files
        this.ui.select(key === NEW ? "" : key)
        this.ui.changed()
      }
      await this.write(id, null)
    })
  }
}
