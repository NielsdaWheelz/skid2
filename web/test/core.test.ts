// @ts-expect-error Bun provides its test API at runtime. No ambient node types.
import { test, expect } from "bun:test"
import type { SessionEvent, WireInt64, Session } from "../src/gen/skid"
import { fold, tree, finishedLabel, accounts, projection } from "../src/fold"
import { accountKey, catalog, update, applyEvent, conversation, canSend, currentPrompt } from "../src/store"
import { claim, combined, reconcile, recoverClaim, restored, retry, probeable, type SessionDraft } from "../src/drafts"
import { parseMarkdown } from "../src/markdown"
import { ConnectError, envelope, Frames, i64, isConnectRefusal, w64, bytesToBase64 } from "../src/wire"

function rejected(a: WireInt64, b: WireInt64) {
  // @ts-expect-error compare via i64
  a < b
  // @ts-expect-error compare via i64
  a > b
  // @ts-expect-error add via i64
  a + b
}

function event(n: number, payload: SessionEvent): SessionEvent {
  return { sessionId: "s", turnId: "same:id", seq: w64(BigInt(n)), ...payload }
}
const user: SessionEvent = { message: { role: "MESSAGE_ROLE_USER" } }
const answer: SessionEvent = { message: { role: "MESSAGE_ROLE_ASSISTANT", text: "late" } }
const end: SessionEvent = { turnLifecycle: {} }

test("turn ids can repeat and a closed turn can receive its first prompt late", () => {
  const events = [event(1, { turnLifecycle: { started: true } }), event(2, user), event(3, end),
    event(7, user), event(8, end), event(12, { ...answer, run: w64(11n) }),
    event(13, { ...end, run: w64(11n) }), event(14, { ...user, run: w64(11n) }),
    event(15, { turnLifecycle: { started: true }, run: w64(11n) })]
  const turns = fold(events, [], "same:id", 0n)
  expect(turns.map(t => t.rows.map(r => i64(r.event.seq)))).toEqual([[1n, 2n, 3n], [7n, 8n], [12n, 13n, 14n], [15n]])
  expect(turns.map(t => t.live)).toEqual([false, false, false, true])
})

test("a receipt cannot overtake intervening work", () => {
  const events = [event(1, answer), event(2, end), event(3, { ...answer, turnId: "other" }), event(4, user)]
  expect(fold(events, [], "", 0n).flatMap(t => t.rows.map(r => i64(r.event.seq)))).toEqual([1n,2n,3n,4n])
})

test("item correlation is scoped to run, unknown numeric enums remain readable", () => {
  const tool: SessionEvent = { itemId: "same", toolCall: { toolName: "read", intent: "look" } }
  const events = [event(1, tool), event(2, { itemId: "same", toolCall: { status: 1 } }),
    event(3, { ...tool, run: w64(1n) }), event(4, { message: { role: 4, text: "system" } }),
    event(5, { message: { role: 5, text: "child" } })]
  const rows = fold(events, [], "", 0n).flatMap(t => t.rows)
  expect(rows.map(r => r.event.message?.text || r.status)).toEqual(["1", "", "system", "child"])
  expect(rows[0].event.toolCall?.intent).toBe("look")
})

test("only current pending opening is actionable", () => {
  const old = event(1, { interactionOpened: { providerRequestId: "old" } })
  const next = event(2, { interactionOpened: { providerRequestId: "new" } })
  expect(fold([old, next], [], "", 2n)[0].rows.map(r => r.status)).toEqual(["cleared", "pending"])
  const s: Session = { sessionId: "s", lifecycle: "LIFECYCLE_ACTIVE", firstPendingSeq: next.seq }
  expect(currentPrompt(s, next)).toBe(true)
  for (const patch of [{ run: w64(1n) }, { firstPendingSeq: old.seq }, { sessionId: "other" }])
    expect(currentPrompt({ ...s, ...patch }, next)).toBe(false)
  expect(currentPrompt({ ...s, lifecycle: "LIFECYCLE_ENDED" }, next)).toBe(false)
  expect(canSend(s)).toBe(false)
  expect(canSend({ ...s, nativeId: "bound" })).toBe(true)
  expect(canSend({ ...s, nativeId: "bound", unconfirmedSubmissionId: "id" })).toBe(false)
})

