import { SkidService, type RefusalDetail, type Unary, type WatchResponse, type WireInt64 } from "./gen/skid"

export const str = (v?: string) => v ?? ""
export const flag = (v?: boolean) => v ?? false
export const i64 = (v?: WireInt64): bigint => BigInt((v as unknown as string) ?? "0")
export const w64 = (n: bigint): WireInt64 => String(n) as unknown as WireInt64

export function normalizeTitle(raw: string) {
  const encoder = new TextEncoder()
  let out = "", space = "", bytes = 0
  for (const c of raw) {
    if (/[\p{White_Space}\u0085]/u.test(c)) { if (out) space = " "; continue }
    if (/[\p{Cc}\p{Bidi_Control}]/u.test(c)) continue
    bytes += space.length + encoder.encode(c).length
    if (bytes > 160) break
    out += space + c
    space = ""
  }
  return out.replace(/[ \u200d]+$/u, "")
}

export function bytesToBase64(data: Uint8Array) {
  const chunks: string[] = []
  for (let i = 0; i < data.length; i += 32768)
    chunks.push(String.fromCharCode(...data.subarray(i, i + 32768)))
  return btoa(chunks.join(""))
}

interface ConnectErrorBody {
  code?: string
  message?: string
  details?: { type: string, debug?: RefusalDetail }[]
}

export class ConnectError extends Error {
  readonly code: string
  readonly refusalDetail?: RefusalDetail
  constructor(body: ConnectErrorBody, readonly status: number) {
    super(body.message || `HTTP ${status}`)
    this.code = str(body.code)
    this.refusalDetail = body.details?.find(d => d.type === "skid.v1.RefusalDetail")?.debug
  }
}

export function isConnectRefusal(error: unknown) {
  return error instanceof ConnectError && (!!error.refusalDetail || [
    "invalid_argument", "resource_exhausted", "permission_denied", "unauthenticated",
    "failed_precondition", "not_found", "unimplemented",
  ].includes(error.code))
}

export function envelope(body: unknown) {
  const bytes = new TextEncoder().encode(JSON.stringify(body))
  const data = new Uint8Array(5 + bytes.length)
  new DataView(data.buffer).setUint32(1, bytes.length)
  data.set(bytes, 5)
  return data
}

// Consume complete envelopes without assuming fetch chunk boundaries. EndStream
// owns the last byte. Do not wait for a stalled peer to close the HTTP body.
export class Frames {
  private rest = new Uint8Array()
  ended = false
  feed(chunk: Uint8Array, receive: (frame: WatchResponse) => void) {
    if (this.ended) throw Error("trailing frame")
    const data = new Uint8Array(this.rest.length + chunk.length)
    data.set(this.rest)
    data.set(chunk, this.rest.length)
    const view = new DataView(data.buffer)
    let at = 0
    while (at + 5 <= data.length) {
      const flag = data[at]
      const end = at + 5 + view.getUint32(at + 1)
      if (end > data.length) break
      const value = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(data.subarray(at + 5, end)))
      if (flag === 2) {
        if (end !== data.length) throw Error("trailing bytes")
        this.ended = true
        if (value.error) throw new ConnectError(value.error, 200)
        return
      }
      if (flag !== 0) throw Error("unknown envelope")
      receive(value)
      at = end
    }
    this.rest = data.slice(at)
  }
  finish() {
    if (!this.ended) throw Error("truncated watch")
  }
}

export class Wire {
  private readonly stop = new AbortController()
  get halted() { return this.stop.signal.aborted }

  constructor(private build: string, private onHalt: () => void, private base = "") {}

  private async post(path: string, body: BodyInit, media: string, signal: AbortSignal) {
    this.stop.signal.throwIfAborted()
    const res = await fetch(this.base + path, {
      method: "POST", body, signal: AbortSignal.any([signal, this.stop.signal]),
      headers: { "Content-Type": media, "Connect-Protocol-Version": "1" },
    })
    const remote = res.headers.get("X-Skid-Build")
    if (remote && this.build && remote !== this.build && !this.halted) {
      this.stop.abort()
      this.onHalt()
    }
    this.stop.signal.throwIfAborted()
    if (!res.ok) throw new ConnectError(await res.json(), res.status)
    return res
  }

  async call<K extends keyof Unary>(method: K, request: Unary[K][0]): Promise<Unary[K][1]> {
    const res = await this.post(SkidService[method], JSON.stringify(request), "application/json",
      AbortSignal.timeout(35_000))
    return res.json()
  }

  async watchStream(controller: AbortController, receive: (frame: WatchResponse) => void, deadline = 15_000) {
    const timeout = setTimeout(() => controller.abort(), deadline)
    let reader: ReadableStreamDefaultReader<Uint8Array> | undefined
    try {
      const res = await this.post(SkidService.Watch, envelope({ endedLimit: 200 }),
        "application/connect+json", controller.signal)
      reader = res.body!.getReader()
      const frames = new Frames()
      while (!frames.ended) {
        const { value, done } = await reader.read()
        if (done) break
        frames.feed(value, frame => {
          if (frame.snapshotReady) clearTimeout(timeout)
          receive(frame)
        })
      }
      frames.finish()
    } finally {
      clearTimeout(timeout)
      controller.abort()
      await reader?.cancel().catch(() => {})
      reader?.releaseLock()
    }
  }
}