test("settled children fold, ancestors of waiting sessions stay pinned", () => {
  const list: Session[] = [{ sessionId: "a", lifecycle: "LIFECYCLE_ENDED" },
    { sessionId: "b", lifecycle: "LIFECYCLE_FAILED", parentId: "a" },
    { sessionId: "c", lifecycle: "LIFECYCLE_ENDED", parentId: "a" },
    { sessionId: "d", lifecycle: "LIFECYCLE_ACTIVE", waiting: true, parentId: "a" }]
  const { roots, needYouCount } = tree(new Map(list.map(s => [s.sessionId!, s])), new Set())
  expect(needYouCount).toBe(1)
  expect(roots[0].pinned).toBe(true)
  expect(finishedLabel(roots[0].children.slice(1))).toBe("2 finished · 1 failed")
})

test("catalog identity survives replica loss, absent readings clear all windows", () => {
  const state = catalog()
  const account = { provider: "PROVIDER_CLAUDE", profileKey: "p" } as const
  for (const hostId of ["z", "a"]) update(state, { hostUpdated: { hostId, profiles: [
    { key: "p", label: hostId, provider: account.provider },
  ] } })
  expect(accounts(state.hosts)[0][1].name).toBe("a")
  update(state, { usageUpdated: { ...account, reading: { week: {} } } })
  update(state, { hostUpdated: { hostId: "a" } })
  expect(state.usage.get(accountKey(account))?.reading).toEqual({ week: {} })
  update(state, { usageUpdated: account })
  expect(state.usage.get(accountKey(account))?.reading).toBeUndefined()
  update(state, { hostUpdated: { hostId: "z" } })
  expect(state.usage.size).toBe(0)
})

test("pace before paint floor, blocking deadlines, stale boundary and expiry", () => {
  const now = 1000000, reset = (h: number) => w64(BigInt(now + h * 3600000))
  const week = { usedMilliPercent: 50000, resetsAtUnixMs: reset(85.5) }
  const p = projection({ readAtUnixMs: w64(100001n), week, fable: { usedMilliPercent: 99999 } }, now)
  expect(p.week).toMatchObject({ width: 84, pace: -2, short: true })
  expect(p.fable).toMatchObject({ width: 2, short: true })
  expect(p.nextUsageTickMs).toBe(1)
  expect(projection({ readAtUnixMs: w64(100000n), week }, now).stale).toBe(true)
  expect(projection({ week: { resetsAtUnixMs: reset(0) } }, now).week).toBeUndefined()
  const spent = { usedMilliPercent: 100000 }
  expect(projection({ fiveHour: spent }, now).blocked).toBe("5h out")
  expect(projection({ week: spent, fiveHour: { ...spent, resetsAtUnixMs: reset(1) } }, now).blocked).toBe("out")
  expect(projection({ week: { ...spent, resetsAtUnixMs: reset(1) } }, now).blocked).toBe("week 60m")
})

test("ragged markdown is linear TSV, never padded to a rectangle", () => {
  const [large] = parseMarkdown("h|".repeat(16384) + "\n" + "---|".repeat(16384) + "\n1".repeat(16384))
  expect(large.kind).toBe("raw")
  expect(large.kind === "raw" && large.text).toBe("h\t".repeat(16383) + "h" + "\n1".repeat(16384))
  const wide = Array(16384).fill("v")
  const [block] = parseMarkdown("|a|b|\n|---|---|\n|" + wide.join("|") + "|\n|z|")
  expect(block).toEqual({ kind: "raw", text: "a\tb\n" + wide.join("\t") + "\nz" })
  expect(parseMarkdown("a|b\n---|---\n1|2")[0].kind).toBe("table")
  expect(parseMarkdown("a|b\n---|---\n" + "1|2\n".repeat(256))[0].kind).toBe("raw")
})

test("fences and table boundaries preserve literal text and ragged rows", () => {
  expect(parseMarkdown("~~~~js\n~~~\n\n[x](https://example.test)\n~~~~~")).toEqual([{ kind: "pre", text: "~~~\n\n[x](https://example.test)" }])
  expect(parseMarkdown("  ~~~swift\n    a\n b\nc\n  ~~~")).toEqual([{ kind: "pre", text: "  a\nb\nc" }])
  const table = "a|b\n---|---\nc|d\n|\ne|f\n"
  expect(parseMarkdown(table + "#\nafter")).toEqual([
    { kind: "table", rows: [["a","b"],["c","d"],[""],["e","f"]] }, { kind: "h2", text: "" }, { kind: "p", text: "after" },
  ])
  expect(parseMarkdown(table + "  ~~~python\n  print(2**3 + 4**5)\n  ~~~~")[1]).toEqual({ kind: "pre", text: "print(2**3 + 4**5)" })
  for (const bad of ["a|b\n---|---|---", "a \\| b\n------", "#!/bin/sh", "#include <stdio.h>", "#42", "####### text", "```foo``` is inline code\n\nnext"])
    expect(parseMarkdown(bad)).toEqual(bad.split(/\n+/).map(text => ({ kind: "p", text })))
  expect(parseMarkdown("a|b\n---|---\n```x```|y\nafter")).toEqual([{ kind: "table", rows: [["a","b"],["```x```","y"],["after"]] }])
})

test("Connect framing survives byte boundaries and rejects trailing bytes and premature EOF", () => {
  const data = envelope({ snapshotReady: {} }), eof = envelope({})
  eof[0] = 2
  const frames = new Frames(), seen: unknown[] = []
  for (const byte of [...data, ...eof]) frames.feed(Uint8Array.of(byte), f => seen.push(f))
  frames.finish()
  expect(seen).toEqual([{ snapshotReady: {} }])
  expect(() => new Frames().feed(new Uint8Array([...eof, 0]), () => {})).toThrow("trailing")
  const bad = new Frames()
  bad.feed(data.slice(0, -1), () => {})
  expect(() => bad.finish()).toThrow("truncated")
  expect(atob(bytesToBase64(new Uint8Array(65538))).length).toBe(65538)
})

test("only debug detail or definitive Connect codes prove refusal", () => {
  const detail = { type: "skid.v1.RefusalDetail", debug: { message: "denied" } }
  expect(isConnectRefusal(new ConnectError({ details: [detail] }, 500))).toBe(true)
  expect(isConnectRefusal(new ConnectError({ details: [{ type: detail.type }] }, 500))).toBe(false)
  expect(isConnectRefusal(new ConnectError({ code: "unavailable" }, 503))).toBe(false)
  for (const code of ["invalid_argument", "resource_exhausted", "permission_denied", "unauthenticated",
    "failed_precondition", "not_found", "unimplemented"])
    expect(isConnectRefusal(new ConnectError({ code }, 400))).toBe(true)
})

test("UTF-8 partials reject a gap and queued duplicates still clear their role", () => {
  const c = conversation()
  const part = (offset: bigint, text: string): SessionEvent => ({
    message: { role: "MESSAGE_ROLE_ASSISTANT", text, partialOffset: w64(offset) },
  })
  applyEvent(c, event(10, answer))
  for (const e of [part(0n, "界"), part(1n, "wrong"), part(3n, "é")]) applyEvent(c, e)
  expect(c.partials.get("MESSAGE_ROLE_ASSISTANT")?.message?.text).toBe("界é")
  applyEvent(c, event(10, answer))
  expect(c.partials.size).toBe(0)
  expect(c.events).toHaveLength(1)
  applyEvent(c, part(0n, "tail"))
  applyEvent(c, event(11, end))
  expect(c.partials.size).toBe(0)
})

test("recover and retry use the stamped id, and only nonterminal sends reconcile", () => {
  const draft: SessionDraft = { text: "pending", model: "m", rev: "r" }
  const e = claim("__new__", draft, [], { new: { cwd: "/src", profileKey: "p" } }, "uuid")
  const pending = { entry: e, hadFiles: true }
  expect(recoverClaim(pending, {})?.status).toBe("refused")
  expect(recoverClaim(pending, { submissionState: "SUBMISSION_STATE_TAKEN" })).toBeNull()
  const interrupted = reconcile(e, { submissionState: "SUBMISSION_STATE_NOT_FOUND" }, true)!
  expect(interrupted.status).toBe("interrupted")
  expect(probeable(interrupted)).toBe(false)
  expect(retry(interrupted)).toEqual(e)
  expect(reconcile(e, { submissionState: "SUBMISSION_STATE_TAKEN" }, true)).toBeNull()
  const refused = reconcile(e, { submissionState: "SUBMISSION_STATE_REFUSED", answer: "denied" }, true)!
  expect(refused.reason).toBe("denied")
  expect(probeable(refused)).toBe(false)
  expect(retry(refused)).toBeUndefined()
  const late = reconcile(e, { submissionState: "SUBMISSION_STATE_UNCONFIRMED", turnOutcome: "TURN_OUTCOME_FAILED" })!
  expect(late.status).toBe("unconfirmed_exited")
  expect(probeable(late)).toBe(true)
  expect(restored({ text: "newer", rev: "b", model: "keep" }, refused, "c")).toEqual({
    rev: "c", text: "newer\n\npending", model: "keep", cwd: "/src", profileKey: "p", effort: undefined,
  })
  const file = { id: "f", filename: "f", mimeType: "", data: new Uint8Array(1) }
  expect(() => combined(Array(8).fill(file), [file])).toThrow()
  expect(() => combined([], [{ ...file, filename: "a\\b" }])).toThrow()
})
